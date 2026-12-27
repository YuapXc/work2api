package trae

import (
	"context"
	"encoding/json"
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

func v5Fixture(t *testing.T, h http.HandlerFunc) (*Runtime, *accountState) {
	r := fixtureRuntime(t, h)
	a := &auth.Auth{UID: "test", Variant: "cn", AccessToken: "fixture"}
	account := taskAccount(a, "m")
	info := &account.Catalogs["cn"][0]
	info.ConfigName, info.Function, info.SoloAgent = "m", "chat_v3", true
	r.accounts[accountID(a.UID)] = account
	return r, account
}

func TestV5RoutesAndTerminal(t *testing.T) {
	for _, mode := range []string{"unsupported", "u002", "rate", "partial", "function", "native", "quota", "consumed", "prelude", "empty", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			r, a := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				n := calls.Add(1)
				if q.URL.Path == upstream.EpChat {
					if mode != "unsupported" || n != 2 {
						t.Errorf("unexpected fallback %d", n)
					}
					io.WriteString(w, "event: output\ndata: {\"response\":\"answer\"}\n\nevent: done\ndata: {}\n\n")
					return
				}
				if "https://"+q.Host+q.URL.Path != v5URL || q.Header.Get("X-Request-Pin") == "" {
					t.Error("request endpoint or headers")
				}
				switch mode {
				case "unsupported":
					w.WriteHeader(404)
					return
				case "u002":
					w.WriteHeader(403)
					io.WriteString(w, `{"code":4011,"message":"access_rejected [U002]"}`)
					return
				case "rate":
					io.WriteString(w, "event: error\ndata: {\"code\":4011}\n\n")
					return
				case "consumed":
					io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":11}\n\nevent: error\ndata: {\"code\":5900000}\n\n")
					return
				case "quota":
					io.WriteString(w, "event: error\ndata: {\"code\":4026}\n\n")
					return
				case "function":
					if n == 1 {
						w.WriteHeader(500)
						io.WriteString(w, `{"code":5900000}`)
						return
					}
				case "prelude":
					io.WriteString(w, "event: error\ndata: {\"code\":4011,\"message\":\"access_rejected [U002]\"}\n\n")
					return
				case "empty":
					io.WriteString(w, "event: request_completion\ndata: {}\n\n")
					return
				}
				io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"answer\"}\n\n")
				if mode != "partial" {
					io.WriteString(w, "event: request_completion\ndata: {\"status\":\"completed\"}\n\n")
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			req := taskInput("m", true)
			report, err := r.Serve(ctx, req)
			want := int32(1)
			switch mode {
			case "canceled":
				want = 0
			case "function", "unsupported":
				want = 2
			}
			if calls.Load() != want {
				t.Fatal("sends", calls.Load(), err)
			}
			ok := mode == "native" || mode == "function" || mode == "unsupported"
			if (err == nil) != ok {
				t.Fatal(err, report)
			}
			if ok {
				raw := req.Writer.(*httptest.ResponseRecorder).Body.String()
				if !strings.Contains(raw, "answer") || strings.Count(raw, "[DONE]") != 1 {
					t.Fatal(raw)
				}
				if (report.UpstreamRoute == "agent_v5") != (mode != "unsupported") {
					t.Fatal(report.UpstreamRoute)
				}
			}
			if mode == "u002" || mode == "prelude" {
				api, valid := err.(*provider.APIError)
				if !valid || asBillingMap(api.Body["error"])["type"] != "channel_rejected" || !a.Cooldown.IsZero() {
					t.Fatal(err, a.Cooldown)
				}
			}
			if mode == "rate" && a.Cooldown.IsZero() {
				t.Fatal("lost ordinary cooldown")
			}
		})
	}
}

