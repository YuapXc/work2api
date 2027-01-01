package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
)

const stubChat = `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"t1","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`
const stubSSE = "data: " + `{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"t1","type":"function","function":{"name":"re"}}]}}]}` + "\n\ndata: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"ad","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: " + `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}` + "\n\ndata: [DONE]\n\n"
const okSSE = "data: " + `{"choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}` + "\n\ndata: [DONE]\n\n"

func zenFixture(t testing.TB, enabled bool, send fallbackTransport) *Runtime {
	transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transports.items[0].checking.Store(true)
	transports.items[0].client = &http.Client{Transport: send}
	cfg := Config{Anonymous: true, Retry: RetryConfig{MaxAttempts: 2, TimeoutSeconds: 3}}
	cfg.Upstream.Zen, cfg.Upstream.Anonymous = "https://zen.invalid", "https://zen.invalid"
	catalog := NewCatalog(TierZen, map[string]string{"fixture-free": "chat"})
	catalog.zen["fixture-free"] = true
	return &Runtime{ZenCorrectionEnabled: func() bool { return enabled }, cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: &nodePool{}, goNodes: &nodePool{}, anonymous: newAnonymousPool(true, transports, time.Second), catalog: catalog, goSubscription: &subscriptionState{}, ready: true}
}

func zenResponse(q *http.Request, status int, body string) *http.Response {
	typ := "application/json"
	if strings.HasPrefix(body, "data:") {
		typ = "text/event-stream"
	}
	return &http.Response{StatusCode: status, Request: q, Header: http.Header{"Content-Type": {typ}}, Body: io.NopCloser(strings.NewReader(body))}
}

func zenFixtureRequest(w http.ResponseWriter, stream bool) provider.ServeRequest {
	return provider.ServeRequest{Protocol: provider.ProtocolChat, Writer: w, Payload: map[string]any{"model": "opencode/fixture-free", "stream": stream, "messages": []any{map[string]any{"role": "user", "content": "Reply OK"}}}}
}

func TestZenCorrection(t *testing.T) {
	for _, tc := range []struct {
		name, first, last string
		status, calls     int
		stream            bool
	}{
		{"fragmented", stubSSE, okSSE, 200, 2, true},
		{"collapse", stubSSE, okSSE, 200, 2, false},
		{"json", stubChat, `{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}`, 200, 2, false},
		{"refused", stubSSE, `{"error":{"message":"rate limited"}}`, 429, 2, true},
		{"again", stubChat, stubChat, 200, 2, false},
		{"again-stream", stubSSE, stubSSE, 200, 2, true},
		{"disabled", stubSSE, "", 0, 1, true},
		{"budget", stubChat, "", 0, 1, false},
		{"normal", okSSE, "", 0, 1, true},
		{"text", strings.Replace(stubChat, "null", `"answer"`, 1), "", 0, 1, false},
		{"reasoning", strings.Replace(stubChat, "null", `null,"reasoning_content":"thought"`, 1), "", 0, 1, false},
		{"mixed", strings.Replace(stubChat, `"tool_calls":[`, `"tool_calls":[{"id":"t2","type":"function","function":{"name":"mcp_real","arguments":"{}"}},`, 1), "", 0, 1, false},
		{"length", strings.Replace(stubChat, `"finish_reason":"tool_calls"`, `"finish_reason":"length"`, 1), "", 0, 1, false},
		{"interrupted", strings.Split(stubSSE, "\n\n")[0] + "\n\n", "", 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var first *http.Request
			rt := zenFixture(t, tc.name != "disabled", func(q *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					first = q
					return zenResponse(q, 200, tc.first), nil
				}
				if calls != 2 || tc.calls != 2 {
					t.Fatal("unexpected extra send", calls)
				}
				if q.URL.String() != first.URL.String() || q.Header.Get("Authorization") != first.Header.Get("Authorization") || q.Header.Get("x-opencode-session") != first.Header.Get("x-opencode-session") {
					t.Fatal("identity changed")
				}
				var input map[string]any
				if json.NewDecoder(q.Body).Decode(&input) != nil {
					t.Fatal("json")
				}
				messages := jsonutil.SliceAt(input, "messages")
				if len(messages) != 4 || jsonutil.StringAt(messages[3].(map[string]any), "tool_call_id") != "t1" || !strings.Contains(jsonutil.StringAt(messages[3].(map[string]any), "content"), "read is unavailable") {
					t.Fatal(messages)
				}
				return zenResponse(q, tc.status, tc.last), nil
			})
			if tc.name == "budget" {
				rt.cfg.Retry.MaxAttempts = 1
			}
			w := httptest.NewRecorder()
			report, err := rt.Serve(t.Context(), zenFixtureRequest(w, tc.stream))
			if calls != tc.calls || tc.status != 0 && w.Code != tc.status || strings.Contains(w.Body.String(), `"name":"read"`) {
				t.Fatalf("calls=%d code=%d err=%v body=%s report=%+v", calls, w.Code, err, w.Body, report)
			}
			if calls == 2 && (!report.NoRouteReplay || report.InputTokens < 7 || report.OutputTokens < 4) {
				t.Fatal(report)
			}
			if strings.HasPrefix(tc.name, "again") {
				if report.Status != "ok" || report.InputTokens != 14 || report.OutputTokens != 8 || !strings.Contains(w.Body.String(), "doesn't have the tool read") || !strings.Contains(w.Body.String(), `"finish_reason":"stop"`) {
					t.Fatal(report, w.Body)
				}
				return
			}
			if tc.status == 200 {
				if err != nil || report.Status != "ok" || report.InputTokens != 19 || report.OutputTokens != 5 || !strings.Contains(w.Body.String(), `"prompt_tokens":19`) || !strings.Contains(w.Body.String(), `"completion_tokens":5`) || tc.stream && strings.Count(w.Body.String(), "[DONE]") != 1 {
					t.Fatal(w.Body, report, err)
				}
			}
		})
	}
}

