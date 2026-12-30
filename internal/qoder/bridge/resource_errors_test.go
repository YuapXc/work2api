package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"work2api/internal/core/provider"
	"work2api/internal/taskguard"

	"work2api/internal/qoder/cosy"
)

func TestRejectedRefRepair(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoded, _ := io.ReadAll(r.Body)
		raw, err := cosy.Decode(string(encoded))
		if err != nil {
			t.Error(err)
			return
		}
		n := calls.Add(1)
		if n == 1 || r.Header.Get("x-model-key") == "other" {
			if !strings.Contains(string(raw), `"$ref":{"type":"string"}`) {
				t.Error("schema changed before refusal")
			}
			w.WriteHeader(400)
			io.WriteString(w, `{"message":"illegal ref, {"}`)
			return
		}
		if !strings.Contains(string(raw), "Must have the key") || strings.Contains(string(raw), `"$ref":{"type":"string"}`) {
			t.Error("missing repair")
		}
		frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`})
		fmt.Fprintf(w, "data: %s\n\n", frame)
	}))
	defer srv.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
	var tools []any
	json.Unmarshal([]byte(`[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","required":["$ref"],"properties":{"$ref":{"type":"string"}}}}}]`), &tools)
	for range 2 {
		if err := b.CallQoderWithOpts(t.Context(), "", []any{map[string]any{"role": "user", "content": "hi"}}, "qmodel", tools, CallOpts{}, func(Delta) {}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.CallQoderWithOpts(provider.WithInvocation(t.Context(), provider.Invocation{Diagnostic: true}), "", []any{map[string]any{"role": "user", "content": "hi"}}, "other", tools, CallOpts{}, func(Delta) {}); err == nil {
		t.Fatal("diagnostic retried")
	}
	orig, _ := json.Marshal(tools)
	if calls.Load() != 4 || !strings.Contains(string(orig), `"$ref":{"type":"string"}`) {
		t.Fatal(calls.Load(), string(orig))
	}
}

func TestRejectedRefBoundaries(t *testing.T) {
	for _, mode := range []string{"local", "unrelated", "partial", "external"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if mode == "partial" || n > 1 {
					frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"first"}}]}`})
					fmt.Fprintf(w, "data: %s\n\n", frame)
					if mode == "partial" {
						frame, _ = json.Marshal(map[string]any{"statusCodeValue": 400, "body": `{"message":"illegal ref, {"}`})
						fmt.Fprintf(w, "data: %s\n\n", frame)
					} else {
						encoded, _ := io.ReadAll(r.Body)
						raw, err := cosy.Decode(string(encoded))
						if err != nil || strings.Contains(string(raw), `"$ref"`) || !strings.Contains(string(raw), `"name":{"allOf":[{"type":"string"}]}`) {
							t.Error("missing local expansion", err)
						}
					}
					return
				}
				w.WriteHeader(400)
				if mode == "unrelated" {
					io.WriteString(w, `{"message":"illegal reference name"}`)
					return
				}
				io.WriteString(w, `{"message":"illegal REF, {"}`)
			}))
			defer srv.Close()
			sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
			if err != nil {
				t.Fatal(err)
			}
			b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
			src := `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","$defs":{"key":{"type":"string"}},"properties":{"name":{"$ref":"#/$defs/key"}}}}}]`
			if mode == "external" {
				src = strings.ReplaceAll(src, "#/$defs/key", "https://example.invalid/schema")
			}
			var tools []any
			if err := json.Unmarshal([]byte(src), &tools); err != nil {
				t.Fatal(err)
			}
			err = b.CallQoderWithOpts(t.Context(), "", []any{map[string]any{"role": "user", "content": "hi"}}, "m", tools, CallOpts{}, func(Delta) {})
			if mode == "local" {
				if err != nil || calls.Load() != 2 {
					t.Fatal(calls.Load(), err)
				}
			} else if err == nil || calls.Load() != 1 {
				t.Fatal(calls.Load(), err)
			}
		})
	}
}

func queueErrorFixture() (string, string, string) {
	ticket := `{"isQueued":true,"modelKey":"qfmodel","queueType":"p3","retryAfterSeconds":30,"serviceAvailable":false,"subCode":"RESOURCE_LIMIT"}`
	business := fmt.Sprintf(`{"code":"10605","subCode":"RESOURCE_LIMIT","message":%q}`, ticket)
	return ticket, business, fmt.Sprintf(`{"code":403,"message":%q}`, business)
}

func TestLoopStopsQoderWithoutRetry(t *testing.T) {
	var failure error
	dispatch := deltaDispatcher(func(Delta) { t.Fatal("loop delivered") }, &failure)
	inner := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":%q}}]}}]}`, strings.Repeat(" ", 32768))
	if dispatch(fmt.Sprintf(`data: {"body":%q}`, inner)) || failure == nil || isRetryableStreamError(failure) || ErrorStatus(failure) != 502 || wireError(failure, "server_error")["code"] != "reply_loop" {
		t.Fatal(failure)
	}
}