func TestV5ToolDiscovery(t *testing.T) {
	for _, mode := range []string{"success", "revoked", "budget", "missing context", "broken arguments", "undeclared"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				n := calls.Add(1)
				if mode != "missing context" {
					io.WriteString(w, "event: context_config\ndata: {\"context_id\":\"ctx\"}\n\n")
				}
				if n == 1 || mode == "budget" {
					io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":11,\"completion_tokens\":2}\n\nevent: tool_call_delta\ndata: {\"tool_name\":\"ToolSearch\",\"tool_call_id\":\"t\",\"arguments_delta\":\"{}\"}\n\nevent: request_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n")
					return
				}
				for i, arg := range []string{`{"toolName":"lookup","params":{"query":"hel"}}`, `{"params":{"query":"lo","id":1234567890123456789}}`} {
					if mode == "broken arguments" {
						arg = "{"
					}
					if mode == "undeclared" {
						arg = strings.ReplaceAll(arg, "lookup", "look")
					}
					piece := map[string]any{"index": 0, "arguments_delta": arg}
					if i == 0 {
						piece["tool_call_id"], piece["tool_name"] = "a", "DeferExecuteTool"
					}
					raw, _ := json.Marshal(piece)
					fmt.Fprintf(w, "event: tool_call_delta\ndata: %s\n\n", raw)
				}
				io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":15,\"completion_tokens\":5,\"cache_read_input_tokens\":3}\n\nevent: request_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n")
			})
			ctx := t.Context()
			if mode == "revoked" {
				ctx = provider.WithInvocation(ctx, provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error {
					if calls.Load() > 0 {
						return provider.ErrMaintenancePaused
					}
					return nil
				}})
			}
			req := taskInput("m", false)
			req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}
			report, err := r.Serve(ctx, req)
			if (err == nil) != (mode == "success") {
				t.Fatal(mode, err)
			}
			if want := map[string]int32{"success": 2, "budget": 3, "revoked": 1, "missing context": 1, "broken arguments": 2, "undeclared": 2}[mode]; calls.Load() != want {
				t.Fatal(mode, calls.Load())
			}
			if err == nil {
				out := req.Writer.(*httptest.ResponseRecorder).Body.String()
				if !strings.Contains(out, "hello") || !strings.Contains(out, "1234567890123456789") || strings.Contains(out, "ToolSearch") || report.InputTokens != 11 || report.OutputTokens != 7 || report.CachedTokens == nil || *report.CachedTokens != 3 {
					t.Fatal(out, report)
				}
			}
		})
	}
}

func TestV5IndependentRequests(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			model := fmt.Sprintf("model-%d", i)
			req := taskInput(model, false)
			req.Payload["messages"] = []any{map[string]any{"role": "user", "content": model}}
			if i%2 == 0 {
				req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}
			}
			p, _, err := v5Body(&auth.Auth{UID: "test"}, upstream.ModelInfo{ConfigName: model, UseMaxMode: i%2 == 0}, req.Payload, nil)
			if err != nil {
				t.Error(err)
				return
			}
			run := asBillingMap(p["run_context"])
			agent := asBillingMap(run["agent"])
			hasTools := len(taskList(asBillingMap(run["capabilities"])["mcp_tools"])) > 0
			content := taskList(asBillingMap(asBillingMap(p["input"])["user_message"])["messages"])[0].(map[string]string)["text_content"]
			if agent["config_name"] != model || (agent["mode_type"] == 2) != (i%2 == 0) || hasTools != (i%2 == 0) || content != "User: "+model {
				t.Error("request state leaked", i)
			}
		})
	}
	wg.Wait()
}

func TestV5RequestAndImages(t *testing.T) {
	var sent atomic.Int32
	r, a := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
		sent.Add(1)
		switch q.URL.Path {
		case "/api/ide/v1/get_resource_upload_url":
			io.WriteString(w, `{"store_infos":[{"store_uri":"abc","auth":"store-auth"}],"upload_hosts":["img.bytedancevod.com"]}`)
		case "/abc":
			if q.Host != "img.bytedancevod.com" || q.Header.Get("Authorization") != "store-auth" || q.Header.Get("X-Ide-Token") != "" {
				t.Error("upload credentials")
			}
		case "/api/ide/v1/commit_resource_upload_result":
			io.WriteString(w, `{"data":{"override_resource_id":"final"}}`)
		default:
			t.Error(q.URL.Path)
		}
	})
	body := taskInput("m", false).Payload
	img := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,ZmFrZQ=="}}
	system := strings.Repeat("rule<>", 16000)
	body["messages"] = []any{map[string]any{"role": "system", "content": system}, map[string]any{"role": "user", "content": []any{img, img}}, map[string]any{"role": "assistant", "content": "next"}, map[string]any{"role": "tool", "content": "ok"}}
	info := a.Catalogs["cn"][0]
	info.UseMaxMode = true
	p, _, err := r.prepareV5(t.Context(), a.Auth, info, body)
	if err != nil {
		t.Fatal(err)
	}
	messages := taskList(asBillingMap(asBillingMap(p["input"])["user_message"])["messages"])
	if len(messages) != 3 || !strings.HasPrefix(messages[0].(map[string]string)["text_content"], system) || messages[1].(map[string]string)["image_id"] != "final" || sent.Load() != 3 {
		t.Fatal("image or prompt lost", sent.Load())
	}
	if asBillingMap(asBillingMap(p["run_context"])["agent"])["mode_type"] != 2 {
		t.Fatal("missing Max mode")
	}
}

