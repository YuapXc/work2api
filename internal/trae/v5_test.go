package trae

import (
	"context"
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
					io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":11,\"completion_tokens\":2,\"cache_read_input_tokens\":1}\n\nevent: tool_call_delta\ndata: {\"tool_name\":\"ToolSearch\",\"tool_call_id\":\"t\",\"arguments_delta\":\"{}\"}\n\nevent: request_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n")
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
				if !strings.Contains(out, "hello") || !strings.Contains(out, "1234567890123456789") || strings.Contains(out, "ToolSearch") || report.InputTokens != 11 || report.OutputTokens != 7 || report.CachedTokens == nil || *report.CachedTokens != 1 {
					t.Fatal(out, report)
				}
			}
		})
	}
}

func TestV5RecoveryBoundaries(t *testing.T) {
	const ctxEvent = "event: context_config\ndata: {\"context_id\":\"ctx\"}\n\nevent: history\ndata: {\"history\":{\"history_id\":\"h\"}}\n\n"
	const reason = "event: reasoning_delta\ndata: {\"delta\":\"thought\"}\n\n"
	const answer = "event: output_text_delta\ndata: {\"delta\":\"answer\"}\n\n"
	const refused = "event: history\ndata: " + `{"history":{"history_id":"h2","source":"lookup","messages":[{"content":"Tool's name lookup is not available in given tool list"}]}}` + "\n\n"
	const usage = "event: token_usage\ndata: {\"prompt_tokens\":100,\"completion_tokens\":2}\n\n"
	const done = "event: request_completion\ndata: {\"status\":\"completed\"}\n\n"
	const missing = "event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"tool_calls\"}\n\n"
	for _, tc := range []struct {
		name, initial string
		tools         bool
		sends         int32
		success       bool
	}{
		{"thought", ctxEvent + reason + usage + done, false, 2, true},
		{"tool-refused", ctxEvent + refused + usage + done, true, 2, true},
		{"tool-missing", ctxEvent + usage + missing, true, 2, true},
		{"answered", ctxEvent + refused + answer + usage + done, true, 1, true},
		{"refused-after-preface", ctxEvent + refused + "event: output_text_delta\ndata: {\"delta\":\"checking\"}\n\n" + usage + missing, true, 2, true},
		{"empty", ctxEvent + done, false, 1, false},
		{"no-context", reason + done, false, 1, false},
		{"no-tools", ctxEvent + refused + missing, false, 1, false},
		{"budget", ctxEvent + reason + done, false, 3, false},
		{"revoked", ctxEvent + reason + done, false, 1, false},
		{"aborted", ctxEvent + "event: request_completion\ndata: {\"status\":\"aborted\"}\n\n", false, 1, false},
		{"consumed", ctxEvent + usage + "event: error\ndata: {\"code\":4026}\n\n", false, 1, false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, stream), func(t *testing.T) {
				var calls atomic.Int32
				r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
					if calls.Add(1) == 1 || tc.name == "budget" {
						io.WriteString(w, tc.initial)
						return
					}
					io.WriteString(w, answer+usage+done)
				})
				ctx := t.Context()
				if tc.name == "revoked" {
					ctx = provider.WithInvocation(ctx, provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error {
						if calls.Load() > 0 {
							return provider.ErrMaintenancePaused
						}
						return nil
					}})
				}
				req := taskInput("m", stream)
				if tc.tools {
					req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}
				}
				report, err := r.Serve(ctx, req)
				if calls.Load() != tc.sends || (err == nil) != tc.success {
					t.Fatal(calls.Load(), err)
				}
				if tc.name == "consumed" && (!report.NoRouteReplay || report.InputTokens != 100 || report.OutputTokens != 2) {
					t.Fatal("usage lost before refusal")
				}
				if tc.name == "refused-after-preface" && strings.Count(req.Writer.(*httptest.ResponseRecorder).Body.String(), "checking") != 1 {
					t.Fatal("preface dropped or replayed")
				}
				if tc.name == "aborted" {
					var api *provider.APIError
					if !errors.As(err, &api) || asBillingMap(api.Body["error"])["code"] != "V5_ABORTED" {
						t.Fatal(err)
					}
				}
				if tc.success && (strings.Count(req.Writer.(*httptest.ResponseRecorder).Body.String(), "answer") != 1 || report.InputTokens != 100 || report.OutputTokens != int(tc.sends)*2) {
					t.Fatal(report, req.Writer)
				}
			})
		}
	}
}

