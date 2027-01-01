package trae

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

const v5History = "event: context_config\ndata: {\"context_id\":\"ctx\"}\n\nevent: history\ndata: {\"history\":{\"history_id\":\"h\"}}\n\n"
const v5Answer = "event: output_text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\"}\n\n"

func v5Round(n int) provider.ServeRequest {
	req := taskInput("m", n%2 == 0)
	req.Caller.AppID = 1
	req.Headers = http.Header{"X-Session-Id": {"s"}}
	messages := []any{map[string]any{"role": "system", "content": "sys"}, map[string]any{"role": "user", "content": strings.Repeat("x", 4096)}}
	for i := 1; i < n; i++ {
		messages = append(messages, map[string]any{"role": "assistant", "content": "ok"}, map[string]any{"role": "user", "content": fmt.Sprint(i)})
	}
	req.Payload["messages"] = messages
	return req
}

func TestV5Conversation(t *testing.T) {
	for _, mode := range []string{"normal", "caller", "session", "history", "answer", "system", "tool-change", "no-session", "expired", "compaction", "consumed", "denied", "quota", "lost", "missing", "partial", "settled", "no-history"} {
		t.Run(mode, func(t *testing.T) {
			var sends atomic.Int32
			r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				if mode == "settled" && q.URL.Path == "/api/v1/commercial/get_session_usage" {
					fmt.Fprintf(w, `{"credits_float":%d}`, sends.Load())
					return
				}
				n := sends.Add(1)
				if q.URL.Path != v5Path {
					t.Error(q.URL.Path)
					w.WriteHeader(500)
					return
				}
				wantDelta := n == 2
				switch mode {
				case "caller", "session", "history", "answer", "system", "tool-change", "no-session", "expired":
					wantDelta = false
				}
				if n == 3 && mode == "normal" {
					wantDelta = true
				}
				if (q.ContentLength < 4096) != wantDelta {
					t.Errorf("request %d, expected delta %t, bytes %d", n, wantDelta, q.ContentLength)
				}
				if n == 2 {
					switch mode {
					case "no-history":
						io.WriteString(w, v5Answer)
						return
					case "consumed":
						io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":10}\n\n")
						fallthrough
					case "lost":
						io.WriteString(w, "event: error\ndata: {\"code\":4000,\"message\":\"context not found\"}\n\n")
						return
					case "missing":
						w.WriteHeader(404)
						return
					case "quota":
						w.WriteHeader(429)
						io.WriteString(w, `{"code":4011}`)
						return
					case "compaction":
						io.WriteString(w, "event: request_completion\ndata: {\"status\":\"compaction_required\"}\n\n")
						return
					case "partial":
						io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"partial\"}\n\nevent: error\ndata: {\"code\":4000}\n\n")
						return
					case "normal":
						io.WriteString(w, "event: history\ndata: {\"history\":{\"history_id\":\"new\",\"replaces_history_ids\":[\"h\"]}}\n\n"+v5Answer)
						return
					}
				}
				io.WriteString(w, v5History+v5Answer)
			})
			if mode == "settled" {
				if err := r.db.SaveSettings(map[string]string{"trae_settled_usage": "1"}); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if _, err := r.Serve(ctx, v5Round(1)); err != nil {
				t.Fatal(err)
			}
			q := v5Round(2)
			msgs := taskList(q.Payload["messages"])
			switch mode {
			case "caller":
				q.Caller.AppID++
			case "session":
				q.Headers.Set("X-Session-Id", "other")
			case "no-session":
				q.Headers = nil
			case "system":
				asBillingMap(msgs[0])["content"] = "new system"
			case "history":
				asBillingMap(msgs[1])["content"] = strings.Repeat("y", 4096)
			case "answer":
				asBillingMap(msgs[2])["content"] = "edited"
			case "tool-change":
				q.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "new"}}}
			case "expired":
				for _, s := range r.v5Sessions {
					s.at = time.Now().Add(-31 * time.Minute)
				}
			case "denied":
				ctx = provider.WithInvocation(ctx, provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error { return provider.ErrMaintenancePaused }})
			}
			report, err := r.Serve(ctx, q)
			switch mode {
			case "consumed", "partial":
				if !report.NoRouteReplay || sends.Load() != 2 || len(r.v5Sessions) != 0 {
					t.Fatal(report, sends.Load())
				}
			case "compaction", "quota":
				var api *provider.APIError
				if !errors.As(err, &api) || mode == "compaction" && api.Status != 400 || mode == "quota" && api.Status != 429 || sends.Load() != 2 || len(r.v5Sessions) != 0 {
					t.Fatal(err, sends.Load())
				}
			case "no-history":
				if err != nil || len(r.v5Sessions) != 0 {
					t.Fatal("stale continuation retained", err)
				}
				if _, err = r.Serve(ctx, v5Round(3)); err != nil || sends.Load() != 3 {
					t.Fatal(err, sends.Load())
				}
			case "denied":
				if err == nil || sends.Load() != 1 {
					t.Fatal(err, sends.Load())
				}
			case "normal":
				for _, s := range r.v5Sessions {
					if strings.Join(s.history, ",") != "new" {
						t.Fatal(s.history)
					}
				}
				if _, err := r.Serve(ctx, v5Round(3)); err != nil || sends.Load() != 3 {
					t.Fatal(err, sends.Load())
				}
			case "lost", "missing":
				if err != nil || sends.Load() != 3 {
					t.Fatal(err, sends.Load())
				}
			default:
				if err != nil || sends.Load() != 2 {
					t.Fatal(err, sends.Load())
				}
			}
		})
	}
}