func TestResourceErrorsAcrossCompleteFrames(t *testing.T) {
	ticket, business, outer := queueErrorFixture()
	for _, tc := range []struct {
		name, body, kind string
		status, want     int
	}{
		{"nested_envelope", outer, "upstream_queued", 403, 429},
		{"call_count_queue", `{"code":10605,"subCode":"CALL_COUNT_LIMIT","message":"{\"isQueued\":true,\"retryAfterSeconds\":17}"}`, "upstream_queued", 200, 429},
		{"call_count_only", `{"code":10605,"subCode":"CALL_COUNT_LIMIT"}`, ErrTypeCallCount, 200, 429},
		{"explicit_not_queued", `{"code":10605,"subCode":"CALL_COUNT_LIMIT","isQueued":false,"retryAfterSeconds":17}`, ErrTypeCallCount, 200, 429},
		{"unrelated_queue", `{"code":10605,"error":{"subCode":"RESOURCE_LIMIT"},"details":{"isQueued":true}}`, "resource_limit", 200, 403},

		{"business_string", business, "upstream_queued", 200, 429},
		{"business_number", `{"code":10605,"subCode":"RESOURCE_LIMIT","isQueued":true}`, "upstream_queued", 200, 429},
		{"details_string", fmt.Sprintf(`{"code":"10605","details":%q}`, ticket), "upstream_queued", 200, 429},
		{"details_object", `{"code":10605,"details":{"subCode":"RESOURCE_LIMIT","isQueued":true}}`, "upstream_queued", 200, 429},
		{"parent_resource_child_queue", `{"code":10605,"subCode":"RESOURCE_LIMIT","details":{"isQueued":true}}`, "upstream_queued", 200, 429},
		{"entitlement", `{"code":10605,"subCode":"RESOURCE_LIMIT","serviceAvailable":false}`, "resource_limit", 200, 403},
		{"code_alone", `{"code":10605}`, ErrTypeUpstream, 200, 500},
		{"numeric_unknown", `{"code":115,"message":"failure"}`, ErrTypeUpstream, 200, 500},
		{"workspace", `{"error":{"message":"Workspace allocated quota exceeded"}}`, ErrTypeWorkspaceQuota, 429, 429},
		{"workspace_business", `{"code":429,"details":{"error":{"message":"Workspace allocated quota exceeded"}}}`, ErrTypeWorkspaceQuota, 200, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"body": tc.body, "statusCodeValue": tc.status})
			d := ExtractDelta(string(raw))
			var e *UpstreamError
			if !errors.As(d.Err, &e) || e.ErrType != tc.kind || ErrorStatus(e) != tc.want {
				t.Fatalf("got %#v, want %s/%d", d.Err, tc.kind, tc.want)
			}
			if IsTransientUpstream(e.Status, e.Detail) {
				t.Fatal("business rejection became a transient retry")
			}
			if e.Detail != tc.body {
				t.Fatal("original structured error was lost")
			}
		})
	}
}

func TestResourceParserBoundsAndNegativeEvidence(t *testing.T) {
	for _, raw := range []string{
		`{"code":10605}`, `{"message":"RESOURCE_LIMIT isQueued"}`,
		`{"message":"The quota exceeded"}`, `{"isQueued":true}`,
		`{"message":"Workspace allocated quota exceeded yesterday"}`,
		`{"message":"` + strings.Repeat("x", 65536) + `","subCode":"RESOURCE_LIMIT"}`,
	} {
		if kind := resourceFailure(raw, 0); kind != "" {
			t.Fatalf("misclassified as %s", kind)
		}
	}
	raw := `{"subCode":"RESOURCE_LIMIT","isQueued":true}`
	for i := 0; i < 5; i++ {
		raw = fmt.Sprintf(`{"details":%s}`, raw)
	}
	if got := resourceFailure(raw, 0); got != "" {
		t.Fatal("depth bound ignored", got)
	}
	for _, status := range []int{401, 402} {
		e := NewUpstreamError(status, `{"error":{"message":"Workspace allocated quota exceeded"}}`)
		if ErrorStatus(e) != status || e.ErrType == ErrTypeWorkspaceQuota {
			t.Fatal("auth/payment status lost", e)
		}
	}
	for _, code := range []any{nil, false, map[string]any{}, []any{}} {
		if businessCode(code) != "" {
			t.Fatal("invalid code accepted")
		}
	}
	for _, code := range []string{`0`, `"0"`, `null`} {
		raw := fmt.Sprintf(`{"body":%q}`, `{"code":`+code+`,"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`)
		d := ExtractDelta(raw)
		if d.Err != nil || d.Content != "OK" {
			t.Fatal("success frame regressed", d)
		}
	}
}