func TestV5FreshSettlement(t *testing.T) {
	for _, mode := range []string{"stream", "body", "off", "diagnostic", "denied"} {
		t.Run(mode, func(t *testing.T) {
			var polls atomic.Int32
			var session atomic.Value
			r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				if q.URL.Path == v5Path {
					io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"OK\"}\n\nevent: token_usage\ndata: {\"prompt_tokens\":100,\"completion_tokens\":10,\"cache_read_input_tokens\":0}\n\nevent: request_completion\ndata: {\"status\":\"completed\"}\n\n")
					return
				}
				if q.URL.Path != "/api/v1/commercial/get_session_usage" {
					t.Error(q.URL.Path)
				}
				var body map[string]string
				if json.NewDecoder(q.Body).Decode(&body) != nil || len(body["session_id"]) != 24 || session.Load() != nil && session.Load() != body["session_id"] {
					t.Error("wrong billing session")
				}
				session.Store(body["session_id"])
				n := polls.Add(1)
				if mode == "denied" {
					w.WriteHeader(403)
				} else if n == 1 {
					io.WriteString(w, `{"extra_info":{"input_token":220}}`)
				} else {
					io.WriteString(w, `{"credits_float":0.125,"extra_info":{"input_token":220,"output_token":10,"cache_read_token":132}}`)
				}
			})
			if mode != "off" {
				if err := r.db.SaveSettings(map[string]string{"trae_settled_usage": "1"}); err != nil {
					t.Fatal(err)
				}
			}
			ctx := provider.WithInvocation(t.Context(), provider.Invocation{Diagnostic: mode == "diagnostic"})
			req := taskInput("m", mode == "stream")
			report, err := r.Serve(ctx, req)
			reply := req.Writer.(*httptest.ResponseRecorder).Body.String()
			if err != nil || !strings.Contains(reply, "OK") || len(r.settlements) != 0 || len(r.settlementFlights) != 0 {
				t.Fatal(err, reply)
			}
			if mode == "body" || mode == "stream" {
				if polls.Load() != 2 || report.Credits == nil || *report.Credits != .125 || report.CachedTokens == nil || *report.CachedTokens != 60 || !strings.Contains(reply, `"cached_tokens":60`) {
					t.Fatal(polls.Load(), report, reply)
				}
			} else if report.Credits != nil || polls.Load() != map[string]int32{"denied": 1}[mode] {
				t.Fatal("unexpected settlement", polls.Load(), report.Credits)
			}
		})
	}
}