func TestV5ToolContinuation(t *testing.T) {
	req := v5Round(1)
	req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}
	r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
		io.WriteString(w, v5History+"event: tool_call_delta\ndata: {\"tool_call_id\":\"c1\",\"tool_name\":\"DeferExecuteTool\",\"arguments_delta\":\"{\\\"toolName\\\":\\\"lookup\\\",\\\"params\\\":{}}\"}\n\nevent: request_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n")
	})
	if _, err := r.Serve(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(r.v5Sessions) != 1 {
		t.Fatal("missing tool context")
	}
	for _, s := range r.v5Sessions {
		fn := map[string]any{"name": "lookup", "arguments": "{}"}
		reply := map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c1", "function": fn}}}
		result := map[string]any{"role": "tool", "tool_call_id": "c1", "content": "value"}
		tail := []any{reply, result}
		input := s.delta(tail)
		raw := taskJSON(input)
		if input == nil || !strings.Contains(raw, `"tool_name":"DeferExecuteTool"`) || strings.Count(raw, `"value"`) != 1 || strings.Contains(raw, `"output":`) {
			t.Fatal(input)
		}
		p, err := v5DeltaBody(s, input, upstream.ModelInfo{UseMaxMode: true, ReasoningOptions: []string{"light"}}, map[string]any{"reasoning_effort": "low"})
		if err != nil || p["after_compaction"] != true || p["run_context"] != nil || asBillingMap(p["options"])["reasoning_effort_level"] != "light" || p["context_id"] != "ctx" {
			t.Fatal(err, p)
		}
		result["tool_call_id"] = "bad"
		if s.delta(tail) != nil {
			t.Fatal("foreign tool result")
		}
		result["tool_call_id"] = "c1"
		fn["arguments"] = "changed"
		if s.delta(tail) != nil {
			t.Fatal("modified call")
		}
		fn["arguments"] = "{}"
		result["content"] = []any{map[string]any{"type": "image"}}
		if s.delta(tail) != nil {
			t.Fatal("lost image")
		}
	}
}

func TestV5SessionOwnership(t *testing.T) {
	r := &Runtime{}
	key := v5SessionKey{scope: "s"}
	first, _ := r.reserveV5(key)
	second, prior := r.reserveV5(key)
	if prior != nil {
		t.Fatal("shared unfinished context")
	}
	r.finishV5Session(&v5Turn{exchange: first}, false)
	if r.v5Sessions[key] != second.next {
		t.Fatal("older failure invalidated current turn")
	}
	for i := range 70 {
		r.reserveV5(v5SessionKey{scope: fmt.Sprint(i)})
	}
	if len(r.v5Sessions) != 64 {
		t.Fatal("unbounded session table")
	}
}

func TestV5ConcurrentBranches(t *testing.T) {
	r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) { io.WriteString(w, v5History+v5Answer) })
	if _, err := r.Serve(t.Context(), v5Round(1)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, err := r.Serve(t.Context(), v5Round(2)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(r.v5Sessions) != 1 {
		t.Fatal("lost current session")
	}
}

type v5CancelWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *v5CancelWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(data)
	w.cancel()
	return n, err
}

func TestV5ClientStop(t *testing.T) {
	stopped := make(chan struct{}, 2)
	var calls atomic.Int32
	r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/api/agent/v5/stop" {
			if q.Host != "api5-normal.mchost.guru" || q.Method != "POST" || q.Header.Get("X-Ide-Token") != "fixture" || q.Header.Get("X-Request-Pin") == "" {
				t.Error("misrouted cancel")
			}
			calls.Add(1)
			stopped <- struct{}{}
			return
		}
		io.WriteString(w, v5History+"event: output_text_delta\ndata: {\"delta\":\"partial\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-q.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("generation left running")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	req := v5Round(1)
	req.Payload["stream"] = true
	req.Writer = &v5CancelWriter{httptest.NewRecorder(), cancel}
	r.Serve(ctx, req)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("missing cancel", ctx.Err())
	}
	if calls.Load() != 1 || len(r.v5Sessions) != 0 {
		t.Fatal(calls.Load(), len(r.v5Sessions))
	}
}