func TestZenStubProbePreservesPrefix(t *testing.T) {
	for _, raw := range []string{okSSE, strings.Repeat(": heartbeat\n\n", 6000) + stubSSE, strings.Replace(stubSSE, `"re"`, `"mcp_real"`, 1)} {
		resp := zenResponse(nil, 200, raw)
		resp.Header.Set("Content-Type", "text/event-stream")
		extra := zenStubTurn(t.Context(), resp, Route{Protocol: protocol.Chat}, nil)
		all, err := io.ReadAll(resp.Body)
		if err != nil || extra != nil || !bytes.Equal(all, []byte(raw)) {
			t.Fatal("probe lost bytes", len(all), len(raw))
		}
	}
}

func TestZenStubNative(t *testing.T) {
	for _, tc := range []struct {
		proto protocol.Protocol
		raw   string
	}{
		{protocol.Anthropic, `{"stop_reason":"tool_use","content":[{"type":"tool_use","id":"a","name":"read","input":{}}]}`},
		{protocol.Responses, `{"status":"completed","output":[{"type":"function_call","call_id":"a","name":"read","arguments":"{}"}]}`},
	} {
		turn := zenStubTurn(context.Background(), zenResponse(nil, 200, tc.raw), Route{Protocol: tc.proto}, nil)
		if turn == nil {
			t.Fatal(tc.proto)
		}
		more := turn.history
		raw, _ := json.Marshal(more)
		if len(more) != 2 || !bytes.Contains(raw, []byte("read is unavailable")) {
			t.Fatal(string(raw))
		}
	}
}

func BenchmarkZenPlain(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprint(enabled), func(b *testing.B) {
			sends := 0
			rt := zenFixture(b, enabled, func(q *http.Request) (*http.Response, error) { sends++; return zenResponse(q, 200, okSSE), nil })
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				report, err := rt.Serve(b.Context(), zenFixtureRequest(w, true))
				if err != nil || report.Status != "ok" {
					b.Fatal(err)
				}
			}
			if sends != b.N {
				b.Fatal(sends)
			}
		})
	}
}

func TestZenCorrectionChecksDispatchAgain(t *testing.T) {
	sent := 0
	rt := zenFixture(t, true, func(q *http.Request) (*http.Response, error) {
		sent++
		return zenResponse(q, 200, stubSSE), nil
	})
	ctx := provider.WithInvocation(t.Context(), provider.Invocation{Check: func(_ context.Context, ref provider.AccountRef, _ string) error {
		if sent > 0 {
			return provider.NewAPIError(403, "revoked", "account_not_allowed")
		}
		return nil
	}})
	w := httptest.NewRecorder()
	report, _ := rt.Serve(ctx, zenFixtureRequest(w, true))
	if w.Code != 403 || sent != 1 || report.InputTokens != 7 || !report.NoRouteReplay {
		t.Fatal(w.Code, sent, report)
	}
}