func TestV5EnterpriseConsole(t *testing.T) {
	for _, mode := range []string{"native", "direct-rejected", "v5-absent", "4245", "late-4245"} {
		t.Run(mode, func(t *testing.T) {
			var sends, direct atomic.Int32
			r, state := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				switch q.URL.Path {
				case "/v1/chat/completions":
					if q.Host != "direct.example" || q.Header.Get("Authorization") != "Bearer direct-secret" || q.Header.Get("X-Ide-Token") != "" {
						t.Error("direct credential scope")
					}
					direct.Add(1)
					w.WriteHeader(403)
				case v5Path:
					n := sends.Add(1)
					if q.Host != "console.enterprise.trae.cn" || q.Header.Get("X-Ide-Token") != "fixture" {
						t.Error("wrong console host or credential")
					}
					switch mode {
					case "4245", "late-4245":
						if mode == "late-4245" {
							io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"partial\"}\n\n")
						}
						io.WriteString(w, "event: error\ndata: {\"code\":4245}\n\n")
					case "v5-absent":
						w.WriteHeader(404)
					default:
						if n == 1 {
							io.WriteString(w, "event: context_config\ndata: {\"context_id\":\"ctx\"}\n\nevent: reasoning_delta\ndata: {\"delta\":\"thought\"}\n\n")
						} else {
							io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"OK\"}\n\n")
						}
						io.WriteString(w, "event: request_completion\ndata: {\"status\":\"completed\"}\n\n")
					}
				case upstream.EpChat:
					if mode != "v5-absent" || q.Host != "console.enterprise.trae.cn" {
						t.Error("enterprise model was replayed")
					}
					io.WriteString(w, "event: output\ndata: {\"response\":\"OK\"}\n\nevent: done\ndata: {}\n\n")
				case "/api/v1/commercial/get_session_usage":
					t.Error("personal billing requested")
				default:
					if mode != "4245" {
						t.Error(q.URL.Path)
					}
					io.WriteString(w, `{"config_info_list":[{"config_name":"m","display_config":{"display_name":"M"}}]}`)
				}
			})
			if err := r.db.SaveSettings(map[string]string{"trae_settled_usage": "1"}); err != nil {
				t.Fatal(err)
			}
			state.Auth.EnterpriseConsole = true
			state.Auth.EnterpriseID = "tenant"
			info := &state.Catalogs["cn"][0]
			info.ConfigName, info.ConsoleRoute = "Doubao_1_6", true
			info.Enterprise = &upstream.EnterpriseModel{Provider: "tenant-provider", ModelName: "physical"}
			if mode == "direct-rejected" {
				info.Enterprise.Direct = &upstream.DirectConfig{URL: "https://direct.example/v1/chat/completions", Key: "direct-secret"}
			}
			req := taskInput("m", true)
			payload, _, err := v5Body(state.Auth, *info, req.Payload, nil)
			if err != nil {
				t.Fatal(err)
			}
			agent := asBillingMap(asBillingMap(payload["run_context"])["agent"])
			if agent["config_name"] != "Doubao_1_6" || agent["model_name"] != "Doubao_1_6" || agent["config_source"] != 2 || agent["provider"] != "tenant-provider" || agent["is_custom_model"] != true {
				t.Fatal(agent)
			}
			report, err := r.Serve(t.Context(), req)
			if strings.HasSuffix(mode, "4245") {
				if err == nil || state.Auth.UsesEnterpriseConsole() != (mode == "late-4245") || sends.Load() != 1 {
					t.Fatal(err, sends.Load())
				}
				return
			}
			want := int32(2)
			if mode == "v5-absent" {
				want = 1
			}
			if err != nil || sends.Load() != want || (direct.Load() == 1) != (mode == "direct-rejected") || report.UpstreamRoute != "enterprise" || !strings.Contains(req.Writer.(*httptest.ResponseRecorder).Body.String(), "OK") {
				t.Fatal(err, sends.Load(), direct.Load(), report)
			}
		})
	}
}

