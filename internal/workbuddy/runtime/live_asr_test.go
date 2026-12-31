package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"work2api/internal/core/provider"
	"work2api/internal/streamwatch"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/pool"
)

func testLiveWave(rate, channels, width, frames int) []byte {
	b := speechWAV(make([]byte, frames*channels*width))
	le := binary.LittleEndian
	le.PutUint32(b[24:], uint32(rate))
	le.PutUint32(b[28:], uint32(rate*channels*width))
	le.PutUint16(b[22:], uint16(channels))
	le.PutUint16(b[32:], uint16(channels*width))
	le.PutUint16(b[34:], uint16(width*8))
	return b
}

func TestLiveWAV(t *testing.T) {
	for _, rate := range []int{4000, 8000, 16000, 44100, 48000} {
		for _, width := range []int{1, 2, 3, 4, 5} {
			b := testLiveWave(rate, 2, min(width, 4), rate/2)
			for i := 0; i < rate; i++ {
				v := .5 * math.Sin(2*math.Pi*200*float64(i/2)/float64(rate))
				var buf [4]byte
				binary.LittleEndian.PutUint32(buf[:], uint32(int32(v*2147483648)))
				if width == 1 {
					buf[3] += 128
				}
				if width == 5 {
					b[20] = 3
					binary.LittleEndian.PutUint32(buf[:], math.Float32bits(float32(v)))
				}
				copy(b[44+i*min(4, width):], buf[4-min(4, width):])
			}
			w, err := parseLiveWAV(b)
			if err != nil || w.samples != 8000 {
				t.Fatal(rate, width, w.samples, err)
			}
			for start := 0; start < w.samples; start += liveSamples {
				buf := w.chunk(start, make([]byte, liveSamples*2))
				for i := 0; i < len(buf)/2; i++ {
					got := float64(int16(binary.LittleEndian.Uint16(buf[i*2:]))) / 32768
					if start+i < w.samples-4 && math.Abs(got-.5*math.Sin(2*math.Pi*200*float64(start+i)/16000)) > .05 {
						t.Fatal(rate, width, start+i, got)
					}
				}
			}
		}
	}
	for _, b := range [][]byte{nil, []byte("ID3"), speechWAV(nil), speechWAV([]byte{1}), testLiveWave(1, 1, 1, 100), testLiveWave(4000, 1, 1, 4000*7200+1), testLiveWave(4000, 0, 2, 1), speechWAV([]byte{1, 2})[:45]} {
		if _, err := parseLiveWAV(b); err == nil {
			t.Fatal("invalid WAV accepted", len(b))
		}
	}
	for _, size := range []uint32{0, math.MaxUint32} {
		b := speechWAV([]byte{1, 2})
		binary.LittleEndian.PutUint32(b[40:], size)
		if w, err := parseLiveWAV(b); err != nil || &w.chunk(0, nil)[0] != &b[44] {
			t.Fatal("recorder size", size, err)
		}
	}
}