func TestV5RecheckAfterUpload(t *testing.T) {
	var uploaded, dispatched atomic.Bool
	r, a := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
		switch q.URL.Path {
		case "/api/ide/v1/get_resource_upload_url":
			io.WriteString(w, `{"store_infos":[{"store_uri":"abc","auth":"store-auth"}],"upload_hosts":["img.bytedancevod.com"]}`)
		case "/abc":
			uploaded.Store(true)
		case "/api/ide/v1/commit_resource_upload_result":
			io.WriteString(w, `{"data":{"override_resource_id":"final"}}`)
		default:
			t.Error("unexpected inference", q.URL.Path)
		}
	})
	a.Catalogs["cn"][0].Multimodal = new(true)
	ctx := provider.WithInvocation(t.Context(), provider.Invocation{
		Check: func(context.Context, provider.AccountRef, string) error {
			if uploaded.Load() {
				return provider.ErrMaintenancePaused
			}
			return nil
		},
		Dispatched: func(provider.AccountRef, string) { dispatched.Store(true) },
	})
	req := taskInput("m", false)
	req.Payload["messages"] = []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,ZmFrZQ=="}}}}}
	if _, err := r.Serve(ctx, req); err != provider.ErrMaintenancePaused || !uploaded.Load() || dispatched.Load() {
		t.Fatal(err, uploaded.Load(), dispatched.Load())
	}
}

func TestV3TaskInternalSteps(t *testing.T) {
	stream := `event: history
data: {"history_data":{"messages":{"raw_messages":[{"role":"user"}]}}}

event: thought
data: {"thought":"private","reasoning_content":"private"}

event: history
data: {"history_data":{"messages":{"raw_messages":[{"role":"assistant","tool_calls":[{"function_call":{"name":"ToolSearch"}}]}]}}}

event: thought
data: {"parent_agent_run_id":"child","thought":"private"}

event: tool_call
data: {"name":"lookup","require_local_execution":false}

event: tool_call
data: {"name":"ToolSearch"}

event: output
data: {"response":"answer"}

event: turn_completion
data: {}

`
	reader := newEvents(strings.NewReader(stream))
	reader.task = &taskStream{tools: taskTools{{"name": "lookup"}}}
	first, err := reader.next()
	if err != nil || first.Response != "answer" {
		t.Fatal(first, err)
	}
	end, err := reader.next()
	if err != nil || end.Event != "done" || end.FinishReason != "stop" {
		t.Fatal(end, err)
	}
	tools := taskTools{{"name": "Agent"}, {"name": "client_Agent"}}
	if name, _ := tools.resolve("client_client_Agent", nil); name != "Agent" {
		t.Fatal(name)
	}
}

func BenchmarkTraeV5Request(b *testing.B) {
	for _, n := range []int{1, 6000} {
		body := taskInput("m", true).Payload
		msgs := make([]any, n)
		for i := range msgs {
			msgs[i] = map[string]any{"role": "user", "content": "测试 <a> && b"}
		}
		body["messages"] = msgs
		a := &auth.Auth{UID: "test", AccessToken: "test"}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				p, _, err := v5Body(a, upstream.ModelInfo{ConfigName: "m"}, body, nil)
				if err != nil {
					b.Fatal(err)
				}
				if _, err = agentRequest(a, v5URL, p, time.Now()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