func BenchmarkV5Continuation(b *testing.B) {
	a := &auth.Auth{UID: "test", Variant: "cn", AccessToken: "test"}
	m := upstream.ModelInfo{ConfigName: "m"}
	for _, n := range []int{1, 6000} {
		req := v5Round(1)
		msgs := make([]any, n)
		for i := range msgs {
			msgs[i] = map[string]any{"role": "user", "content": "测试 <a> && b"}
		}
		body := req.Payload
		body["messages"] = msgs
		r := &Runtime{}
		ex, _, _ := r.beginV5Session("s", "id", v5URL, a, m, body)
		saved := ex.next
		saved.contextID = "c"
		saved.history = []string{"h"}
		saved.turn = map[string]string{"conversation_id": randomID(), "user_message_id": randomID()[:24], "agent_run_id": randomID()[:20]}
		saved.reply = sha256.Sum256([]byte("ok"))
		body["messages"] = append(msgs, map[string]any{"role": "assistant", "content": "ok"}, map[string]any{"role": "user", "content": "next"})
		for _, path := range []string{"full", "miss"} {
			b.Run(fmt.Sprintf("%d/%s", n, path), func(b *testing.B) {
				var size int64
				for b.Loop() {
					if path == "miss" {
						_, prior, _ := r.beginV5Session("fresh", "id", v5URL, a, m, body)
						if prior != nil {
							b.Fatal("unexpected match")
						}
					}
					p, _, err := v5Body(a, m, body, nil)
					if err != nil {
						b.Fatal(err)
					}
					req, err := agentRequest(a, v5URL, p, time.Now())
					if err != nil {
						b.Fatal(err)
					}
					size = req.ContentLength
				}
				b.ReportMetric(float64(size), "wire-B/op")
			})
		}
		b.Run(fmt.Sprintf("%d/hit", n), func(b *testing.B) {
			var size int64
			for b.Loop() {
				r.v5Sessions[ex.key] = saved
				_, prior, input := r.beginV5Session("s", "id", v5URL, a, m, body)
				if prior == nil {
					b.Fatal("miss")
				}
				p, e := v5DeltaBody(prior, input, m, body)
				if e != nil {
					b.Fatal(e)
				}
				req, e := agentRequest(a, v5URL, p, time.Now())
				if e != nil {
					b.Fatal(e)
				}
				size = req.ContentLength
			}
			b.ReportMetric(float64(size), "wire-B/op")
		})
	}
}

func TestV5DroppedSlotDoesNotKeepContext(t *testing.T) {
	const slot = "__trae_client_tool_slot_2"
	for _, kind := range []string{"direct", "wrapped", "text", "declared", "empty", "no-tools", "mixed-text"} {
		t.Run(kind, func(t *testing.T) {
			var n atomic.Int32
			r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				if n.Add(1) > 1 {
					t.Error("unexpected continuation")
					return
				}
				io.WriteString(w, v5History)
				switch kind {
				case "text", "no-tools", "mixed-text":
					msg := `{"tool_calls":[{"name":"__trae_client_tool_slot_2","arguments":{}}]}`
					if kind == "mixed-text" {
						msg = "Hi\n" + msg
					}
					fmt.Fprintf(w, "event: output_text_delta\ndata: {\"delta\":%q}\n\n", msg)
				case "wrapped":
					io.WriteString(w, "event: tool_call_delta\ndata: {\"tool_name\":\"DeferExecuteTool\",\"tool_call_id\":\"s\",\"arguments_delta\":\"{\\\"toolName\\\":\\\"__trae_client_tool_slot_2\\\",\\\"params\\\":{}}\"}\n\n")
				default:
					io.WriteString(w, "event: tool_call_delta\ndata: {\"tool_name\":\"__trae_client_tool_slot_2\",\"tool_call_id\":\"s\",\"arguments_delta\":\"{}\"}\n\n")
				}
				if kind != "declared" && kind != "empty" && kind != "no-tools" && kind != "mixed-text" {
					io.WriteString(w, "event: tool_call_delta\ndata: {\"tool_name\":\"lookup\",\"tool_call_id\":\"a\",\"arguments_delta\":\"{}\"}\n\n")
				}
				io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":17,\"completion_tokens\":2}\n\n")
				finish := "tool_calls"
				if kind == "no-tools" || kind == "mixed-text" {
					finish = "stop"
				}
				fmt.Fprintf(w, "event: request_completion\ndata: {\"finish_reason\":%q}\n\n", finish)
			})
			req := v5Round(1)
			req.Payload["stream"] = true
			name := "lookup"
			if kind == "declared" {
				name = slot
			}
			if kind != "no-tools" {
				req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": name}}}
			}
			report, err := r.Serve(t.Context(), req)
			out := req.Writer.(*httptest.ResponseRecorder).Body.String()
			if report.InputTokens != 17 || report.OutputTokens != 2 || !report.NoRouteReplay {
				t.Fatalf("lost usage after filtering %s: %+v", kind, report)
			}
			if kind == "empty" || kind == "no-tools" {
				if err == nil || report.Status == "ok" || strings.Contains(out, slot) || len(r.v5Sessions) > 0 {
					t.Fatal(report, out)
				}
				return
			}
			if err != nil || report.Status != "ok" || (kind == "declared") != (len(r.v5Sessions) == 1) || (kind == "declared") != strings.Contains(out, slot) {
				t.Fatal(kind, err, len(r.v5Sessions), out)
			}
			if kind == "mixed-text" {
				if !strings.Contains(out, "Hi") || report.FinishReason != "stop" {
					t.Fatal(out)
				}
			} else if !strings.Contains(out, `"name":"`+name+`"`) || strings.Contains(out, `"index":1`) {
				t.Fatal(out)
			}
		})
	}
}