func TestV5SeatRefusal(t *testing.T) {
	for _, mode := range []string{"recovered", "signed-in", "expired", "consumed", "revoked", "sse", "invalidated", "solo"} {
		t.Run(mode, func(t *testing.T) {
			var five, three, probe atomic.Int32
			r, a := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				if q.Host != "console.enterprise.trae.cn" || q.Header.Get("X-Ide-Token") != "fixture" {
					t.Error("unexpected seat or host")
				}
				switch q.URL.Path {
				case v5Path:
					five.Add(1)
					if mode == "consumed" {
						io.WriteString(w, "event: token_usage\ndata: {\"prompt_tokens\":4}\n\nevent: error\ndata: {\"code\":401}\n\n")
						return
					}
					if mode == "sse" {
						io.WriteString(w, "event: error\ndata: {\"code\":1001}\n\n")
						return
					}
				case upstream.EpChat:
					three.Add(1)
					if mode == "recovered" || mode == "invalidated" && three.Load() != 2 {
						io.WriteString(w, "event: output\ndata: {\"response\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
						return
					}
					if mode == "sse" {
						io.WriteString(w, "event: error\ndata: {\"code\":401}\n\n")
						return
					}
				case "/trae/gtm/tob/api/v1/config/get_personal_quota":
					probe.Add(1)
					if mode != "expired" {
						io.WriteString(w, `{"code":0,"data":{"quota":42}}`)
						return
					}
				default:
					t.Error(q.URL.Path)
				}
				w.WriteHeader(401)
				io.WriteString(w, `{"code":1001}`)
			})
			a.Auth.EnterpriseConsole = true
			a.Auth.EnterpriseID = "tenant"
			if mode == "solo" {
				a.Auth.Variant = "solo"
				a.Identities = map[string]*auth.Auth{"solo": a.Auth}
				a.Catalogs = map[string][]upstream.ModelInfo{"solo": a.Catalogs["cn"]}
			}
			m := &a.Catalogs[a.Auth.Variant][0]
			m.ConsoleRoute = true
			m.Enterprise = &upstream.EnterpriseModel{Provider: "tenant", ModelName: "physical"}
			ctx := t.Context()
			if mode == "revoked" {
				ctx = provider.WithInvocation(ctx, provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error {
					if five.Load() > 0 {
						return provider.ErrMaintenancePaused
					}
					return nil
				}})
			}
			rep, err := r.Serve(ctx, taskInput("m", false))
			if five.Load() != 1 {
				t.Fatal(five.Load())
			}
			switch mode {
			case "consumed", "revoked":
				if err == nil || three.Load() != 0 || probe.Load() != 0 || mode == "consumed" && !rep.NoRouteReplay {
					t.Fatal(rep, err, three.Load(), probe.Load())
				}
			case "invalidated":
				if err != nil || len(a.consoleV3) != 1 {
					t.Fatal(err)
				}
				if _, err = r.Serve(ctx, taskInput("m", false)); err == nil || len(a.consoleV3) != 0 || five.Load() != 1 {
					t.Fatal(err, five.Load())
				}
				if _, err = r.Serve(ctx, taskInput("m", false)); err != nil || five.Load() != 2 {
					t.Fatal(err, five.Load())
				}
			case "recovered":
				if err != nil || rep.Status != "ok" {
					t.Fatal(rep, err)
				}
				if _, err = r.Serve(ctx, taskInput("m", true)); err != nil || five.Load() != 1 || three.Load() != 2 || probe.Load() != 0 {
					t.Fatal(err, five.Load(), three.Load(), probe.Load())
				}
				for k, entry := range a.consoleV3 {
					entry.until = time.Now().Add(-time.Minute)
					a.consoleV3[k] = entry
				}
				if _, err = r.Serve(ctx, taskInput("m", false)); err != nil || five.Load() != 2 || three.Load() != 3 {
					t.Fatal(err, five.Load(), three.Load())
				}
			default:
				var api *provider.APIError
				if !errors.As(err, &api) || three.Load() != 1 || probe.Load() != 1 {
					t.Fatal(err, three.Load(), probe.Load())
				}
				if mode == "expired" {
					if api.Status != 503 {
						t.Fatal(api.Status)
					}
				} else if api.Status != 403 || !a.Cooldown.IsZero() {
					t.Fatal(api.Status, a.Cooldown)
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
			slots, _ := asBillingMap(run["capabilities"])["available_tool_list"].([]string)
			if len(slots) != 16 || slots[0] != "ToolSearch" || slots[1] != "DeferExecuteTool" || slots[15] != "__trae_client_tool_slot_13" {
				t.Error("unexpected discovery tools", slots)
			}
			content := taskList(asBillingMap(asBillingMap(p["input"])["user_message"])["messages"])[0].(map[string]string)["text_content"]
			if agent["config_name"] != model || (agent["mode_type"] == 2) != (i%2 == 0) || (p["after_compaction"] == true) != (i%2 == 0) || hasTools != (i%2 == 0) ||
				!strings.HasPrefix(content, "User: "+model) || strings.Contains(content, "ToolSearch") != hasTools || strings.Contains(content, "DeferExecuteTool") != hasTools {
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

func TestV5SparseArguments(t *testing.T) {
	for _, tc := range []struct {
		pieces []string
		want   string
	}{
		{[]string{`{"tool_names":["read"]}`, `{"tool_names":["","edit"]}`, `{"tool_names":["","","write"]}`, `{"tool_names":["","","","bash"]}`}, `{"tool_names":["read","edit","write","bash"]}`},
		{[]string{`{"params":{"rows":[["na"]],"sizes":[1],"on":true}}`, `{"params":{"rows":[["me","a"]],"sizes":[null,2]}}`, `{"params":{"rows":[[],["b"]]}}`, `{"params":{"rows":[[],["",{"deep":["c"]}]],"on":null}}`, `{"params":{"rows":[{},["",{"deep":["","d"]}]]},"toolName":"plot"}`}, `{"params":{"on":true,"rows":[["name","a"],["b",{"deep":["c","d"]}]],"sizes":[1,2]},"toolName":"plot"}`},
		{[]string{`{"params":{"questions":[{"header":"A","label":"5到"},{"key":9007199254740993}]}}`, `{"params":{"questions":[{"label":"10"},{"x":"b"}]}}`, `{"params":{"questions":[{"label":"5到10小时"},{}]}}`}, `{"params":{"questions":[{"header":"A","label":"5到10小时"},{"key":9007199254740993,"x":"b"}]}}`},
	} {
		got, err := (&v5Call{pieces: tc.pieces}).arguments()
		if err != nil || taskJSON(got) != tc.want {
			t.Fatal(taskJSON(got), err)
		}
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

func TestV5CacheUnknownAcrossRounds(t *testing.T) {
	var v v5Turn
	v.addUsage(map[string]any{"prompt_tokens": 100.0, "completion_tokens": 5.0})
	v.addUsage(map[string]any{"prompt_tokens": 200.0, "completion_tokens": 9.0, "cache_read_input_tokens": 180.0})
	zero, asked, credits := 0.0, 100.0, 0.25
	if applySettlement(settledRecord{cache: &zero, credits: &credits}, &asked, v.usage) == nil || v.usage["cache_read_input_tokens"] != nil || v.usage["prompt_tokens_details"] != nil || number(v.usage["total_tokens"]) != 114 {
		t.Fatal(v.usage)
	}
}

func TestV5EnterpriseImageDestination(t *testing.T) {
	for _, enterprise := range []bool{false, true} {
		r, a := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
			expected := "api5-normal.mchost.guru"
			if enterprise {
				expected = "console.enterprise.trae.cn"
			}
			if q.Method == "PUT" {
				if q.Host != "img.bytedancevod.com" || q.Header.Get("Authorization") != "store-only" || q.Header.Get("X-Ide-Token") != "" {
					t.Error("image storage received account auth")
				}
				return
			}
			if q.Host != expected || q.Header.Get("Authorization") == "" {
				t.Error("unexpected upload identity", q.Host)
			}
			switch q.URL.Path {
			case "/api/ide/v1/get_resource_upload_url":
				io.WriteString(w, `{"store_infos":[{"store_uri":"abc","auth":"store-only"}],"upload_hosts":["img.bytedancevod.com"]}`)
			case "/api/ide/v1/commit_resource_upload_result":
				io.WriteString(w, `{"override_resource_id":"ready"}`)
			default:
				t.Error("unexpected image API")
			}
		})
		a.Auth.EnterpriseConsole = enterprise
		id, err := r.uploadAgentImage(t.Context(), a.Auth, "data:image/png;base64,ZmFrZQ==")
		if err != nil || id != "ready" {
			t.Fatal(id, err)
		}
	}
}
