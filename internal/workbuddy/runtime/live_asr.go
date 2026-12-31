// 参照 magpie-community/plugins 的 heardLive、heardText（MIT）。
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"work2api/internal/core/provider"
	"work2api/internal/streamwatch"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/profiles"
)

const liveQuiet = 30 * time.Second

func (o *Runtime) liveTranscription(ctx context.Context, req provider.MediaRequest, mgr *credentials.Manager, data []byte, limit int64) (string, error) {
	wav, err := parseLiveWAV(data)
	if err != nil {
		return "", err
	}
	var conn *websocket.Conn
	var headers http.Header
	_, err = o.authorizedAudio(ctx, req, mgr, func(client *http.Client, h http.Header) (*http.Response, error) {
		for k, v := range profiles.LiveSpeechHeaders() {
			h.Set(k, v)
		}
		headers = h
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		opening, cancel := context.WithTimeout(ctx, liveQuiet)
		defer cancel()
		socket, resp, err := websocket.Dial(opening, mgr.Endpoint()+"/v2/audio/asr?model=cloud-asr-3", &websocket.DialOptions{HTTPClient: &c, HTTPHeader: h})
		if err != nil {
			if resp != nil && resp.StatusCode >= 400 {
				return resp, nil
			}
			return nil, err
		}
		conn = socket
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if err != nil {
		return "", err
	}
	defer conn.CloseNow()
	if limit <= 0 {
		limit = 128 << 20
	}
	conn.SetReadLimit(limit)
	return readLive(ctx, conn, &wav, headers, liveQuiet)
}

type liveTranscript struct {
	Text      string `json:"text"`
	Sentences []struct {
		Text *string `json:"text"`
	} `json:"sentences"`
}

func (d liveTranscript) joined() string {
	if len(d.Sentences) == 0 {
		return d.Text
	}
	wide := func(r rune) bool {
		return r >= 0x2e80 && r <= 0x9fff || r >= 0xf900 && r <= 0xfaff || r >= 0xff00 && r <= 0xffef
	}
	var joined strings.Builder
	var last rune
	for _, sentence := range d.Sentences {
		if sentence.Text == nil {
			return d.Text
		}
		t := strings.TrimFunc(*sentence.Text, spokenSpace)
		if t == "" {
			continue
		}
		first, _ := utf8.DecodeRuneInString(t)
		if joined.Len() > 0 && !wide(last) && !wide(first) {
			joined.WriteByte(' ')
		}
		joined.WriteString(t)
		last, _ = utf8.DecodeLastRuneInString(t)
	}
	bare := func(s string) string {
		return strings.Map(func(r rune) rune {
			if spokenSpace(r) {
				return -1
			}
			return r
		}, s)
	}
	if bare(joined.String()) != bare(d.Text) {
		return d.Text
	}
	return joined.String()
}

func readLive(ctx context.Context, c *websocket.Conn, wav *liveWAV, h http.Header, quiet time.Duration) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := func(err error) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", errBody(504, "上游转写超时", "upstream_timeout")
		}
		if websocket.CloseStatus(err) == websocket.StatusMessageTooBig || errors.Is(err, websocket.ErrMessageTooBig) {
			return "", streamwatch.ErrResponseTooLarge
		}
		return "", errBody(502, "转写连接提前中断，请勿自动重复提交", "media_outcome_unknown")
	}
	write := func(typ websocket.MessageType, b []byte) error {
		send, stop := context.WithTimeout(ctx, quiet)
		defer stop()
		return c.Write(send, typ, b)
	}
	if err := write(websocket.MessageText, []byte(`{"event":"asr.start","audio":{"format":"pcm","sample_rate":16000,"channel":1}}`)); err != nil {
		return failed(err)
	}
	type message struct {
		raw []byte
		err error
	}
	incoming := make(chan message)
	go func() {
		for {
			_, raw, err := c.Read(ctx)
			select {
			case incoming <- message{raw, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	idle := time.NewTimer(quiet)
	defer idle.Stop()
	pace := time.NewTimer(0)
	defer pace.Stop()
	var tick <-chan time.Time
	var began time.Time
	var buf [2 * liveSamples]byte
	offset := 0
	finished := false
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-idle.C:
			return failed(context.DeadlineExceeded)
		case <-tick:
			if err := write(websocket.MessageBinary, wav.chunk(offset, buf[:])); err != nil {
				return failed(err)
			}
			idle.Reset(quiet)
			offset += liveSamples
			if offset >= wav.samples {
				tick = nil
				if err := write(websocket.MessageText, []byte(`{"event":"asr.end"}`)); err != nil {
					return failed(err)
				}
				finished = true
			} else {
				pace.Reset(time.Until(began.Add(time.Duration(offset/liveSamples) * 20 * time.Millisecond)))
			}
		case m := <-incoming:
			if m.err != nil {
				return failed(m.err)
			}
			var ev struct {
				Event, Type string
				Code        any
				Error       json.RawMessage
				Data        json.RawMessage
			}
			if json.Unmarshal(m.raw, &ev) != nil {
				continue
			}
			idle.Reset(quiet)
			if ev.Type != "" {
				ev.Event = ev.Type
			}
			hasError := len(ev.Error) > 0 && string(ev.Error) != "null" && string(ev.Error) != "false"
			badCode := ev.Code != nil && ev.Code != float64(0) && ev.Code != "" && ev.Code != false
			if ev.Event == "error" || hasError || badCode {
				status := 502
				var inner struct{ Type string }
				if json.Unmarshal(ev.Error, &inner) == nil && inner.Type == "invalid_request_error" {
					status = 400
				}
				return "", speechFailure(status, m.raw, "上游语音识别失败", h)
			}
			switch ev.Event {
			case "asr.started":
				if began.IsZero() {
					began = time.Now()
					tick = pace.C
				}
			case "asr.done":
				var result liveTranscript
				if !finished || json.Unmarshal(ev.Data, &result) != nil || string(ev.Data) == "null" {
					return failed(nil)
				}
				return result.joined(), nil
			}
		}
	}
}
