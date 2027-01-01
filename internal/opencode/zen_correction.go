package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/tokenusage"
)

// Only the successful Zen attempt can supply the client and wire identity.
type zenCorrection struct {
	native    map[string]bool
	client    *http.Client
	req       *http.Request
	attempts  int
	continued bool
	first     protocol.Usage
	repeated  *stubTurn
}

func (rt *Runtime) correctZen(ctx context.Context, resp *http.Response, route Route, uid string, z *zenCorrection) (*http.Response, error) {
	if z.req == nil || z.client == nil || z.req.GetBody == nil || ctx.Err() != nil {
		return resp, nil
	}
	if resp.Request != nil && resp.Request.URL != nil && *resp.Request.URL != *z.req.URL {
		return resp, nil
	}
	turn := zenStubTurn(ctx, resp, route, z.native)
	if turn == nil {
		return resp, nil
	}
	getBody := z.req.GetBody
	if resp.Request != nil && resp.Request.GetBody != nil && resp.Request.Header.Get("Content-Encoding") == "" {
		getBody = resp.Request.GetBody
	}
	body, err := getBody()
	if err != nil {
		return resp, nil
	}
	defer body.Close()
	var request map[string]json.RawMessage
	if json.NewDecoder(body).Decode(&request) != nil {
		return resp, nil
	}
	field := "messages"
	if route.Protocol == protocol.Responses {
		field = "input"
	}
	history := bytes.TrimSpace(request[field])
	if len(history) < 2 || history[0] != '[' {
		return resp, nil
	}
	extra, err := json.Marshal(turn.history)
	if err != nil {
		return resp, nil
	}
	history = bytes.TrimSpace(history[:len(history)-1])
	if len(history) > 1 {
		history = append(history, ',')
	}
	request[field] = append(history, extra[1:]...)
	wire, err := json.Marshal(request)
	if err != nil {
		return resp, nil
	}

	z.first, z.continued = turn.usage, true
	resp.Body.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if registry := rt.registry.Load(); registry != nil && !registry.IsCurrent(rt) || route.GoZenFree && rt.goKeyCount() == 0 || !rt.ZenCorrectionEnabled() {
		return nil, provider.NewAPIError(403, "OpenCode 配置已变更", "account_not_allowed")
	}
	if err := provider.CheckDispatch(ctx, provider.AccountRef{Provider: runtimeName, LocalID: uid}, runtimePrefix+route.ID); err != nil {
		return nil, err
	}
	client := *z.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	next := requestWithBody(z.req, wire)
	streamwatch.StartAttempt(ctx)
	reply, err := doInferenceAttempt(&client, next, route.Protocol, time.Duration(rt.cfg.Performance.AttemptTimeoutSeconds)*time.Second)
	streamwatch.AttemptResult(ctx, upstreamStatus(reply))
	if err == nil && reply.StatusCode/100 == 2 {
		z.repeated = zenStubTurn(ctx, reply, route, z.native)
	}
	return reply, err
}

type stubTurn struct {
	history []any
	usage   protocol.Usage
	last    string
}

var errNotStub = errors.New("not a placeholder-only turn")

// Stop peeking on the first answer, thought or ordinary tool. Replay the
// exact prefix (including scanner read-ahead) if the turn is not eligible.
func zenStubTurn(ctx context.Context, resp *http.Response, route Route, native map[string]bool) *stubTurn {
	head := resp.Body
	if b, ok := head.(*attemptBody); ok {
		head = b.ReadCloser
	}
	if b, ok := head.(*streamPrefixBody); ok && len(b.prefix) > 0 && !bytes.Contains(b.prefix, []byte("tool")) && !bytes.Contains(b.prefix, []byte("function_call")) {
		return nil
	}
	limit := int64(64 << 10)
	if n := streamwatch.ResponseLimit(ctx); n > 0 {
		limit = min(limit, n)
	}
	var prefix bytes.Buffer
	source := resp.Body
	watch := streamwatch.NewWatch(source, streamwatch.WithResponseLimit(ctx, 0), 0, 0)
	defer watch.Close()
	input := io.TeeReader(io.LimitReader(watch.Reader(source), limit+1), &prefix)
	defer func() { resp.Body = &streamPrefixBody{prefix: prefix.Bytes(), Reader: source, body: source} }()
	var raw []byte
	var err error
	var usage protocol.Usage
	single := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json")
	if single {
		if resp.ContentLength > limit {
			return nil
		}
		_, err = io.Copy(io.Discard, input)
		raw = prefix.Bytes()
	} else {
		guard := stubGuard{proto: route.Protocol, native: native}
		raw, usage, _, err = protocol.CollapseStreamWithRewrite(context.Background(), input, route.Protocol, route.ID, guard.check)
		if !guard.stopped {
			return nil
		}
	}
	var obj map[string]any
	if ctx.Err() != nil || err != nil || watch.Err() != nil || int64(prefix.Len()) > limit || jsonutil.UnmarshalPayload(raw, &obj) != nil || obj["error"] != nil {
		return nil
	}
	if single {
		usage, _ = protocol.ResponseUsageFromMap(route.Protocol, obj)
	}
	if usage.InvalidTokens {
		return nil
	}
	turn := &stubTurn{usage: usage}
	turn.history = turn.results(route.Protocol, obj, native)
	if len(turn.history) == 0 {
		return nil
	}
	return turn
}