func TestV5ContinuationSettlement(t *testing.T) {
	for _, mode := range []string{"delta", "rejected", "no-baseline", "rollback", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			var calls, reads atomic.Int32
			var firstID atomic.Value
			r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				if q.URL.Path == v5Path {
					n := calls.Add(1)
					if n == 2 && mode == "rejected" {
						w.WriteHeader(409)
						return
					}
					history := strings.Replace(v5History, `"history_id":"h"`, fmt.Sprintf(`"history_id":"h%d"`, n), 1)
					io.WriteString(w, history+"event: token_usage\ndata: {\"prompt_tokens\":100,\"completion_tokens\":8}\n\n"+v5Answer)
					return
				}
				var body map[string]string
				if q.URL.Path != "/api/v1/commercial/get_session_usage" || json.NewDecoder(q.Body).Decode(&body) != nil || body["session_id"] == "" {
					t.Error("wrong billing request")
					return
				}
				if reads.Add(1) == 1 {
					firstID.Store(body["session_id"])
					if mode == "no-baseline" {
						w.WriteHeader(403)
						return
					}
					io.WriteString(w, `{"credits_float":6,"extra_info":{"input_token":200,"cache_read_token":80}}`)
					return
				}
				if (body["session_id"] == firstID.Load()) == (mode == "rejected") {
					t.Error("wrong accepted request ID")
				}
				if mode == "no-baseline" && reads.Load() == 3 {
					io.WriteString(w, `{"credits_float":9,"extra_info":{"input_token":400,"cache_read_token":150}}`)
					return
				}
				if mode == "rollback" {
					io.WriteString(w, `{"credits_float":8,"extra_info":{"input_token":100,"cache_read_token":20}}`)
					return
				}
				io.WriteString(w, `{"credits_float":8,"extra_info":{"input_token":300,"cache_read_token":130}}`)
			})
			if err := r.db.SaveSettings(map[string]string{"trae_settled_usage": "1"}); err != nil {
				t.Fatal(err)
			}
			first, e := r.Serve(t.Context(), v5Round(1))
			if e != nil {
				t.Fatal(e)
			}
			if mode == "overlap" {
				for key := range r.v5Sessions {
					ex, prev := r.reserveV5(key)
					r.reserveV5(key)
					lease := settlementLease{r: r, v5: &v5Turn{billContinuation: true, baseline: prev.bill, exchange: ex}}
					if lease.settle(t.Context(), r.accounts[key.account].Auth, prev.turn["user_message_id"], map[string]any{}) != nil {
						t.Fatal("replaced session published a bill")
					}
					return
				}
				t.Fatal("no session")
			}
			second, e := r.Serve(t.Context(), v5Round(2))
			if e != nil {
				t.Fatal(e)
			}
			if mode == "no-baseline" {
				if reads.Load() != 2 || first.Credits != nil || second.Credits != nil {
					t.Fatal("invented bill")
				}
				third, err := r.Serve(t.Context(), v5Round(3))
				if err != nil || third.Credits == nil || *third.Credits != 1 || reads.Load() != 3 {
					t.Fatal("baseline did not recover", err, third, reads.Load())
				}
				return
			}
			if first.Credits == nil || *first.Credits != 6 || first.CachedTokens == nil || *first.CachedTokens != 40 {
				t.Fatal(first)
			}
			if mode == "rollback" {
				if second.Credits != nil {
					t.Fatal("counter reset billed")
				}
				return
			}
			want, cache := 2., 50
			if mode == "rejected" {
				want, cache = 8, 43
			}
			if second.Credits == nil || *second.Credits != want || second.CachedTokens == nil || *second.CachedTokens != cache || reads.Load() != 2 {
				t.Fatal(second, reads.Load())
			}
		})
	}
}
