package opencode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"work2api/internal/core/protocol"
)

const longCallFailure = `{"error":{"message":"LiteLLM - Invalid 'input[312].call_id': string too long. Expected a string with maximum length 64, but got a string with length 88 instead."}}`

func TestStaleReasoningRecoveryPreservesBilledFailure(t *testing.T) {
	for _, tc := range []struct {
		limit  int
		billed bool
	}{{1, false}, {2, true}, {2, false}} {
		limit := tc.limit
		calls := 0
		rt := subscriptionTestRuntime(t, func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return subscriptionJSON(400, `{"error":{"message":"reasoning item expired"}}`), nil
			}
			if !tc.billed {
				return subscriptionJSON(503, `{"error":{"message":"busy"}}`), nil
			}
			return subscriptionJSON(503, `{"error":{"message":"busy"},"usage":{"input_tokens":7,"output_tokens":2}}`), nil
		})
		rt.cfg.Retry.MaxAttempts = limit
		rt.transports.items[0].checking.Store(true)
		rt.zenNodes, _ = newNodePool([]string{"test-a"}, rt.transports, time.Second)
		route := Route{ID: "m", Tier: TierZen, Protocol: protocol.Responses}
		body := []byte(`{"model":"m","input":[{"type":"reasoning","id":"expired"},{"role":"user","content":"next"}]}`)
		resp, _, err := rt.doUpstream(t.Context(), route, fixtureRouteBodies(map[Tier][]byte{TierZen: body}), RequestIDs{})
		if err != nil || resp == nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if calls != limit || rejectionConsumed(resp) != tc.billed || !tc.billed && resp.StatusCode != 400 {
			t.Errorf("limit=%d sent=%d status=%d consumed=%t", limit, calls, resp.StatusCode, rejectionConsumed(resp))
		}
	}
}