type stubGuard struct {
	native  map[string]bool
	proto   protocol.Protocol
	stopped bool
	names   map[int]string
}

func (g *stubGuard) check(o map[string]any) error {
	if o == nil {
		return nil
	}
	if o["error"] != nil {
		return errNotStub
	}
	switch g.proto {
	case protocol.Chat:
		choices := jsonutil.SliceAt(o, "choices")
		if len(choices) > 1 {
			return errNotStub
		}
		for _, v := range choices {
			c, _ := v.(map[string]any)
			if g.stopped || jsonutil.IntAt(c, "index") != 0 || c["message"] != nil {
				return errNotStub
			}
			d := jsonutil.MapAt(c, "delta")
			if !stubOnlyFields(d) {
				return errNotStub
			}
			for pos, raw := range jsonutil.SliceAt(d, "tool_calls") {
				call, _ := raw.(map[string]any)
				index := pos
				if call["index"] != nil {
					index = jsonutil.IntAt(call, "index")
				}
				if g.names == nil {
					g.names = map[int]string{}
				}
				name := g.names[index] + jsonutil.StringAt(call, "function", "name")
				if !slices.ContainsFunc(anonymousCoreTools, func(tool string) bool { return !g.native[tool] && strings.HasPrefix(tool, name) }) {
					return errNotStub
				}
				g.names[index] = name
			}
			if reason := jsonutil.StringAt(c, "finish_reason"); reason != "" {
				if reason != "stop" && reason != "tool_calls" {
					return errNotStub
				}
				for _, name := range g.names {
					if !slices.Contains(anonymousCoreTools, name) {
						return errNotStub
					}
				}
				g.stopped = true
			}
		}
	case protocol.Anthropic:
		switch o["type"] {
		case "message_start", "ping", "content_block_stop", "message_stop":
		case "content_block_start":
			name := jsonutil.StringAt(o, "content_block", "name")
			if g.native[name] || jsonutil.StringAt(o, "content_block", "type") != "tool_use" || !slices.Contains(anonymousCoreTools, name) {
				return errNotStub
			}
		case "content_block_delta":
			if jsonutil.StringAt(o, "delta", "type") != "input_json_delta" {
				return errNotStub
			}
		case "message_delta":
			reason := jsonutil.StringAt(o, "delta", "stop_reason")
			g.stopped = reason == "tool_use" || reason == "end_turn"
		default:
			return errNotStub
		}
	case protocol.Responses:
		switch o["type"] {
		case "response.created", "response.in_progress", "response.function_call_arguments.delta", "response.function_call_arguments.done":
		case "response.output_item.added", "response.output_item.done":
			name := jsonutil.StringAt(o, "item", "name")
			if g.native[name] || jsonutil.StringAt(o, "item", "type") != "function_call" || !slices.Contains(anonymousCoreTools, name) {
				return errNotStub
			}
		case "response.completed":
			g.stopped = true
		default:
			return errNotStub
		}
	}
	return nil
}

func stubOnlyFields(m map[string]any) bool {
	for k, v := range m {
		if k != "role" && k != "tool_calls" && v != nil && v != "" {
			return false
		}
	}
	return true
}

