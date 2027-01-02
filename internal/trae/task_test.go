package trae

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

func taskAccount(a *auth.Auth, model string) *accountState {
	return &accountState{Auth: a, Enabled: true, Identities: map[string]*auth.Auth{a.Variant: a}, Catalogs: map[string][]upstream.ModelInfo{a.Variant: {{ID: model, Name: model}}}}
}
func taskInput(model string, stream bool) provider.ServeRequest {
	return provider.ServeRequest{Writer: httptest.NewRecorder(), Protocol: provider.ProtocolChat, Payload: map[string]any{"model": "trae/" + model, "stream": stream, "messages": []any{map[string]any{"role": "user", "content": "Reply with only OK."}}}}
}
func TestTaskFallbackAndExpiry(t *testing.T) {
	var count atomic.Int32
	r := fixtureRuntime(t, func(w http.ResponseWriter, req *http.Request) {
		n := count.Add(1)
		if n == 1 || n == 4 {
			if req.URL.Path != upstream.EpChat {
				t.Error(n, req.URL.Path)
			}
			if n == 1 {
				w.WriteHeader(429)
				io.WriteString(w, `{"code":4011}`)
				return
			}
			io.WriteString(w, "event: output\ndata: {\"response\":\"OK\"}\n\nevent: done\ndata: {}\n\n")
			return
		}
		if "https://"+req.Host+req.URL.Path != taskURL || len(req.Header.Get("X-Request-Pin")) != 16 || req.Header.Get("Authorization") != "Cloud-IDE-JWT fixture" {
			t.Error("wrong task headers or destination")
		}
		io.WriteString(w, `event: task_created
data: {}

event: thought
data: {"reasoning_content":"thinking","thought":"OK"}

event: token_usage
data: {"prompt_tokens":120,"completion_tokens":1}

event: token_usage
data: {"prompt_tokens":120,"completion_tokens":3,"cached_tokens":30}

event: token_usage
data: {"usage":{"input_tokens":123,"output_tokens":5,"reasoning_tokens":2,"cached_tokens":80}}

event: turn_completion
data: {"finish_reason":"end_turn"}

`)
	})
	id := accountID("one")
	a := taskAccount(&auth.Auth{UID: "one", Variant: "cn", AccessToken: "fixture"}, "qwen4-max")
	r.accounts[id] = a
	for i, stream := range []bool{true, false, false} {
		if i == 2 {
			a.task.until = time.Now().Add(-time.Second)
		}
		req := taskInput("qwen4-max", stream)
		report, err := r.Serve(t.Context(), req)
		if err != nil || !strings.Contains(req.Writer.(*httptest.ResponseRecorder).Body.String(), "OK") {
			t.Fatal(i, err)
		}
		if i != 2 && (report.UpstreamRoute != "agent_task" || report.InputTokens != 120 || report.OutputTokens != 8 || report.CachedTokens == nil || *report.CachedTokens != 30 || report.ReasoningTokens == nil || *report.ReasoningTokens != 2 || time.Until(a.task.until) < 59*time.Minute) {
			t.Fatal(i, report)
		}
	}
	if count.Load() != 4 {
		t.Fatal(count.Load())
	}
}
func TestTaskRefusalAndBudget(t *testing.T) {
	for _, mode := range []string{"refused", "preferred", "budget", "enterprise", "revoked", "partial", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			var n atomic.Int32
			r := fixtureRuntime(t, func(w http.ResponseWriter, req *http.Request) {
				i := n.Add(1)
				if req.URL.Path == upstream.EpChat {
					if mode == "budget" && i == 1 {
						w.WriteHeader(503)
						return
					}
					io.WriteString(w, "event: error\ndata: {\"code\":4011}\n\n")
					return
				}
				if mode == "partial" {
					io.WriteString(w, "event: message\ndata: {\"content\":\"partial\"}\n\n")
					return
				}
				if mode == "budget" {
					w.WriteHeader(500)
					return
				}
				w.WriteHeader(400)
				io.WriteString(w, `{"code":4001,"message":"private"}`)
			})
			id := accountID("one")
			identity := &auth.Auth{UID: "one", Variant: "solo", AccessToken: "fixture", EnterpriseConsole: mode == "enterprise"}
			a := taskAccount(identity, "m")
			r.accounts[id] = a
			if mode == "preferred" {
				a.task = taskRoute{identity, time.Now().Add(time.Minute)}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			if mode == "revoked" {
				ctx = provider.WithInvocation(ctx, provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error {
					if n.Load() > 0 {
						return provider.NewAPIError(403, "revoked", "model_not_allowed")
					}
					return nil
				}})
			}
			req := taskInput("m", true)
			report, err := r.Serve(ctx, req)
			var api *provider.APIError
			if err == nil {
				t.Fatal("expected failure")
			}
			switch mode {
			case "canceled":
				if n.Load() != 0 || !errors.Is(err, context.Canceled) {
					t.Fatal(err, n.Load())
				}
			case "partial":
				if report.Status != "incomplete" || n.Load() != 2 || a.task.identity != nil {
					t.Fatal(report, err, n.Load())
				}
			case "enterprise", "revoked":
				if n.Load() != 1 {
					t.Fatal(n.Load(), err)
				}
			case "budget":
				if n.Load() != 3 || !errors.As(err, &api) || api.Status != 429 {
					t.Fatal(n.Load(), err)
				}
			default:
				if n.Load() != 2 || !errors.As(err, &api) || api.Status != 400 || !a.Cooldown.IsZero() || strings.Contains(fmt.Sprint(api.Body), "private") {
					t.Fatal(n.Load(), err)
				}
			}
		})
	}
}
func TestTaskHTTPRefusal(t *testing.T) {
	for _, tc := range []struct {
		status  int
		raw     string
		refused bool
	}{
		{400, `{"error":{"code":"4001"}}`, true},
		{413, "Request Entity Too Large", true},
		{200, `{"ResponseMetadata":{"Error":{"Code":4026}}}`, true},
		{429, `{"ResponseMetadata":{"Error":{"Code":"4026"}}}`, true},
		{429, `{"error":{"code":"4011","message":"access_rejected [U002]"}}`, true},
		{429, `{"error":{"code":"4011","message":"access_rejected [U001]"}}`, false},
		{429, `{"message":"context window rate limit"}`, false},
		{401, `{"message":"maximum context token invalid"}`, false},
		{400, `{"error":"prompt is too long"}`, true},
		{403, `{"code":4001,"message":"insufficient credits"}`, false},
		{429, `{"code":4001}`, false},
		{400, `{"code":"4011"}`, false},
	} {
		var attempt taskAttempt
		attempt.rejectHTTP(tc.status, []byte(tc.raw))
		if (attempt.refusal != nil) != tc.refused {
			t.Fatal(tc)
		}
	}
}
func TestTaskInputLimit(t *testing.T) {
	a := &auth.Auth{UID: "one", Variant: "cn", AccessToken: "fixture"}
	for _, tc := range []struct {
		prompt string
		over   bool
	}{
		{strings.Repeat("x", (taskInputLimit-140)/2), false},
		{strings.Repeat("x", (taskInputLimit-140)/2+1), true},
		{strings.Repeat("\"", 45000), true},
		{strings.Repeat("中", 40000), false},
	} {
		raw, query, input, err := taskInputFields(tc.prompt)
		if err != nil {
			t.Fatal(err)
		}
		want := tc.prompt
		if tc.over {
			want = strings.Repeat(tc.prompt[:1], 1000)
		}
		wire, err := json.Marshal(input)
		if err != nil || len(wire) > taskInputLimit || raw != want {
			t.Fatal(len(wire), len(raw), err)
		}
		var doc struct {
			Query    string
			Messages []struct {
				Text string `json:"text_content"`
			}
		}
		var q []struct{ Data struct{ Content string } }
		if json.Unmarshal(wire, &doc) != nil || doc.Query != query || len(doc.Messages) != 1 || doc.Messages[0].Text != want || json.Unmarshal([]byte(query), &q) != nil || len(q) != 1 || q[0].Data.Content != want {
			t.Fatal("inconsistent task preview")
		}
	}
	tail := strings.Repeat("中", 999)
	prompt := "HEAD" + strings.Repeat("a", 150000) + "😀" + tail
	raw, _, _, err := taskInputFields(prompt)
	if err != nil || raw != tail {
		t.Fatal("split surrogate pair")
	}
	variables, err := taskVariables("123", "m", prompt, raw, "", time.Now())
	if err != nil || taskObject(variables)["input"] != prompt || taskObject(variables)["raw_input"] != tail {
		t.Fatal("lost full prompt")
	}
	for _, mode := range []string{"preferred", "fallback", "sse", "success", "short", "channel", "chat-ok", "u001", "context", "context-http", "context-words"} {
		t.Run(mode, func(t *testing.T) {
			var n atomic.Int32
			r := fixtureRuntime(t, func(w http.ResponseWriter, req *http.Request) {
				n.Add(1)
				chat := req.URL.Path == upstream.EpChat
				if !chat && mode == "success" {
					io.WriteString(w, "event: output\ndata: {\"response\":\"OK\"}\n\nevent: turn_completion\ndata: {}\n\n")
					return
				}
				if chat && mode == "chat-ok" {
					io.WriteString(w, "event: output\ndata: {\"response\":\"OK\"}\n\nevent: done\ndata: {}\n\n")
					return
				}
				if mode == "sse" {
					io.WriteString(w, "event: error\ndata: {\"code\":4011}\n\n")
					return
				}
				if !chat {
					switch mode {
					case "context":
						io.WriteString(w, "event: error\ndata: {\"code\":4026,\"message\":\"your context length has exceeded the maximum limit\"}\n\n")
						return
					case "context-http":
						w.WriteHeader(403)
						io.WriteString(w, `{"code":4026,"message":"your context length has exceeded the maximum limit"}`)
						return
					case "context-words":
						io.WriteString(w, "event: error\ndata: {\"message\":\"prompt is too long\"}\n\n")
						return
					case "u001":
						w.WriteHeader(403)
						io.WriteString(w, `{"code":4011,"message":"access_rejected [U001]"}`)
						return
					}
				}
				if mode == "channel" && !chat {
					w.WriteHeader(403)
					io.WriteString(w, `{"code":4011,"message":"access_rejected [U002]"}`)
					return
				}
				w.WriteHeader(429)
				io.WriteString(w, `{"code":4011}`)
			})
			account := taskAccount(a, "qwen4-max")
			r.accounts[accountID(a.UID)] = account
			if mode != "fallback" && mode != "success" {
				account.task = taskRoute{a, time.Now().Add(time.Hour)}
			}
			before := account.task
			req := taskInput("qwen4-max", false)
			size := 600001
			if mode == "short" || mode == "success" {
				size = 131072
			}
			req.Payload["messages"] = []any{map[string]any{"role": "user", "content": strings.Repeat("a", size)}}
			report, err := r.Serve(t.Context(), req)
			var api *provider.APIError
			want := int32(2)
			if mode == "channel" || strings.HasPrefix(mode, "context") {
				want = 1
			}
			if n.Load() != want {
				t.Fatal(n.Load(), err)
			}
			switch mode {
			case "success", "chat-ok":
				if err != nil || mode == "success" && report.UpstreamRoute != "agent_task" {
					t.Fatal(err, report.UpstreamRoute)
				}
			case "short", "channel", "preferred", "fallback", "sse", "u001":
				if !errors.As(err, &api) || api.Status != 429 || (mode == "channel") != (asBillingMap(api.Body["error"])["type"] == "channel_rejected") {
					t.Fatal(err)
				}
			default:
				if account.task != before || !account.Cooldown.IsZero() || !errors.As(err, &api) || api.Status != 400 || asBillingMap(api.Body["error"])["type"] != "context_length_exceeded" {
					t.Fatal(err, account.Cooldown)
				}
			}
		})
	}
}