func TestResourceRejectionsDoNotReplayOrEmitSuccess(t *testing.T) {
	_, business, outer := queueErrorFixture()
	for _, tc := range []struct {
		name, body              string
		httpStatus, frameStatus int
		partial                 bool
	}{
		{"http", outer, 403, 0, false}, {"sse_envelope", outer, 200, 403, false}, {"sse_business", business, 200, 200, false},
		{"after_output", business, 200, 200, true},
		{"quota112", `{"code":112,"message":"quota exhausted"}`, 200, 200, false},
		{"quota112-after-output", `{"code":112,"message":"quota exhausted"}`, 200, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/ask/finish") {
					w.WriteHeader(204)
					return
				}
				if r.Method == "GET" {
					w.WriteHeader(404)
					return
				}
				hits.Add(1)
				if tc.httpStatus != 200 {
					w.WriteHeader(tc.httpStatus)
					fmt.Fprint(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.partial {
					frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"first"}}]}`})
					fmt.Fprintf(w, "data: %s\n\n", frame)
				}
				b, _ := json.Marshal(map[string]any{"statusCodeValue": tc.frameStatus, "body": tc.body})
				fmt.Fprintf(w, "data: %s\n\n", b)
			}))
			defer srv.Close()
			sess, e := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
			if e != nil {
				t.Fatal(e)
			}
			b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
			emitted := 0
			wantEmitted := 0
			if tc.partial {
				wantEmitted = 1
			}
			err := b.CallQoderWithOpts(context.Background(), "codex", nil, "qfmodel", nil, CallOpts{}, func(Delta) { emitted++ })
			var upstream *UpstreamError
			if !errors.As(err, &upstream) || ErrorStatus(err) != 429 || hits.Load() != 1 || emitted != wantEmitted {
				t.Fatal(err, hits.Load(), emitted)
			}
		})
	}
}

func TestQueueWorkerPanicSignalsWaiter(t *testing.T) {
	ctx, snapshot := WithQueueDiagnostics(t.Context())
	ctx = WithQueueDispatchCheck(ctx, func(context.Context) error { panic("private fixture") })
	ready, err := (&Bridge{}).waitWithBudget(ctx, time.Now().Add(time.Second), "https://fixture.invalid", map[string]any{"request_set_id": "probe"}, nil, queueState{Model: "fixture"})
	if ready || !errors.Is(err, taskguard.ErrPanic) || snapshot().ExitReason != "internal_error" {
		t.Fatal(ready, err, snapshot())
	}
}

func TestQueueRecoveryAndTermination(t *testing.T) {
	for _, mode := range []string{"ready", "progress", "unsupported", "rejected", "invalid", "cancel", "revoke", "diagnostic", "after_output", "budget"} {
		t.Run(mode, func(t *testing.T) {
			var sends, queries atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/ask/finish") {
					w.WriteHeader(204)
					return
				}
				if r.Method == "GET" {
					queries.Add(1)
					if r.URL.Path != "/algo/api/v2/service/ask/queue/status" || r.URL.Query().Get("requestSetId") == "" || r.URL.Query().Get("modelKey") != "qfmodel" || r.Header.Get("X-Request-ID") == "" || r.Header.Get("X-Session-ID") == "" {
						t.Error("lost queue identity")
					}
					switch mode {
					case "progress":
						if queries.Load() == 1 {
							fmt.Fprint(w, `{"isQueued":true,"queueCount":2,"retryAfterSeconds":0}`)
						} else {
							fmt.Fprint(w, `{"isQueued":false,"queueCount":0,"serviceAvailable":true}`)
						}
					case "unsupported":
						w.WriteHeader(404)
					case "rejected":
						w.WriteHeader(403)
						fmt.Fprint(w, `{"message":"permission denied"}`)
					case "invalid":
						fmt.Fprint(w, `{"code":0}`)
					case "cancel":
						cancel()
						<-r.Context().Done()
					case "revoke":
						fmt.Fprint(w, `{"isQueued":false}`)
					default:
						fmt.Fprint(w, `{"data":{"isQueued":false}}`)
					}
					return
				}
				count := sends.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				emit := func(raw string) {
					encoded, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": raw})
					fmt.Fprintf(w, "data: %s\n\n", encoded)
				}
				if count == 1 || mode == "budget" {
					if mode == "after_output" {
						emit(`{"choices":[{"delta":{"content":"first"}}]}`)
					}
					_, business, _ := queueErrorFixture()
					emit(business)
					return
				}
				emit(`{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`)
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()
			sess, e := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
			if e != nil {
				t.Fatal(e)
			}
			b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
			var beats, waits atomic.Int32
			call := provider.Invocation{Diagnostic: mode == "diagnostic", Wait: func(ctx context.Context, fn func(context.Context) error) error { waits.Add(1); return fn(ctx) }}
			ctx = provider.WithInvocation(ctx, call)
			ctx, snapshot := WithQueueDiagnostics(ctx)
			ctx = WithQueueDispatchCheck(ctx, func(context.Context) error {
				if mode == "revoke" && queries.Load() > 0 {
					return errors.New("revoked")
				}
				return nil
			})
			ctx = withQueueHeartbeat(ctx, func() { beats.Add(1) })
			var out strings.Builder
			err := b.CallQoderWithOpts(ctx, "codex", nil, "qfmodel", nil, CallOpts{Stream: true}, func(d Delta) { out.WriteString(d.Content) })
			diagnostic := snapshot()
			if mode == "diagnostic" || mode == "after_output" {
				if diagnostic != nil {
					t.Fatal("non-waiting call produced queue diagnostic", diagnostic)
				}
			} else {
				if diagnostic == nil || diagnostic.WaitMS < 0 || diagnostic.Queries != int(queries.Load()) {
					t.Fatal("lost queue observation", diagnostic, queries.Load())
				}
				reasons := map[string]string{"ready": "ready", "progress": "ready", "unsupported": "unsupported", "rejected": "rejected", "invalid": "invalid_status", "cancel": "canceled", "revoke": "ready", "budget": "ready"}
				if diagnostic.ExitReason != reasons[mode] {
					t.Fatal("wrong wait result", diagnostic)
				}
				expectedWaits := 1
				if mode == "budget" {
					expectedWaits = 2
				}
				if diagnostic.Waits != expectedWaits {
					t.Fatal("waits not accumulated", diagnostic)
				}
				if mode == "progress" && (diagnostic.FirstCount != nil || diagnostic.LastCount == nil || *diagnostic.LastCount != 0 || diagnostic.Available == nil || !*diagnostic.Available || diagnostic.Queued == nil || *diagnostic.Queued || diagnostic.Queries != 2 || diagnostic.WaitMS < 450) {
					t.Fatal("progress or zero state lost", diagnostic)
				}
			}
			switch mode {
			case "progress":
				if err != nil || sends.Load() != 2 || out.String() != "OK" {
					t.Fatal(err, sends.Load(), out.String())
				}
			case "ready":
				if err != nil || out.String() != "OK" || sends.Load() != 2 || queries.Load() != 1 || beats.Load() != 1 || waits.Load() != 1 {
					t.Fatal(err, out.String(), sends.Load(), queries.Load(), beats.Load(), waits.Load())
				}
			case "budget":
				if err == nil || sends.Load() != 3 || queries.Load() != 2 {
					t.Fatal(err, sends.Load(), queries.Load())
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || sends.Load() != 1 {
					t.Fatal(err, sends.Load())
				}
			case "revoke":
				if err == nil || err.Error() != "revoked" || sends.Load() != 1 {
					t.Fatal(err, sends.Load())
				}
			case "rejected":
				if ErrorStatus(err) != 403 || sends.Load() != 1 {
					t.Fatal(err, sends.Load())
				}
			case "diagnostic", "after_output":
				if err == nil || queries.Load() != 0 || sends.Load() != 1 {
					t.Fatal(err, sends.Load(), queries.Load())
				}
			default:
				if err == nil || sends.Load() != 1 || queries.Load() != 1 {
					t.Fatal(err, sends.Load(), queries.Load())
				}
			}
		})
	}
}

func TestQueueStateProgressAndBounds(t *testing.T) {
	now := time.Now()
	waiting, done := true, false
	state := queueState{Queued: &waiting}
	key := queueStuckKey(state)
	if _, _, stalled := queueProgress(state, key, now.Add(-5*time.Minute), now); !stalled {
		t.Fatal("stalled queue not stopped")
	}
	if _, _, stalled := queueProgress(state, key, now.Add(-4*time.Minute), now); stalled {
		t.Fatal("queue stopped early")
	}
	count := 2.
	state.Count = &count
	if _, _, stalled := queueProgress(state, key, now.Add(-time.Hour), now); stalled {
		t.Fatal("stopped with others ahead")
	}
	state.Count = nil
	state.Queued = &done
	if _, _, stalled := queueProgress(state, queueStuckKey(state), now.Add(-time.Hour), now); stalled {
		t.Fatal("ready queue stopped")
	}

	for _, raw := range []string{`{"data":"{\"isQueued\":false}"}`, `{"result":{"isQueued":false}}`} {
		s, ok := readQueueState([]byte(raw))
		if !ok || s.Queued == nil || *s.Queued {
			t.Fatal(raw, s, ok)
		}
	}
	if _, ok := readQueueState([]byte(`{"messages":[{"isQueued":true}]}`)); ok {
		t.Fatal("parsed user content")
	}
	if _, ok := readQueueState([]byte(strings.Repeat(" ", 65537))); ok {
		t.Fatal("accepted oversized status")
	}
	n := 2.
	s := queueState{Count: &n}
	if queueStuckKey(s) != "" {
		t.Fatal("stopped with others ahead")
	}
	n = 1
	if queueStuckKey(s) == "" {
		t.Fatal("missing stuck detector")
	}
	for _, n := range []float64{-1, 0, .1, 1, 300} {
		s.Retry = &n
		d := queuePause(s)
		if d < 500*time.Millisecond || d > 30*time.Second {
			t.Fatal(d)
		}
	}
}

func TestQueuedRequestsAcrossPublicProtocols(t *testing.T) {
	for _, proto := range []string{"chat", "messages", "responses"} {
		for _, streaming := range []bool{false, true} {
			for _, outcome := range []string{"queue-failure", "ok", "queued-406", "http-406", "sse-406", "partial-406", "http-context", "sse-context", "partial-context"} {
				t.Run(fmt.Sprintf("%s/stream=%v/%s", proto, streaming, outcome), func(t *testing.T) {
					var sends atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.Contains(r.URL.Path, "/ask/finish") {
							w.WriteHeader(204)
							return
						}
						if r.Method == "GET" {
							if outcome == "ok" || outcome == "queued-406" {
								fmt.Fprint(w, `{"isQueued":false}`)
							} else {
								w.WriteHeader(404)
							}
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						var raw string
						if sends.Add(1) == 1 {
							if outcome == "http-context" || outcome == "sse-context" || outcome == "partial-context" {
								if outcome == "partial-context" {
									first, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"partial"}}]}`})
									fmt.Fprintf(w, "data: %s\n\n", first)
								}
								body := `{"code":400,"message":"Error in upstream response","type":"provider_error","details":{"error":{"message":"This model's maximum context length is 1048576 tokens. However, you requested 1050184 tokens."}}}`
								if outcome == "http-context" {
									w.WriteHeader(400)
									fmt.Fprint(w, body)
								} else {
									frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": body})
									fmt.Fprintf(w, "data: %s\n\n", frame)
								}
								return
							}
							if outcome == "http-406" {
								w.WriteHeader(406)
								fmt.Fprint(w, "Session blocked")
								return
							}
							if outcome == "partial-406" {
								first, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"partial"}}]}`})
								fmt.Fprintf(w, "data: %s\n\n", first)
							}
							if outcome == "sse-406" || outcome == "partial-406" {
								raw = `{"code":"406","msg":"Session blocked"}`
							} else {
								_, raw, _ = queueErrorFixture()
							}
						} else if outcome == "queued-406" {
							raw = `{"code":"406","msg":"Session blocked"}`
						} else {
							raw = `{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`
						}
						frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": raw})
						fmt.Fprintf(w, "data: %s\n\n", frame)
					}))
					defer srv.Close()
					sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
					if err != nil {
						t.Fatal(err)
					}
					b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
					req := map[string]any{"model": "qfmodel", "stream": streaming, "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "input": "hi"}
					w := httptest.NewRecorder()
					switch proto {
					case "chat":
						_, err = b.ServeChat(t.Context(), w, req)
					case "messages":
						_, err = b.ServeClaude(t.Context(), w, req)
					case "responses":
						_, err = b.ServeCodex(t.Context(), w, req)
					}
					text := w.Body.String()
					switch outcome {
					case "ok":
						if err != nil || !strings.Contains(text, "OK") || sends.Load() != 2 {
							t.Fatal(err, text, sends.Load())
						}
					case "http-context", "sse-context", "partial-context":
						want := 400
						if outcome == "partial-context" && streaming {
							want = 200
							if !strings.Contains(text, "partial") {
								t.Fatal(text)
							}
						}
						if err == nil || ErrorStatus(err) != 400 || w.Code != want || sends.Load() != 1 || !strings.Contains(text, "context_length_exceeded") {
							t.Fatal(err, w.Code, sends.Load(), text)
						}
					case "queued-406", "http-406", "sse-406", "partial-406":
						var rejected *UpstreamError
						wantSends, wantStatus := int32(1), 400
						if outcome == "queued-406" {
							wantSends = 2
							if streaming {
								wantStatus = 200
							}
						}
						if outcome == "partial-406" && streaming {
							wantStatus = 200
							if !strings.Contains(text, "partial") {
								t.Fatal("delivered content lost", text)
							}
						}
						if !errors.As(err, &rejected) || rejected.ErrType != ErrTypeContentFilter || w.Code != wantStatus ||
							sends.Load() != wantSends || !strings.Contains(text, `"type":"content_filter"`) || !strings.Contains(text, `"code":406`) {
							t.Fatal(outcome, err, w.Code, sends.Load(), text)
						}
					default:
						if err == nil || sends.Load() != 1 {
							t.Fatal("queue refusal became success", err, text)
						}
					}
					if streaming && (outcome == "ok" || outcome == "queued-406" || outcome == "queue-failure") {
						if !strings.Contains(text, ": queued\n\n") {
							t.Fatal("missing queue heartbeat", text)
						}
					} else if !streaming {
						if strings.Contains(text, ": queued") {
							t.Fatal("SSE in JSON", text)
						}
						var v any
						if json.Unmarshal(w.Body.Bytes(), &v) != nil {
							t.Fatal("invalid nonstream response", text)
						}
					}
				})
			}
		}
	}
}

func TestAllowancePaidConfirmationIsExplicitAndLocal(t *testing.T) {
	for _, tc := range []struct {
		name, body                        string
		enabled, stream, output, rejected bool
		wantSends                         int32
		wantStatus                        int
	}{
		{"off", `{"code":146,"message":"Daily allowance exhausted"}`, false, false, false, false, 1, 429},
		{"enabled", `{"code":"145","message":"Free usage limit reached"}`, true, false, false, false, 2, 0},
		{"stream", `{"code":146,"message":"Daily allowance exhausted"}`, true, true, false, false, 2, 0},
		{"second refusal", `{"code":146,"message":"Daily allowance exhausted"}`, true, false, false, true, 2, 429},
		{"plain text", "User quota exhausted", true, false, false, false, 1, 429},
		{"pack warning", `{"code":147,"message":"Daily allowance exhausted"}`, true, false, false, false, 1, 429},
		{"diagnostic", `{"code":146,"message":"Daily allowance exhausted"}`, true, false, false, false, 1, 429},
		{"signed out", `{"code":105,"message":"Daily allowance exhausted"}`, true, false, false, false, 1, 403},
		{"after output", `{"code":146,"message":"Daily allowance exhausted"}`, true, true, true, false, 1, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := sends.Add(1)
				if got := r.Header.Get("Cosy-Paid-Confirmed"); (n == 2 && got != "true") || (n != 2 && got != "") {
					t.Errorf("request %d carried confirmation %q", n, got)
				}
				emit := func(status int, raw string) {
					frame, _ := json.Marshal(map[string]any{"statusCodeValue": status, "body": raw})
					fmt.Fprintf(w, "data: %s\n\n", frame)
				}
				if n == 2 && !tc.rejected {
					emit(200, `{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`)
					fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}
				if tc.stream {
					if tc.output {
						emit(200, `{"choices":[{"delta":{"content":"partial"}}]}`)
					}
					emit(403, tc.body)
					return
				}
				w.WriteHeader(403)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
			if err != nil {
				t.Fatal(err)
			}
			b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: server.URL}
			ctx := WithContinueWithCredits(t.Context(), func() bool { return tc.enabled })
			if tc.name == "diagnostic" {
				ctx = provider.WithInvocation(ctx, provider.Invocation{Diagnostic: true})
			}
			err = b.CallQoderWithOpts(ctx, "codex", nil, "qfmodel", nil, CallOpts{Stream: true}, func(Delta) {})
			if sends.Load() != tc.wantSends || tc.wantStatus == 0 && err != nil || tc.wantStatus != 0 && ErrorStatus(err) != tc.wantStatus {
				t.Fatal(sends.Load(), err, ErrorStatus(err))
			}
		})
	}
}

func TestQuota112AcrossErrorEnvelopes(t *testing.T) {
	for _, code := range []string{`112`, `"112"`} {
		raw := `{"code":` + code + `,"message":"quota exhausted","pricingUrl":"https://example.invalid/pricing"}`
		wrapper, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": raw})
		d := ExtractDelta(string(wrapper))
		var upstream *UpstreamError
		if !errors.As(d.Err, &upstream) || upstream.ErrType != ErrTypeQuota || ErrorStatus(d.Err) != 429 || isRetryableStreamError(d.Err) {
			t.Fatal(d.Err)
		}
		for _, status := range []int{401, 402} {
			if ErrorStatus(NewUpstreamError(status, raw)) != status {
				t.Fatal(status)
			}
		}
	}
	if resourceFailure(`{"message":"code 112 quota exhausted"}`, 0) != "" {
		t.Fatal("matched free text")
	}
}

func TestQoderContentFilterFromErrorEnvelope(t *testing.T) {
	for _, raw := range []string{
		`{"statusCodeValue":406,"body":"Session blocked"}`,
		`{"statusCodeValue":200,"body":"{\"code\":406,\"msg\":\"Session blocked\"}"}`,
	} {
		d := ExtractDelta(raw)
		got := wireError(d.Err, "qoder_error")
		if got["type"] != ErrTypeContentFilter || got["code"] != 406 || ErrorStatus(d.Err) != 400 || isRetryableStreamError(d.Err) {
			t.Fatal(raw, got, d.Err)
		}
	}
	err := NewUpstreamError(406, `{"code":416,"message":"another refusal"}`)
	if err.ErrType == ErrTypeContentFilter {
		t.Fatal("HTTP status hid another business code")
	}
}

func TestQueueExitPreservesReasonAndDeadline(t *testing.T) {
	_, raw, _ := queueErrorFixture()
	initial := NewStreamBusinessError(raw)
	for _, tc := range []struct {
		cause   error
		expired bool
		status  int
		kind    string
	}{
		{errQueueStalled, false, 503, ErrTypeQueueStalled},
		{context.DeadlineExceeded, false, 503, ErrTypeQueueTimeout},
		{context.DeadlineExceeded, true, 504, ErrTypeQueueTimeout},
	} {
		err := queueWaitError(initial, tc.cause, tc.expired)
		var ue *UpstreamError
		if !errors.As(err, &ue) || ErrorStatus(err) != tc.status || ue.ErrType != tc.kind || ue.Detail != raw || !errors.Is(err, tc.cause) || ue.RetryAfter != 30*time.Second {
			t.Fatal(err, ue)
		}
		for _, write := range []func(http.ResponseWriter, error){WriteErr, WriteClaudeErr, WriteCodexErr} {
			w := httptest.NewRecorder()
			write(w, err)
			if w.Code != tc.status || w.Header().Get("Retry-After") != "30" || !strings.Contains(w.Body.String(), "排队") {
				t.Fatal(w.Code, w.Body.String())
			}
		}
	}
	if err := queueWaitError(initial, context.Canceled, true); !errors.Is(err, context.Canceled) || ErrorStatus(err) != 499 {
		t.Fatal(err)
	}
	if ErrorStatus(context.DeadlineExceeded) != 504 {
		t.Fatal("bare deadline became 500")
	}
}

func TestStalledQueueFallsBackOnlyBeforeOutput(t *testing.T) {
	for _, mode := range []string{"fallback", "revoked", "deadline", "cancel", "after_output"} {
		t.Run(mode, func(t *testing.T) {
			previous := queueNow
			defer func() { queueNow = previous }()
			now := time.Now()
			ticks := 0
			queueNow = func() time.Time {
				ticks++
				if ticks > 1 {
					return now.Add(6 * time.Minute)
				}
				return now
			}
			var bad, good, queries, nextCalls atomic.Int32
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			if mode == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			defer cancel()
			ticket, business, _ := queueErrorFixture()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/ask/finish") {
					w.WriteHeader(204)
					return
				}
				if r.Method == "GET" {
					queries.Add(1)
					if mode == "deadline" {
						<-r.Context().Done()
						return
					}
					if mode == "cancel" {
						cancel()
						<-r.Context().Done()
						return
					}
					fmt.Fprint(w, ticket)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				emit := func(raw string) {
					frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": raw})
					fmt.Fprintf(w, "data: %s\n\n", frame)
				}
				if r.URL.Path == "/good" {
					good.Add(1)
					emit(`{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`)
					return
				}
				bad.Add(1)
				if mode == "after_output" {
					emit(`{"choices":[{"delta":{"content":"first"}}]}`)
				}
				emit(business)
			}))
			defer srv.Close()
			sess, e := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
			if e != nil {
				t.Fatal(e)
			}
			b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
			other := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL + "/good"}
			ctx = WithAccountFallback(ctx, func(ctx context.Context, model string, err error) (*Bridge, error) {
				nextCalls.Add(1)
				var ue *UpstreamError
				if !errors.As(err, &ue) || ue.ErrType != ErrTypeQueueStalled || ErrorStatus(err) != 503 {
					t.Fatalf("lost queue exit: %v", err)
				}
				if mode == "revoked" {
					return nil, provider.NewAPIError(403, "revoked", "account_not_allowed")
				}
				return other, nil
			})
			ctx, snapshot := WithQueueDiagnostics(ctx)
			var content strings.Builder
			err := b.CallQoderWithOpts(ctx, "codex", nil, "qfmodel", nil, CallOpts{}, func(d Delta) { content.WriteString(d.Content) })
			diagnostic := snapshot()
			if mode == "after_output" {
				if diagnostic != nil {
					t.Fatal("output replay acquired diagnostic", diagnostic)
				}
			} else {
				reason := "stalled"
				if mode == "deadline" {
					reason = "timeout"
				}
				if mode == "cancel" {
					reason = "canceled"
				}
				if diagnostic == nil || diagnostic.ExitReason != reason || diagnostic.Queries != 1 || diagnostic.Waits != 1 {
					t.Fatal("queue exit observation lost", diagnostic)
				}
			}
			if bad.Load() != 1 {
				t.Fatal("replayed queued request", bad.Load())
			}
			switch mode {
			case "fallback":
				if err != nil || good.Load() != 1 || nextCalls.Load() != 1 || content.String() != "OK" {
					t.Fatal(err, good.Load(), nextCalls.Load(), content.String())
				}
			case "deadline":
				if !errors.Is(err, context.DeadlineExceeded) || ErrorStatus(err) != 504 || nextCalls.Load() != 0 {
					t.Fatal(err, nextCalls.Load())
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || ErrorStatus(err) != 499 || nextCalls.Load() != 0 {
					t.Fatal(err, nextCalls.Load())
				}
			case "revoked":
				if err == nil || good.Load() != 0 || nextCalls.Load() != 1 {
					t.Fatal(err, good.Load())
				}
			case "after_output":
				if err == nil || good.Load() != 0 || nextCalls.Load() != 0 || queries.Load() != 0 || content.String() != "first" {
					t.Fatal(err, good.Load(), nextCalls.Load(), content.String())
				}
			}
		})
	}
}

func TestQueueDiagnosticsRemainBoundedAndIgnoreLateUpdates(t *testing.T) {
	ctx, snapshot := WithQueueDiagnostics(t.Context())
	d := ctx.Value(queueDiagnosticsKey{}).(*queueDiagnostics)
	if snapshot() != nil {
		t.Fatal("normal request has queue diagnostic")
	}
	n := float64(3)
	queued := true
	first := &queueObservation{started: time.Now().Add(-2 * time.Second), value: provider.QueueDiagnostics{FirstCount: queueCount(&n)}}
	first.observe(queueState{Count: &n, Queued: &queued})
	first.query()
	first.queryStatus(200)
	d.finish(first, false, errQueueStalled)
	previous := snapshot()
	zero := float64(0)
	ready := false
	second := &queueObservation{started: time.Now().Add(-time.Second)}
	for i := 0; i < 10000; i++ {
		second.observe(queueState{Count: &zero, Queued: &ready})
		second.query()
		second.queryStatus(200)
	}
	d.finish(second, true, nil)
	second.observe(queueState{Count: &n, Queued: &queued})
	second.query()
	second.queryStatus(500)
	second.reason("rejected")
	got := snapshot()
	if got.Waits != 2 || got.WaitMS < 3000 || got.Queries != 10001 || got.FirstCount == nil || *got.FirstCount != 3 || got.LastCount == nil || *got.LastCount != 0 || got.LastHTTPStatus != 200 || got.ExitReason != "ready" || previous.Waits != 1 || previous.ExitReason != "stalled" {
		t.Fatal(got, previous)
	}
	raw, err := json.Marshal(got)
	if err != nil || len(raw) > 512 {
		t.Fatal("unbounded observation", len(raw), err)
	}
	for _, n := range []float64{-1, .5} {
		if queueCount(&n) != nil {
			t.Fatal("invalid queue count accepted", n)
		}
	}
}

func BenchmarkQueueDiagnostics(b *testing.B) {
	b.Run("no_queue", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, snapshot := WithQueueDiagnostics(b.Context())
			if snapshot() != nil {
				b.Fatal("unexpected queue")
			}
		}
	})
	b.Run("100_queries", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx, snapshot := WithQueueDiagnostics(b.Context())
			d := ctx.Value(queueDiagnosticsKey{}).(*queueDiagnostics)
			o := &queueObservation{started: time.Now()}
			waiting := true
			count := float64(2)
			for j := 0; j < 100; j++ {
				o.query()
				o.queryStatus(200)
				o.observe(queueState{Queued: &waiting, Count: &count})
			}
			d.finish(o, true, nil)
			if snapshot().Queries != 100 {
				b.Fatal("missing queries")
			}
		}
	})
}

func TestQueueUnavailableReadinessAndLeaseRelease(t *testing.T) {
	no, yes := false, true
	if queueReady(queueState{Queued: &no, Available: &no}) || !queueReady(queueState{Queued: &no, Available: &yes}) {
		t.Fatal("service readiness ignored")
	}
	now := time.Now()
	state := queueState{Queued: &no, Available: &no}
	_, _, stalled := queueProgress(state, queueStuckKey(state), now.Add(-6*time.Minute), now)
	if !stalled {
		t.Fatal("unavailable queue never stops")
	}
	var sends, queries atomic.Int32
	finished := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/ask/finish") {
			var wire strings.Builder
			_, _ = io.Copy(&wire, r.Body)
			plain, err := cosy.Decode(wire.String())
			if err != nil {
				t.Error(err)
			}
			var outer struct {
				Payload string `json:"payload"`
				Version string `json:"encodeVersion"`
			}
			if json.Unmarshal(plain, &outer) != nil || outer.Version != "1" || r.URL.Query().Get("Encode") != "1" || r.Header.Get("Authorization") == "" {
				t.Error("invalid signed finish")
			}
			var payload map[string]any
			json.Unmarshal([]byte(outer.Payload), &payload)
			finished <- payload
			w.WriteHeader(204)
			return
		}
		if r.Method == "GET" {
			n := queries.Add(1)
			fmt.Fprintf(w, `{"isQueued":false,"serviceAvailable":%t,"retryAfterSeconds":0,"queueCount":0}`, n > 1)
			return
		}
		n := sends.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, business, _ := queueErrorFixture()
			frame, _ := json.Marshal(map[string]any{"statusCodeValue": 403, "body": business})
			fmt.Fprintf(w, "data: %s\n\n", frame)
			return
		}
		frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
	}))
	defer srv.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
	if err = b.CallQoderWithOpts(t.Context(), "codex", nil, "qfmodel", nil, CallOpts{}, func(Delta) {}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-finished:
		if got["model_key"] != "qfmodel" || got["user_id"] != "fixture" || got["request_set_id"] == "" || got["time_consumed"].(float64) < 0 {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queue lease not released")
	}
	if sends.Load() != 2 || queries.Load() != 2 {
		t.Fatal("resent before service available", sends.Load(), queries.Load())
	}
}

func TestGroupQueueBudgetStopsBeforeHeartbeat(t *testing.T) {
	ticket, _, _ := queueErrorFixture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, ticket) }))
	defer srv.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess)}
	remaining := 80 * time.Millisecond
	resumed := false
	ctx := provider.WithInvocation(t.Context(), provider.Invocation{RouteFallback: true, Wait: func(ctx context.Context, wait func(context.Context) error) error {
		err := wait(ctx)
		resumed = err == nil && ctx.Err() == nil
		return err
	}})
	ctx = context.WithValue(ctx, queueBudgetKey{}, &remaining)
	ctx = withQueueHeartbeat(ctx, func() { t.Error("committed pending route") })
	state, _ := readQueueState([]byte(ticket))
	ok, err := b.waitWithBudget(ctx, time.Now().Add(time.Second), srv.URL, map[string]any{"request_set_id": "test", "model_key": "qfmodel"}, nil, state)
	failure := queueWaitError(&UpstreamError{ErrType: "upstream_queued", Detail: ticket}, err, false)
	if !resumed || ErrorStatus(failure) != 429 || IsTransientTransport(failure) || wireError(failure, "")["type"] != "upstream_queued" {
		t.Fatal("queue budget prevented route fallback", resumed, failure)
	}
	if ok || !errors.Is(err, errQueueBudget) || remaining > 0 {
		t.Fatal(ok, err, remaining)
	}
}