func (turn *stubTurn) results(proto protocol.Protocol, o map[string]any, native map[string]bool) []any {
	var calls, results []any
	switch proto {
	case protocol.Chat:
		choices := jsonutil.SliceAt(o, "choices")
		if len(choices) != 1 {
			return nil
		}
		choice, _ := choices[0].(map[string]any)
		msg := jsonutil.MapAt(choice, "message")
		if !stubOnlyFields(msg) || choice["finish_reason"] != "tool_calls" && choice["finish_reason"] != "stop" {
			return nil
		}
		calls = jsonutil.SliceAt(msg, "tool_calls")
	case protocol.Anthropic:
		if o["stop_reason"] != "tool_use" && o["stop_reason"] != "end_turn" {
			return nil
		}
		calls = jsonutil.SliceAt(o, "content")
	case protocol.Responses:
		if o["status"] != "completed" {
			return nil
		}
		calls = jsonutil.SliceAt(o, "output")
	}
	if len(calls) == 0 || len(calls) > streamwatch.MaxReplyItems {
		return nil
	}
	seen := make(map[string]bool, len(calls))
	for i, raw := range calls {
		c, _ := raw.(map[string]any)
		name, key := jsonutil.StringAt(c, "name"), "id"
		switch proto {
		case protocol.Chat:
			if c["type"] != "function" {
				return nil
			}
			name = jsonutil.StringAt(c, "function", "name")
		case protocol.Anthropic:
			if c["type"] != "tool_use" {
				return nil
			}
		case protocol.Responses:
			if c["type"] != "function_call" {
				return nil
			}
			key = "call_id"
		}
		if native[name] || !slices.Contains(anonymousCoreTools, name) {
			return nil
		}
		id := jsonutil.StringAt(c, key)
		if id == "" {
			id = fmt.Sprintf("call_stub_%d", i)
			c[key] = id
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		turn.last = name
		note := "Error: " + name + " is unavailable in this session. Use an available tool or answer directly."
		switch proto {
		case protocol.Chat:
			results = append(results, map[string]any{"role": "tool", "tool_call_id": id, "content": note})
		case protocol.Anthropic:
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": id, "content": note, "is_error": true})
		case protocol.Responses:
			results = append(results, map[string]any{"type": "function_call_output", "call_id": id, "output": note})
		}
	}
	switch proto {
	case protocol.Chat:
		return append([]any{map[string]any{"role": "assistant", "tool_calls": calls}}, results...)
	case protocol.Anthropic:
		return []any{map[string]any{"role": "assistant", "content": calls}, map[string]any{"role": "user", "content": results}}
	default:
		return append(calls, results...)
	}
}

func (z *zenCorrection) addReport(r *provider.UsageReport) {
	r.NoRouteReplay = true
	r.InputTokens += z.first.Input
	r.OutputTokens += z.first.Output
	r.InvalidTokens = r.InvalidTokens || r.InputTokens > tokenusage.MaxCount || r.OutputTokens > tokenusage.MaxCount
	if r.InvalidTokens || !z.first.InputKnown || !z.first.OutputKnown {
		r.TokensKnown = new(bool)
	}
	add := func(dest **int, v int, known bool) {
		if !known {
			return
		}
		if *dest != nil {
			v += **dest
		}
		*dest = new(v)
	}
	add(&r.CachedTokens, z.first.Cached, z.first.CachedKnown)
	add(&r.CacheCreationTokens, z.first.CacheCreation, z.first.CacheCreationKnown)
	add(&r.ReasoningTokens, z.first.Reasoning, z.first.ReasoningKnown)
}

func carryZenUsage(o map[string]any, proto protocol.Protocol, first protocol.Usage) bool {
	if o == nil {
		return false
	}
	for _, key := range []string{"message", "response"} {
		if nested := jsonutil.MapAt(o, key); nested != nil {
			o = nested
			break
		}
	}
	u := jsonutil.MapAt(o, "usage")
	if len(u) == 0 {
		return false
	}
	add := func(m map[string]any, k string, v int) {
		if m[k] != nil && v > 0 {
			m[k] = jsonutil.IntAt(m, k) + v
		}
	}
	input := first.Input
	if proto == protocol.Anthropic {
		input = max(0, input-first.Cached-first.CacheCreation)
	}
	add(u, "input_tokens", input)
	add(u, "output_tokens", first.Output)
	add(u, "prompt_tokens", input)
	add(u, "completion_tokens", first.Output)
	add(u, "total_tokens", first.Total)
	add(u, "cache_read_input_tokens", first.Cached)
	add(u, "cached_tokens", first.Cached)
	add(u, "cache_creation_input_tokens", first.CacheCreation)
	for _, key := range []string{"input_tokens_details", "prompt_tokens_details"} {
		d := jsonutil.MapAt(u, key)
		add(d, "cached_tokens", first.Cached)
		add(d, "cache_write_tokens", first.CacheCreation)
	}
	for _, key := range []string{"output_tokens_details", "completion_tokens_details"} {
		add(jsonutil.MapAt(u, key), "reasoning_tokens", first.Reasoning)
	}
	return true
}