func BenchmarkTaskRequestLong(b *testing.B) {
	for _, n := range []int{65536, 1048576} {
		for _, style := range []string{"text", "code"} {
			b.Run(fmt.Sprint(n, style), func(b *testing.B) {
				pattern := "abcdefg "
				if style == "code" {
					pattern = "a<b && c>d;\n"
				}
				content := strings.Repeat(pattern, n/len(pattern))
				body := taskInput("m", true).Payload
				body["messages"] = []any{map[string]any{"role": "user", "content": content}}
				a := &auth.Auth{UID: "test", AccessToken: "fake"}
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					prompt, sys, tools := taskPrompt(body)
					req, err := taskRequest(a, "m", conversationID(""), "", prompt, sys, tools)
					if err != nil {
						b.Fatal(err)
					}
					b.ReportMetric(float64(req.ContentLength), "wire-B")
				}
			})
		}
	}
}
func TestTaskIntermediateCompletion(t *testing.T) {
	s := &taskStream{}
	if _, err := s.parse("turn_completion", `{"task_completion":false}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.parse("output", `{"response":"more"}`); err != nil {
		t.Fatal(err)
	}
	if err := s.end(); err != io.ErrUnexpectedEOF {
		t.Fatal(err)
	}
}

func TestTaskTailCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		wantErr    bool
	}{
		{"late usage", "event: token_usage\ndata: {\"prompt_tokens\":4,\"completion_tokens\":2}\n\n", false},
		{"late error", "event: error\ndata: {\"code\":4011}\n\n", true},
		{"new unfinished turn", "event: output\ndata: {\"response\":\"more\"}\n\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, writer := io.Pipe()
			defer body.Close()
			fallback := time.AfterFunc(4*time.Second, func() { body.Close() })
			defer fallback.Stop()
			defer writer.Close()
			events := newEvents(body)
			events.task = &taskStream{ctx: t.Context(), body: body}
			defer events.task.stopTail()
			go func() {
				defer writer.Close()
				io.WriteString(writer, "event: output\ndata: {\"response\":\"ok\"}\n\nevent: turn_completion\ndata: {\"task_completion\":true}\n\n")
				io.WriteString(writer, tc.tail)
				if !tc.wantErr {
					<-t.Context().Done()
				}
			}()
			first, err := events.next()
			if err != nil {
				t.Fatal(err)
			}
			var buf strings.Builder
			err = normalizeStream(&buf, events, first, "m", nil)
			if !tc.wantErr && !events.task.tailExpired.Load() {
				t.Fatal("tail did not terminate")
			}
			if tc.wantErr != (err != nil) {
				t.Fatal(err)
			}
			if !tc.wantErr && (!strings.Contains(buf.String(), `"completion_tokens":2`) || strings.Count(buf.String(), "[DONE]") != 1) {
				t.Fatal(buf.String())
			}
		})
	}
}

func TestTaskImagesAndTools(t *testing.T) {
	img := map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": "private"}}}
	body := map[string]any{"messages": []any{img}}
	if p, _, _ := taskPrompt(body); p != "" {
		t.Fatal("current image lost")
	}
	body["messages"] = []any{img, map[string]any{"role": "assistant", "content": "ok"}, map[string]any{"role": "user", "content": "next"}}
	if p, _, _ := taskPrompt(body); strings.Contains(p, "private") || !strings.Contains(p, "历史图片") {
		t.Fatal(p)
	}
	tools := taskTools{{"name": "lookup"}, {"name": "spawn_agent", "parameters": map[string]any{"properties": map[string]any{"prompt": map[string]any{"type": "string"}}}}}
	events := newEvents(strings.NewReader(`event: tool_call
data: {"toolcall_id":"a","name":"run_mcp","args":{"tool_name":"client_lookup","args":"{\"city\":\""}}

event: tool_call
data: {"toolcall_id":"a","args":{"args":"Paris\"}"}}

event: tool_call
data: {"toolcall_id":"b","name":"Task","args":{"query":"check"}}

event: turn_completion
data: {"finish_reason":"end_turn"}

`))
	events.task = &taskStream{tools: tools}
	first, err := events.next()
	if err != nil {
		t.Fatal(err)
	}
	wire := string(first.ToolCalls)
	for _, want := range []string{"lookup", "Paris", "spawn_agent", "prompt", "check"} {
		if !strings.Contains(wire, want) {
			t.Fatal(wire)
		}
	}
	if end, err := events.next(); err != nil || end.FinishReason != "tool_calls" {
		t.Fatal(end, err)
	}
}
func TestShortCooldownPreservesLongerReason(t *testing.T) {
	until := time.Now().Add(time.Hour)
	a := accountState{Cooldown: until, CooldownKind: upstream.ErrPlanLimit}
	a.coolLocked(upstream.ErrSoftRate, time.Minute)
	if a.Cooldown != until || a.CooldownKind != upstream.ErrPlanLimit {
		t.Fatal(a.Cooldown)
	}
}
func TestPersistedAuthRefusalBeforeFirstSelection(t *testing.T) {
	r := fixtureRuntime(t, nil)
	a := &auth.Auth{UID: "one", Variant: "cn", AccessToken: "old"}
	id := accountID(a.UID)
	r.accounts[id] = taskAccount(a, "m")
	r.observeMaintenance(a, "auth", a.MaintenanceIdentity(), &credentialRefreshError{cause: errMaintenanceExpired})
	next, err := New(filepath.Dir(r.dir), r.db)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.accounts[id] = taskAccount(a, "m")
	if _, err := next.selectAccountFor(provider.ServeRequest{}, "m", "", nil, nil, false); err == nil {
		t.Fatal("expired auth was selected after restart")
	}
	a.AccessToken = "replacement"
	if _, err := next.selectAccountFor(provider.ServeRequest{}, "m", "", nil, nil, false); err != nil {
		t.Fatal(err)
	}
}
func TestSoloLoginOrigins(t *testing.T) {
	r := fixtureRuntime(t, nil)
	for typ, want := range map[string]string{"personal": "solo", "enterprise": "trae"} {
		out, err := r.BeginOwnedLogin(map[string]any{"product": "solo", "account_type": typ}, 5)
		if err != nil {
			t.Fatal(err)
		}
		r.CancelOwnedLogin(text(out["login_id"]), 5)
		if !strings.Contains(text(out["login_url"]), "auth_from="+want) {
			t.Fatal(typ)
		}
	}
}
func TestLiveTraeTask(t *testing.T) {
	path := os.Getenv("WORK2API_TEST_TRAE_TASK")
	if path == "" {
		t.Skip("requires opt-in Trae CN personal credential")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("credential unavailable")
	}
	a, err := auth.Parse(raw)
	if err != nil || a.EnterpriseConsole || a.EnterpriseID != "" || a.Variant != "cn" && a.Variant != "solo" || a.NeedsRefresh(10*time.Minute) {
		t.Fatal("valid domestic personal credential required")
	}
	a.RefreshToken = ""
	model := "deepseek-v4.1-flash"
	r := fixtureRuntime(t, nil)
	account := taskAccount(a, model)
	r.accounts[accountID(a.UID)] = account
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	for _, mode := range []string{"chat", "task", "tool"} {
		if !t.Run(mode, func(t *testing.T) {
			if mode != "chat" {
				account.task = taskRoute{a, time.Now().Add(time.Hour)}
			}
			req := taskInput(model, mode == "task")
			req.Payload["max_tokens"] = float64(128)
			if mode == "tool" {
				req.Payload["messages"] = []any{map[string]any{"role": "user", "content": "Call lookup with query hello. Do not answer directly."}}
				req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "description": "Look up a test value", "parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []any{"query"}}}}}
				req.Payload["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
			}
			start := time.Now()
			report, err := r.Serve(ctx, req)
			t.Logf("mode=%s route=%s status=%s duration=%v input=%d output=%d finish=%s", mode, report.UpstreamRoute, report.Status, time.Since(start), report.InputTokens, report.OutputTokens, report.FinishReason)
			if err != nil || report.Status != "ok" || mode != "chat" && report.UpstreamRoute != "agent_task" {
				t.Fatalf("route failed %T", err)
			}
			w := req.Writer.(*httptest.ResponseRecorder)
			b := w.Body.Bytes()
			if mode == "task" {
				if !strings.Contains(w.Body.String(), "[DONE]") {
					t.Fatal("missing stream terminal")
				}
				b, err = protocol.CollapseStream(w.Body, protocol.Chat, model)
				if err != nil {
					t.Fatal("invalid stream")
				}
			}
			var reply struct {
				Choices []struct {
					Message struct {
						Content string
						Calls   []struct {
							Function struct{ Name, Arguments string }
						} `json:"tool_calls"`
					}
				}
			}
			if json.Unmarshal(b, &reply) != nil || len(reply.Choices) != 1 {
				t.Fatal("missing choice")
			}
			m := reply.Choices[0].Message
			if mode == "tool" {
				if len(m.Calls) != 1 || m.Calls[0].Function.Name != "lookup" || taskObject(m.Calls[0].Function.Arguments)["query"] != "hello" {
					t.Fatal("unexpected tool")
				}
			} else if !strings.Contains(m.Content, "OK") {
				t.Fatal("missing OK")
			}
		}) {
			return
		}
	}
}
func BenchmarkTaskRequest(b *testing.B) {
	body := taskInput("m", true).Payload
	a := &auth.Auth{UID: "one", Variant: "cn", AccessToken: "fixture"}
	for b.Loop() {
		prompt, system, tools := taskPrompt(body)
		if _, err := taskRequest(a, "m", conversationID(""), "", prompt, system, tools); err != nil {
			b.Fatal(err)
		}
	}
}

func TestTaskHistoryFinalAnswer(t *testing.T) {
	const answer = `{"role":"assistant","content":[{"type":"text","text":"O"},{"type":"thinking","text":"private"},{"type":"text","text":"K"}]}`
	history := func(messages string) string {
		data, _ := json.Marshal(map[string]any{"history_data": map[string]any{"history_id": "h", "messages": `{"raw_messages":[` + messages + `]}`}})
		return fmt.Sprintf("event: history\ndata: %s\n\n", data)
	}
	const done = "event: turn_completion\ndata: {}\n\n"
	const output = "event: output\ndata: {\"response\":\"live\"}\n\n"
	for _, tc := range []struct{ name, stream, want string }{
		{"only", history(answer) + done, "OK"},
		{"latest", history(`{"role":"assistant","content":"old"},{"role":"user","content":"test"},`+answer) + done, "OK"},
		{"snapshot", history(answer) + history(answer) + done, "OK"},
		{"live first", output + history(answer) + done, "live"},
		{"whitespace", strings.Replace(output, "live", " ", 1) + history(answer) + done, " OK"},
		{"tool after history", history(answer) + "event: tool_call\ndata: {\"name\":\"ToolSearch\"}\n\n" + done, ""},
		{"tool block", history(`{"role":"assistant","content":[{"type":"text","text":"private"},{"type":"tool_use","name":"ToolSearch"}]}`) + done, ""},
		{"live last", history(answer) + output + done, "live"},
		{"stale", history(answer) + history(`{"role":"user","content":"new"}`) + done, ""},
		{"tool", history(`{"role":"assistant","content":"private","tool_calls":[{"name":"ToolSearch"}]}`) + done, ""},
		{"child", strings.Replace(history(answer), `"history_data":`, `"parent_agent_run_id":"child","history_data":`, 1) + done, ""},
		{"compaction", strings.Replace(history(answer), `"history_data":`, `"replaces_history_ids":["old"],"history_data":`, 1) + done, ""},
		{"refused", history(answer) + "event: turn_completion\ndata: {\"finish_reason\":\"content_filter\"}\n\n", ""},
		{"intermediate", history(answer) + "event: turn_completion\ndata: {\"task_completion\":false}\n\n", ""},
		{"unfinished", history(answer), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, tools := range []taskTools{nil, {{"name": "lookup"}}} {
				events := newEvents(strings.NewReader(tc.stream))
				events.task = &taskStream{tools: tools}
				var out strings.Builder
				for {
					e, err := events.next()
					if err != nil {
						if tc.want != "" || err != errTraeEmptyReply && !errors.Is(err, io.ErrUnexpectedEOF) {
							t.Fatal(err)
						}
						break
					}
					if e.Event == "done" {
						if tc.want == "" {
							t.Fatal("empty success")
						}
						break
					}
					out.WriteString(e.Response)
				}
				if out.String() != tc.want {
					t.Fatal(out.String())
				}
			}
		})
	}
}
func TestChannelDenialIsScoped(t *testing.T) {
	for _, route := range []string{"v5", "consumer", "task", "fallback"} {
		t.Run(route, func(t *testing.T) {
			var n atomic.Int32
			r := fixtureRuntime(t, func(w http.ResponseWriter, q *http.Request) {
				count := n.Add(1)
				if route == "fallback" && count == 1 {
					io.WriteString(w, "event: error\ndata: {\"code\":4011}\n\n")
					return
				}
				if count == 1 || route == "fallback" && count == 2 {
					if route == "consumer" {
						io.WriteString(w, "event: error\ndata: {\"code\":4011,\"message\":\"access_rejected [U002]\"}\n\n")
						return
					}
					w.WriteHeader(403)
					io.WriteString(w, `{"code":4011,"message":"access_rejected [U002]"}`)
					return
				}
				if q.URL.Path == upstream.EpChat {
					io.WriteString(w, "event: output\ndata: {\"response\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
					return
				}
				if route == "task" {
					io.WriteString(w, "event: output\ndata: {\"response\":\"ok\"}\n\nevent: turn_completion\ndata: {}\n\n")
					return
				}
				io.WriteString(w, "event: output_text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: request_completion\ndata: {}\n\n")
			})
			identity := &auth.Auth{UID: "test", Variant: "cn", AccessToken: "fixture"}
			a := taskAccount(identity, "m")
			if route == "v5" {
				a.Catalogs["cn"][0].ConfigName = "m"
			}
			if route == "task" {
				a.task = taskRoute{identity, time.Now().Add(time.Hour)}
			}
			a.Catalogs["cn"] = append(a.Catalogs["cn"], upstream.ModelInfo{ID: "other"})
			a.Models = a.Catalogs["cn"]
			id := accountID("test")
			r.accounts[id] = a
			want := int32(1)
			if route == "fallback" {
				want = 2
			}
			_, err := r.Serve(t.Context(), taskInput("m", false))
			var api *provider.APIError
			if !errors.As(err, &api) || asBillingMap(api.Body["error"])["type"] != "channel_rejected" || n.Load() != want {
				t.Fatal(err, n.Load())
			}
			req := taskInput("M", false)
			req.AppName = "model-test"
			_, err = r.Serve(t.Context(), req)
			if !errors.As(err, &api) || api.Status != 429 || api.RetryAfter < 1 || api.RetryAfter > 60 || asBillingMap(api.Body["error"])["source"] != "gateway_selection" || n.Load() != want {
				t.Fatal(err, n.Load())
			}
			if !a.Cooldown.IsZero() || !a.RateSince.IsZero() || a.Failures != 0 || len(r.Models(t.Context())) != 2 {
				t.Fatal("denial leaked to account or catalog")
			}
			if _, err = r.Serve(t.Context(), taskInput("other", false)); err != nil || n.Load() != want+1 {
				t.Fatal(err, n.Load())
			}
			a.channelDenials[channelKey{identity, "m"}] = time.Now().Add(-time.Second)
			if _, err = r.Serve(t.Context(), taskInput("m", false)); err != nil || n.Load() != want+2 {
				t.Fatal(err, n.Load())
			}
		})
	}
}

func TestChannelDenialDoesNotFollowReauthorization(t *testing.T) {
	old := &auth.Auth{UID: "u", Variant: "cn"}
	current := &auth.Auth{UID: "u", Variant: "cn"}
	solo := &auth.Auth{UID: "u", Variant: "solo"}
	a := taskAccount(current, "m")
	a.Identities["solo"] = solo
	r := &Runtime{accounts: map[string]*accountState{"account": a}}
	r.coolRejection("account", "m", old, upstream.ErrChannelRejected, 0)
	if len(a.channelDenials) != 0 {
		t.Fatal("stale rejection")
	}
	r.coolRejection("account", "m", current, upstream.ErrChannelRejected, 0)
	if r.modelIdentityAvailableLocked(a, current, "m") || !r.modelIdentityAvailableLocked(a, solo, "m") {
		t.Fatal("denial crossed products")
	}
}

func TestTaskHistoryDelivery(t *testing.T) {
	const answer = `{"raw_messages":[{"role":"assistant","content":[{"type":"text","text":"answer"}]}]}`
	data, _ := json.Marshal(map[string]any{"history_data": map[string]any{"history_id": "h", "messages": answer}})
	var sends atomic.Int32
	r := fixtureRuntime(t, func(w http.ResponseWriter, q *http.Request) {
		sends.Add(1)
		if "https://"+q.Host+q.URL.Path != taskURL {
			t.Error("unexpected route")
		}
		fmt.Fprintf(w, "event: history\ndata: %s\n\nevent: token_usage\ndata: {\"prompt_tokens\":21,\"completion_tokens\":5}\n\nevent: turn_completion\ndata: {}\n\n", data)
	})
	identity := &auth.Auth{UID: "one", Variant: "cn", AccessToken: "fixture"}
	a := taskAccount(identity, "m")
	a.task = taskRoute{identity, time.Now().Add(time.Hour)}
	r.accounts[accountID("one")] = a
	for _, stream := range []bool{true, false} {
		req := taskInput("m", stream)
		report, err := r.Serve(t.Context(), req)
		out := req.Writer.(*httptest.ResponseRecorder).Body.String()
		if err != nil || report.Status != "ok" || report.UpstreamRoute != "agent_task" || report.InputTokens != 21 || report.OutputTokens != 5 || strings.Count(out, "answer") != 1 || strings.Contains(out, "[DONE]") != stream {
			t.Fatal(err, report, out)
		}
	}
	if sends.Load() != 2 {
		t.Fatal(sends.Load())
	}
}

func TestTaskInlineFile(t *testing.T) {
	body, ok := taskContent([]any{map[string]any{"type": "file", "file": map[string]any{"filename": "a.md", "file_data": "T0s="}}, map[string]any{"type": "input_file", "filename": "bad.txt", "file_data": "QQBC"}}, true, nil)
	if !ok || !strings.Contains(body, "OK") || !strings.Contains(body, "not read") {
		t.Fatal(body)
	}
}

func TestModelDenialAcrossIdentities(t *testing.T) {
	r := fixtureRuntime(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") })
	cn := &auth.Auth{UID: "test", Variant: "cn", AccessToken: "fixture"}
	solo := &auth.Auth{UID: "test", Variant: "solo", AccessToken: "fixture"}
	a := taskAccount(cn, "m")
	a.Identities["solo"] = solo
	vision := false
	a.Catalogs["solo"] = []upstream.ModelInfo{{ID: "m", Multimodal: &vision}, {ID: "m-1214"}}
	a.mergeModels()
	id := accountID("test")
	r.accounts[id] = a
	now := time.Now()
	a.channelDenials = map[channelKey]time.Time{{cn, "m"}: now.Add(50 * time.Second), {solo, "m"}: now.Add(12 * time.Second)}
	check := func(image bool, kind string, retry int) {
		t.Helper()
		selected, err := r.selectAccountFor(taskInput("M", false), "M", "", nil, nil, image)
		if kind == "" {
			if selected != id || err != nil {
				t.Fatal(selected, err)
			}
			return
		}
		var api *provider.APIError
		if !errors.As(err, &api) || asBillingMap(api.Body["error"])["type"] != kind || api.RetryAfter < retry-1 || api.RetryAfter > retry {
			t.Fatal(err, api)
		}
	}
	check(false, "model_cooldown", 12)
	check(true, "model_cooldown", 50)
	data := r.AdminData(t.Context())
	rows, _ := data.Models[0]["accounts"].([]map[string]any)
	if len(rows) != 1 || rows[0]["model_cooldown_until"] != float64(a.channelDenials[channelKey{solo, "m"}].UnixMilli())/1000 || data.Models[1]["accounts"] != nil || data.Accounts[0]["healthy"] != true {
		t.Fatal(data.Models)
	}
	a.Cooldown = now.Add(30 * time.Second)
	check(false, "account_cooldown", 30)
	a.Cooldown = time.Time{}
	a.ModelCooldowns = map[*auth.Auth]map[string]time.Time{cn: {"m": now.Add(time.Hour)}}
	check(false, "model_cooldown", 12)
	delete(a.channelDenials, channelKey{solo, "m"})
	check(false, "", 0)
	if r.AdminData(t.Context()).Models[0]["accounts"] != nil {
		t.Fatal("alternate identity is available")
	}
}

func TestTaskWireTools(t *testing.T) {
	for _, n := range []int{0, 1, 16, 23} {
		var tools taskTools
		for i := 0; i < n; i++ {
			tools = append(tools, map[string]any{"name": fmt.Sprintf("lookup%d", i)})
		}
		if n > 0 {
			tools[0]["name"] = slotPrefix + "0"
		}
		list, names := tools.wire(false)
		if len(list) != 1 || len(names["client"]) != max(n, 16) {
			t.Fatal(n, names)
		}
		var received []map[string]any
		if json.Unmarshal([]byte(taskJSON(list)), &received) != nil {
			t.Fatal("wire encoding")
		}
		entries := taskList(received[0]["tools"])
		if len(entries) != len(names["client"]) {
			t.Fatal("missing slot")
		}
		for i, name := range names["client"] {
			entry := asBillingMap(entries[i])
			if _, exists := entry["label"]; exists {
				t.Fatal("V5-only field in task")
			}
			if i < n {
				if name != tools[i]["name"] || entry["full_label"] != name {
					t.Fatal("client tool changed")
				}
			} else if !tools.placeholder(name) || entry["full_label"] != "client_"+name {
				t.Fatal("unmarked slot")
			}
		}
	}
}

func TestV5ToolWireFields(t *testing.T) {
	tools := taskTools{{"name": "lookup", "description": "lookup description", "parameters": map[string]any{"type": "object"}}}
	list, names := tools.wire(true)
	var received []map[string]any
	if json.Unmarshal([]byte(taskJSON(list)), &received) != nil || len(received) != 1 || len(names["client"]) != 1 || names["client"][0] != "lookup" {
		t.Fatal("unexpected V5 declarations", list, names)
	}
	entries := taskList(received[0]["tools"])
	if len(entries) != 1 {
		t.Fatal("placeholder was declared as a client tool", entries)
	}
	entry := asBillingMap(entries[0])
	label, ok := entry["label"]
	if !ok || label != nil || entry["name"] != "lookup" || entry["full_label"] != "lookup" || entry["description"] != "lookup description" || entry["input_schema"] != `{"type":"object"}` {
		t.Fatal(entry)
	}
}

func TestTaskDroppedSlots(t *testing.T) {
	const slot = "__trae_client_tool_slot_2"
	const textSlot = `{"tool_calls":[{"name":"__trae_client_tool_slot_2","arguments":{}}]}`
	const usage = "event: token_usage\ndata: {\"prompt_tokens\":17,\"completion_tokens\":2}\n\n"
	const done = "event: turn_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n"
	say := func(s string) string { return fmt.Sprintf("event: output\ndata: {\"response\":%q}\n\n", s) }
	call := func(id, name, args string) string {
		return fmt.Sprintf("event: tool_call\ndata: {\"tool_call_id\":%q,\"tool_name\":%q,\"arguments\":%s}\n\n", id, name, args)
	}
	direct := call("s", slot, "{}")
	wrapped := call("s", "run_mcp", `{"server_name":"client","tool_name":"client___trae_client_tool_slot_2","args":{}}`)
	for _, tc := range []struct{ name, events, tool, want string }{
		{"direct", say("Hi") + direct, "lookup", "stop"},
		{"wrapped", say("Hi") + wrapped, "lookup", "stop"},
		{"written", say("Hi\n" + textSlot), "lookup", "stop"},
		{"no-tools", say("Hi\n" + textSlot), "", "stop"},
		{"mixed", direct + call("t", "lookup", "{}"), "lookup", "tool_calls"},
		{"declared", direct, slot, "tool_calls"},
		{"declared-prefix", call("t", "client_"+slot, "{}"), "client_" + slot, "tool_calls"},
		{"slot-only", direct, "lookup", ""},
		{"slot-no-usage", direct, "", ""},
		{"consumed", "", "lookup", ""},
		{"made-up-result", say("Tool result (call_id=a, name=lookup):\nfiction"), "lookup", "stop"},
		{"made-up-user", say("Tool result (call_id=a, name=lookup):\nfiction\nUser: more"), "lookup", ""},
		{"text-only", say(textSlot), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			r := fixtureRuntime(t, func(w http.ResponseWriter, q *http.Request) {
				sends.Add(1)
				if q.URL.Path == upstream.EpChat {
					w.WriteHeader(503)
					return
				}
				io.WriteString(w, tc.events)
				if tc.name != "slot-no-usage" {
					io.WriteString(w, usage)
				}
				io.WriteString(w, done)
			})
			a := &auth.Auth{UID: "one", Variant: "cn", AccessToken: "fixture"}
			acc := taskAccount(a, "m")
			acc.task = taskRoute{a, time.Now().Add(time.Hour)}
			r.accounts[accountID(a.UID)] = acc
			req := taskInput("m", true)
			if tc.tool != "" {
				req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": tc.tool}}}
			}
			report, err := r.Serve(t.Context(), req)
			out := req.Writer.(*httptest.ResponseRecorder).Body.String()
			if sends.Load() != 1 || report.UpstreamRoute != "agent_task" || !report.NoRouteReplay || tc.name != "slot-no-usage" && (report.InputTokens != 17 || report.OutputTokens != 2) {
				t.Fatalf("requests=%d route=%s noReplay=%v usage=%d/%d err=%v", sends.Load(), report.UpstreamRoute, report.NoRouteReplay, report.InputTokens, report.OutputTokens, err)
			}
			if !strings.Contains(tc.tool, slot) && strings.Contains(out, slot) || strings.Contains(out, "fiction") != (tc.name == "made-up-result") {
				t.Fatal(out)
			}
			if tc.want == "" {
				if err == nil || report.Status == "ok" || out != "" && !strings.Contains(out, `"error"`) {
					t.Fatal("empty success", out)
				}
				return
			}
			if err != nil || report.FinishReason != tc.want || strings.Count(out, "[DONE]") != 1 || tc.want == "stop" && tc.name != "made-up-result" && !strings.Contains(out, "Hi") || tc.want == "tool_calls" && strings.Count(out, `"name":"`+tc.tool+`"`) != 1 {
				t.Fatal(err, report.FinishReason, out)
			}
		})
	}
}

func TestTraeConsumedBeforeFirstOutput(t *testing.T) {
	const usage = "event: token_usage\ndata: {\"prompt_tokens\":21,\"completion_tokens\":3}\n\n"
	const refusal = "event: error\ndata: {\"code\":\"4011\"}\n\n"
	for _, route := range []string{"chat", "task", "v5"} {
		for _, last := range []string{"refused", "eof", "filtered"} {
			if route == "chat" && last == "filtered" {
				continue
			}
			t.Run(route+"/"+last, func(t *testing.T) {
				var sends atomic.Int32
				handler := func(w http.ResponseWriter, r *http.Request) {
					if sends.Add(1) > 1 {
						w.WriteHeader(400)
						return
					}
					if last == "filtered" {
						if route == "task" {
							io.WriteString(w, "event: thought\ndata: {\"reasoning_content\":\"thinking\"}\n\nevent: tool_call\ndata: {\"tool_name\":\"__trae_client_tool_slot_0\",\"arguments\":{}}\n\n")
						} else {
							io.WriteString(w, "event: reasoning_delta\ndata: {\"delta\":\"thinking\"}\n\nevent: tool_call_delta\ndata: {\"tool_name\":\"__trae_client_tool_slot_0\",\"arguments_delta\":\"{}\"}\n\n")
						}
					}
					io.WriteString(w, usage)
					switch last {
					case "refused":
						io.WriteString(w, refusal)
					case "filtered":
						end := "turn_completion"
						if route == "v5" {
							end = "request_completion"
						}
						fmt.Fprintf(w, "event: %s\ndata: {\"finish_reason\":\"tool_calls\"}\n\n", end)
					}
				}
				var r *Runtime
				if route == "v5" {
					r, _ = v5Fixture(t, handler)
				} else {
					r = fixtureRuntime(t, handler)
					a := &auth.Auth{UID: "one", Variant: "cn", AccessToken: "fixture"}
					acc := taskAccount(a, "m")
					if route == "task" {
						acc.task = taskRoute{a, time.Now().Add(time.Hour)}
					}
					r.accounts[accountID(a.UID)] = acc
				}
				rep, err := r.Serve(t.Context(), taskInput("m", false))
				if err == nil || !rep.NoRouteReplay || sends.Load() != 1 || rep.InputTokens != 21 || rep.OutputTokens != 3 {
					t.Fatalf("err=%v noReplay=%v sends=%d in/out=%d/%d", err, rep.NoRouteReplay, sends.Load(), rep.InputTokens, rep.OutputTokens)
				}
			})
		}
	}
}