func TestBilledStreamHeadStopsReplay(t *testing.T) {
	const usage = "data: " + `{"usage":{"prompt_tokens":7},"choices":[]}` + "\n\n"
	for _, tc := range []struct {
		name   string
		from   protocol.Protocol
		wire   string
		output int
	}{
		{"eof", protocol.Chat, usage, 0},
		{"malformed", protocol.Chat, usage + "data: {\n\n", 0},
		{"split", protocol.Chat, usage + "data: " + `{"error":{"status":503,"message":"busy"},"usage":{"completion_tokens":2}}` + "\n\n", 2},
		{"zero", protocol.Chat, usage + "data: " + `{"error":{"status":503,"message":"busy"},"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\n", 0},
		{"cache", protocol.Anthropic, "data: " + `{"type":"message_start","message":{"usage":{"input_tokens":0,"cache_read_input_tokens":7}}}` + "\n\ndata: " + `{"type":"error","error":{"status":503,"message":"busy"}}` + "\n\n", 0},
		{"responses", protocol.Responses, "data: " + `{"type":"response.created","response":{"usage":{"input_tokens":7}}}` + "\n\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rt := subscriptionTestRuntime(t, func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.wire)), Request: r}, nil
			})
			rt.cfg.Retry.MaxAttempts = 3
			rt.transports.items[0].checking.Store(true)
			rt.zenNodes, _ = newNodePool([]string{"test-a", "test-b"}, rt.transports, time.Second)
			route := Route{ID: "m", Tier: TierZen, Protocol: tc.from, KeyTiers: []Tier{TierZen, TierGo}}
			body := []byte(`{"model":"m","messages":[]}`)
			resp, _, used, err := rt.doUpstreamTiers(t.Context(), route, fixtureRouteBodies(map[Tier][]byte{TierZen: body, TierGo: body}), RequestIDs{}, 0)
			if err != nil || resp == nil || resp.StatusCode < 400 || calls != 1 || used != 1 {
				t.Fatalf("sent=%d attempts=%d err=%v", calls, used, err)
			}
			defer resp.Body.Close()
			report := copyErrorResponse(httptest.NewRecorder(), tc.from, tc.from, resp, "")
			if !report.NoRouteReplay || report.InputTokens != 7 || report.OutputTokens != tc.output {
				t.Fatal(report)
			}
		})
	}
}

type waitForDeadline struct{ context.Context }

func (r waitForDeadline) Read([]byte) (int, error) {
	<-r.Done()
	return 0, r.Err()
}

func TestFirstEventDeadlineAfterUsageStopsReplay(t *testing.T) {
	client := &http.Client{Transport: catalogTestTransport(func(r *http.Request) (*http.Response, error) {
		prefix := strings.NewReader("data: " + `{"usage":{"prompt_tokens":7},"choices":[]}` + "\n\n")
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(prefix, waitForDeadline{r.Context()})), Request: r}, nil
	})}
	req, _ := newUpstreamRequest(t.Context(), "https://example.test", protocol.Chat, []byte("{}"), RequestIDs{}, "test")
	resp, err := doInferenceAttempt(client, req, protocol.Chat, 50*time.Millisecond)
	if err != nil || !rejectionConsumed(resp) {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	report := copyErrorResponse(httptest.NewRecorder(), protocol.Chat, protocol.Chat, resp, "")
	if resp.StatusCode != 504 || !report.NoRouteReplay || report.InputTokens != 7 {
		t.Fatal(resp.StatusCode, report)
	}
}

func TestRelayDoesNotStackLegacyAndIDRecovery(t *testing.T) {
	const history = `{"messages":[{"role":"assistant","tool_calls":[{"id":"`
	raw := []byte(history + strings.Repeat("a", 88) + `"}]}]}`)
	for _, limit := range []int{1, 2, 3} {
		calls, attempts := 0, 1
		client := &http.Client{Transport: catalogTestTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return subscriptionJSON(404, "{}"), nil
			}
			return subscriptionJSON(400, longCallFailure), nil
		})}
		req, _ := newUpstreamRequest(t.Context(), "https://opencode.ai/inference", protocol.Chat, raw, RequestIDs{}, "test")
		var rt Runtime
		resp, err := rt.relayAttempt(client, req, protocol.Chat, "m", raw, &attempts, limit, func() error { return nil }, false)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if calls != min(limit, 2) || attempts != calls {
			t.Errorf("limit=%d sent=%d counted=%d", limit, calls, attempts)
		}
	}
}

func TestConsumedRejectionStopsAlternateRoutes(t *testing.T) {
	for _, anonymous := range []bool{false, true} {
		calls := 0
		rt := subscriptionTestRuntime(t, func(r *http.Request) (*http.Response, error) {
			calls++
			return subscriptionJSON(503, `{"error":{"message":"busy"},"usage":{"prompt_tokens":7,"completion_tokens":2}}`), nil
		})
		rt.cfg.Retry.MaxAttempts = 3
		rt.anonymous = newAnonymousPool(true, rt.transports, time.Second)
		rt.zenNodes, _ = newNodePool([]string{"test-a", "test-b"}, rt.transports, time.Second)
		route := Route{ID: "m", Tier: TierZen, Anonymous: anonymous, Protocol: protocol.Chat, KeyTiers: []Tier{TierZen, TierGo}}
		body := []byte(`{"model":"m","messages":[]}`)
		resp, _, used, err := rt.doUpstreamTiers(t.Context(), route, fixtureRouteBodies(map[Tier][]byte{TierZen: body, TierGo: body}), RequestIDs{}, 0)
		if err != nil || resp == nil || resp.StatusCode != 503 || calls != 1 || used != 1 {
			t.Fatal(anonymous, err, used, calls)
		}
		resp.Body.Close()
	}
}

func TestRelayRejectionKeepsEarlierUsage(t *testing.T) {
	raw := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"` + strings.Repeat("b", 88) + `"}]}]}`)
	req, _ := newUpstreamRequest(t.Context(), "https://example.test", protocol.Chat, raw, RequestIDs{}, "test")
	var rt Runtime
	attempts := 1
	client := &http.Client{Transport: catalogTestTransport(func(r *http.Request) (*http.Response, error) {
		body := `data: {"usage":{"prompt_tokens":7,"completion_tokens":2},"choices":[]}` + "\n\nevent: error\ndata: " + longCallFailure + "\n\n"
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	resp, err := rt.relayAttempt(client, req, protocol.Chat, "m", raw, &attempts, 2, func() error { return nil }, false)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := readErrorBody(resp.Body, 1<<20)
	u, known := protocol.ResponseUsage(protocol.Chat, b)
	if attempts != 1 || !known || u.Input != 7 || u.Output != 2 || !deterministicRequestRejection(resp) {
		t.Fatal(attempts, u)
	}
}

func TestRelayHistoryIDsStopAtBudgetAndConsumption(t *testing.T) {
	long := strings.Repeat("b", 88)
	request := `{"messages":[{"role":"assistant","tool_calls":[{"id":"` + long + `"}]}]}`
	for _, tc := range []struct {
		raw, failure string
		limit, want  int
		deny         bool
	}{
		{request, longCallFailure, 1, 1, false},
		{request, longCallFailure, 3, 1, true},
		{request, longCallFailure, 3, 2, false},
		{request, strings.Replace(longCallFailure, "64", "640", 1), 2, 1, false},
		{request, strings.Replace(longCallFailure, "call_id", "id", 1), 2, 1, false},
		{strings.Replace(request, long, "short", 1), longCallFailure, 2, 1, false},
		{request, `{"usage":{"prompt_tokens":5},` + longCallFailure[1:], 2, 1, false},
		{request, `{"choices":[{"message":{"content":"OK"}}],` + longCallFailure[1:], 2, 1, false},
	} {
		var rt Runtime
		calls, attempts := 0, 1
		client := &http.Client{Transport: catalogTestTransport(func(r *http.Request) (*http.Response, error) { calls++; return subscriptionJSON(422, tc.failure), nil })}
		req, _ := newUpstreamRequest(t.Context(), "https://example.test", protocol.Chat, []byte(tc.raw), RequestIDs{}, "k")
		resp, err := rt.relayAttempt(client, req, protocol.Chat, "m", []byte(tc.raw), &attempts, tc.limit, func() error {
			if tc.deny {
				return errors.New("revoked")
			}
			return nil
		}, true)
		if (err != nil) != tc.deny || calls != tc.want || attempts != calls || len(rt.relayIDs) != 0 {
			t.Fatal(calls, attempts, tc, err)
		}
		if resp != nil {
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(raw) != tc.failure {
				t.Fatal("lost original error")
			}
		}
	}
}

func TestRelayHistoryIDsAndLearning(t *testing.T) {
	long := strings.Repeat("a", 88)
	short := protocol.BoundCallID(long)
	for _, from := range []protocol.Protocol{protocol.Chat, protocol.Anthropic} {
		body := `{"messages":[{"role":"assistant","tool_calls":[{"id":"LONG","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"LONG","content":"LONG"}],"metadata":{"id":"LONG","n":9007199254740993}}`
		if from == protocol.Anthropic {
			body = `{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"read","id":"LONG","input":{"id":"LONG","n":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"LONG","content":"LONG"}]}]}`
		}
		raw := []byte(strings.ReplaceAll(body, "LONG", long))
		var rt Runtime
		calls, checks := 0, 0
		client := &http.Client{Transport: catalogTestTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			b, _ := io.ReadAll(r.Body)
			if calls == 1 || calls == 4 {
				if string(b) != string(raw) {
					t.Fatal("rewritten before refusal")
				}
				return subscriptionJSON(400, longCallFailure), nil
			}
			if strings.Count(string(b), short) != 2 || strings.Count(string(b), long) != 2 || !strings.Contains(string(b), "9007199254740993") {
				t.Fatal(string(b))
			}
			return subscriptionJSON(200, "{}"), nil
		})}
		for _, model := range []string{"m", "m", "other"} {
			req, _ := newUpstreamRequest(context.Background(), "https://example.test", from, raw, RequestIDs{}, "test")
			attempts := 1
			resp, err := rt.relayAttempt(client, req, from, model, raw, &attempts, 2, func() error { checks++; return nil }, false)
			if err != nil || resp.StatusCode != 200 || attempts > 2 {
				t.Fatal(attempts, err)
			}
			resp.Body.Close()
		}
		if calls != 5 || checks != 2 {
			t.Fatal(calls, checks)
		}
	}
}