func liveFixture(t *testing.T) (*Runtime, provider.MediaRequest) {
	path := filepath.Join(t.TempDir(), "live.info")
	if err := os.WriteFile(path, fmt.Appendf(nil, `{"auth":{"accessToken":"fixture","domain":"www.workbuddy.ai","expiresAt":%d},"account":{"uid":"fixture"}}`, time.Now().Add(time.Hour).UnixMilli()), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := credentials.NewManager(path)
	if mgr.Profile() != "intl-work" {
		t.Fatal(mgr.Profile())
	}
	r := &Runtime{Managers: map[string]*credentials.Manager{"fixture": mgr}, Pool: pool.New(map[string]pool.Credential{"fixture": mgr}, "")}
	return r, provider.MediaRequest{AccountID: "fixture", Operation: "transcription", Model: transcribeModel, Payload: map[string]any{"audio_data": map[string]any{"raw": speechWAV(bytes.Repeat([]byte{1, 2}, 6500))}, "response_format": "text"}}
}

func TestLiveTranscription(t *testing.T) {
	r, req := liveFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.RequestURI() != "/v2/audio/asr?model=cloud-asr-3" || q.Header.Get("Authorization") != "Bearer fixture" || len(q.Header.Get("X-Conversation-ID")) != 36 || !strings.HasPrefix(q.UserAgent(), "WorkBuddy/") {
			t.Error("wrong speech handshake")
		}
		c, err := websocket.Accept(w, q, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		ctx := q.Context()
		_, raw, err := c.Read(ctx)
		if err != nil || !bytes.Contains(raw, []byte(`"sample_rate":16000`)) {
			t.Error("start", err)
			return
		}
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"asr.started"}`))
		start := time.Now()
		for _, n := range []int{6400, 6400, 200} {
			typ, raw, err := c.Read(ctx)
			if err != nil || typ != websocket.MessageBinary || !bytes.Equal(raw, bytes.Repeat([]byte{1, 2}, n/2)) {
				t.Error("audio", len(raw), err)
				return
			}
			c.Write(ctx, websocket.MessageText, []byte(`{"type":"asr.result","data":{"text":"partial"}}`))
		}
		_, raw, err = c.Read(ctx)
		if err != nil || string(raw) != `{"event":"asr.end"}` || time.Since(start) < 30*time.Millisecond {
			t.Error("end", err)
		}
		c.Write(ctx, websocket.MessageText, []byte(`{"event":"asr.done","data":{"text":"One.Two.你好。世界","sentences":[{"text":"One."},{"text":"Two."},{"text":"你好。"},{"text":"世界"}]}}`))
	}))
	defer srv.Close()
	dest, _ := url.Parse(srv.URL)
	r.MediaClient = &http.Client{Transport: maintenanceTransport(func(q *http.Request) (*http.Response, error) {
		q.URL.Host, q.URL.Scheme = dest.Host, dest.Scheme
		return http.DefaultTransport.RoundTrip(q)
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	out, err := r.CallAudio(ctx, req)
	if err != nil || string(out.Data) != "One. Two.你好。世界" {
		t.Fatal(string(out.Data), err)
	}
}

func TestLiveRefusal(t *testing.T) {
	r, req := liveFixture(t)
	calls := 0
	r.MediaClient = &http.Client{Transport: maintenanceTransport(func(q *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: http.NoBody}, nil
	})}
	var api *provider.APIError
	if _, err := r.CallAudio(t.Context(), req); !errors.As(err, &api) || api.Status != 401 || calls != 1 {
		t.Fatal(calls, err)
	}
	ctx := provider.WithInvocation(t.Context(), provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error { return errors.New("disabled") }})
	if _, err := r.CallAudio(ctx, req); err == nil || calls != 1 {
		t.Fatal(calls, err)
	}
}

func BenchmarkLiveWAV(b *testing.B) {
	for _, rate := range []int{16000, 48000} {
		b.Run(fmt.Sprint(rate), func(b *testing.B) {
			channels := 1
			if rate == 48000 {
				channels = 2
			}
			data := testLiveWave(rate, channels, 2, rate*10)
			buf := make([]byte, 2*liveSamples)
			b.ReportAllocs()
			for b.Loop() {
				w, err := parseLiveWAV(data)
				if err != nil {
					b.Fatal(err)
				}
				for i := 0; i < w.samples; i += liveSamples {
					w.chunk(i, buf)
				}
			}
		})
	}
}

func TestLiveHandshakeAuthorization(t *testing.T) {
	for _, mode := range []string{"invalid_token", "redirect", "invalid_audio"} {
		t.Run(mode, func(t *testing.T) {
			r, req := liveFixture(t)
			mgr := r.Manager("fixture")
			calls := 0
			r.MediaClient = &http.Client{Transport: maintenanceTransport(func(q *http.Request) (*http.Response, error) {
				calls++
				if calls > 2 || q.URL.Host != "www.workbuddy.ai" {
					t.Fatal("unexpected redispatch")
				}
				if mode == "redirect" {
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://other.invalid"}}, Body: http.NoBody}, nil
				}
				if calls == 1 {
					path := mgr.Path()
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, bytes.Replace(data, []byte(`"accessToken":"fixture"`), []byte(`"accessToken":"renewed"`), 1), 0600); err != nil {
						t.Fatal(err)
					}
					now := time.Now().Add(time.Minute)
					if err := os.Chtimes(path, now, now); err != nil {
						t.Fatal(err)
					}
				} else if q.Header.Get("Authorization") != "Bearer renewed" {
					t.Fatal("stale bearer")
				}
				return &http.Response{StatusCode: 401, Header: http.Header{"Www-Authenticate": {"Bearer error=invalid_token"}}, Body: http.NoBody}, nil
			})}
			if mode == "invalid_audio" {
				req.Payload["audio_data"] = map[string]any{"raw": []byte("mp3")}
			}
			_, err := r.CallAudio(t.Context(), req)
			want := map[string]int{"redirect": 1, "invalid_token": 2, "invalid_audio": 0}[mode]
			if err == nil || calls != want {
				t.Fatal(calls, err)
			}
		})
	}
}

func TestLiveInterrupted(t *testing.T) {
	for _, mode := range []string{"silence", "cancel", "early", "bad_request", "oversize", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				c, err := websocket.Accept(w, q, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				if _, _, err := c.Read(q.Context()); err != nil {
					return
				}
				switch mode {
				case "cancel":
					cancel()
				case "bad_request":
					c.Write(q.Context(), websocket.MessageText, []byte(`{"error":{"type":"invalid_request_error","message":"bad audio","code":123}}`))
				case "early":
					c.Write(q.Context(), websocket.MessageText, []byte(`{"event":"asr.done","data":{"text":"partial"}}`))
				case "disconnect":
					c.Write(q.Context(), websocket.MessageText, []byte(`{"event":"asr.result","data":{"text":"partial"}}`))
					return
				case "oversize":
					c.Write(q.Context(), websocket.MessageText, bytes.Repeat([]byte("a"), 512))
				}
				c.Read(q.Context())
			}))
			defer srv.Close()
			c, _, err := websocket.Dial(ctx, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			c.SetReadLimit(128)
			quiet := time.Second
			if mode == "silence" {
				quiet = 50 * time.Millisecond
			}
			text, err := readLive(ctx, c, &liveWAV{}, nil, quiet)
			if text != "" || err == nil {
				t.Fatal("incorrect success", text)
			}
			var api *provider.APIError
			switch mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case "oversize":
				if !errors.Is(err, streamwatch.ErrResponseTooLarge) {
					t.Fatal(err)
				}
			default:
				status := 502
				if mode == "silence" {
					status = 504
				}
				if mode == "bad_request" {
					status = 400
				}
				if !errors.As(err, &api) || api.Status != status {
					t.Fatal(err)
				}
			}
		})
	}
}