func TestZenCorrectionNativeStreams(t *testing.T) {
	for _, tc := range []struct {
		proto  protocol.Protocol
		frames []string
	}{
		{protocol.Anthropic, []string{
			`{"type":"message_start","message":{"id":"msg_test","role":"assistant","usage":{"input_tokens":7}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"abc","name":"shell","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`,
			`{"type":"message_stop"}`,
		}},
		{protocol.Responses, []string{
			`{"type":"response.created","response":{"id":"resp_test"}}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"shell","call_id":"abc","id":"fc_test"}}`,
			`{"type":"response.completed","response":{"id":"resp_test","status":"completed","usage":{"input_tokens":7,"output_tokens":4},"output":[{"type":"function_call","name":"shell","call_id":"abc","id":"fc_test","arguments":"{}"}]}}`,
		}},
	} {
		resp := zenResponse(nil, 200, "data: "+strings.Join(tc.frames, "\n\ndata: ")+"\n\n")
		turn := zenStubTurn(t.Context(), resp, Route{Protocol: tc.proto}, nil)
		if turn == nil || turn.last != "shell" || turn.usage.Input != 7 || turn.usage.Output != 4 {
			t.Fatal(tc.proto, turn)
		}
	}
}

func TestZenCorrectionNoWaitForEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	go func() {
		io.WriteString(writer, "data: "+`{"choices":[{"delta":{"content":"tool results"}}]}`+"\n\n")
		<-ctx.Done()
		writer.Close()
	}()
	resp := &http.Response{Body: reader, Header: http.Header{"Content-Type": {"text/event-stream"}}}
	if zenStubTurn(ctx, resp, Route{Protocol: protocol.Chat}, nil) != nil || ctx.Err() != nil {
		t.Fatal("waited for stream end")
	}
}

func TestNativeZenToolIsNotAPlaceholder(t *testing.T) {
	for _, stream := range []bool{true, false} {
		calls := 0
		rt := zenFixture(t, true, func(q *http.Request) (*http.Response, error) {
			calls++
			var body map[string]any
			if json.NewDecoder(q.Body).Decode(&body) != nil {
				t.Fatal("request")
			}
			if tools := jsonutil.SliceAt(body, "tools"); len(tools) != 2 || anonymousToolName(protocol.Chat, tools[0]) != "read" {
				t.Fatal(tools)
			}
			wire := stubChat
			if stream {
				wire = stubSSE
			}
			return zenResponse(q, 200, strings.Replace(wire, `"arguments":"{}"`, `"arguments":"{\"path\":\"demo\"}"`, 1)), nil
		})
		rt.cfg.Upstream.Anonymous = zenInferenceBase
		w := httptest.NewRecorder()
		req := zenFixtureRequest(w, stream)
		req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "read", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}}
		report, err := rt.Serve(t.Context(), req)
		reply := w.Body.String()
		if stream {
			encoded, e := protocol.CollapseStream(w.Body, protocol.Chat, "fixture-free")
			if e != nil {
				t.Fatal(e)
			}
			reply = string(encoded)
		}
		if calls != 1 || err != nil || report.Status != "ok" || !strings.Contains(reply, `"name":"read"`) || !strings.Contains(reply, "demo") {
			t.Fatal(calls, err, report, w.Body.String())
		}
	}
}

func TestZenV2NativeSchemaMatching(t *testing.T) {
	for _, proto := range []protocol.Protocol{protocol.Chat, protocol.Responses, protocol.Anthropic} {
		for name, key := range map[string]string{"read": "path", "edit": "path", "glob": "pattern", "grep": "pattern", "shell": "command"} {
			for _, field := range []string{key, "file_path"} {
				schema := map[string]any{"properties": map[string]any{field: map[string]any{"type": "string"}}}
				fn := map[string]any{"name": name, "parameters": schema, "type": "function"}
				if proto == protocol.Chat {
					fn = map[string]any{"type": "function", "function": fn}
				}
				if proto == protocol.Anthropic {
					delete(fn, "type")
					delete(fn, "parameters")
					fn["input_schema"] = schema
				}
				input := map[string]any{"tools": []any{fn}}
				out, aliases := aliasClientTools(input, proto, true, true, nativeZenTools(input, proto))
				wireName := anonymousToolName(proto, jsonutil.SliceAt(out, "tools")[0])
				if field == key && wireName != name || field != key && aliases[wireName] != name {
					t.Fatal(proto, name, field, wireName)
				}
			}
		}
	}
}

func TestNativeZenToolStopsCorrectionProbeImmediately(t *testing.T) {
	guard := stubGuard{proto: protocol.Chat, native: map[string]bool{"read": true}}
	chunk := map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"function": map[string]any{"name": "re"}}}}}}}
	if guard.check(chunk) != errNotStub {
		t.Fatal("client tool was buffered for compatibility retry")
	}
}
