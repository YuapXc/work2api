package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"work2api/internal/streamwatch"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
)

func (rt *Runtime) doUpstream(ctx context.Context, route Route, bodies routeBody, ids RequestIDs) (*http.Response, Route, error) {
	resp, effectiveRoute, attempts, err := rt.doUpstreamTiers(ctx, route, bodies, ids, 0)
	if ids.correction != nil {
		ids.correction.attempts = attempts
	}
	if err != nil || resp == nil || resp.StatusCode != http.StatusBadRequest || rejectionConsumed(resp) || attempts >= rt.cfg.Retry.MaxAttempts {
		return resp, effectiveRoute, err
	}
	resp = bufferedErrorResponse(resp)
	errBody, readErr := readErrorBody(resp.Body, 1<<20)
	if readErr != nil || !isStaleReasoningReference(errBody) {
		return resp, effectiveRoute, nil
	}
	stripped, changed := recoverRouteBodies(effectiveRoute, bodies)
	if !changed {
		return resp, effectiveRoute, nil
	}
	rt.logger.Info("retrying upstream without stale reasoning references", "component", "opencode.upstream", "request_id", ids.Request, "model", route.ID, "tier", effectiveRoute.Tier)
	originalUID := ""
	if ids.AccountUID != nil {
		originalUID = *ids.AccountUID
	}
	retryResp, retryRoute, used, retryErr := rt.doUpstreamTiers(ctx, effectiveRoute, stripped, ids, attempts)
	if ids.correction != nil {
		ids.correction.attempts = used
	}
	if rejectionConsumed(retryResp) || errors.Is(retryErr, streamwatch.ErrResponseTooLarge) {
		_ = resp.Body.Close()
		return retryResp, retryRoute, retryErr
	}
	if retryErr != nil || retryResp == nil || retryResp.StatusCode/100 != 2 {
		if retryResp != nil {
			drainAndClose(retryResp.Body)
		}
		if ids.AccountUID != nil {
			*ids.AccountUID = originalUID
		}
		return resp, effectiveRoute, nil
	}
	_ = resp.Body.Close()
	return retryResp, retryRoute, nil
}

func isStaleReasoningReference(body []byte) bool {
	text := strings.ToLower(string(body))
	if !strings.Contains(text, "reasoning item") && !strings.Contains(text, "reasoning reference") {
		return false
	}
	for _, marker := range []string{"not found", "expir", "does not exist", "no longer"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func stripStaleReasoningBody(body []byte) ([]byte, bool) {
	var payload map[string]any
	if jsonutil.UnmarshalPayload(body, &payload) != nil {
		return body, false
	}
	changed := false
	if raw, ok := payload["input"].([]any); ok {
		kept := make([]any, 0, len(raw))
		for _, item := range raw {
			if m, ok := item.(map[string]any); ok && jsonutil.StringAt(m, "type") == "reasoning" {
				changed = true
				continue
			}
			kept = append(kept, item)
		}
		if changed {
			payload["input"] = kept
		}
	}
	if !changed {
		return body, false
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return encoded, true
}

func recoverRouteBodies(route Route, bodies routeBody) (routeBody, bool) {
	if route.Protocol != protocol.Responses {
		return bodies, false
	}
	original, err := bodies(route.Tier)
	if err != nil {
		return bodies, false
	}
	recovered, changed := stripStaleReasoningBody(original)
	if !changed {
		return bodies, false
	}
	cache := map[Tier][]byte{route.Tier: recovered}
	return func(tier Tier) ([]byte, error) {
		if body, ok := cache[tier]; ok {
			return body, nil
		}
		body, err := bodies(tier)
		if err != nil {
			return nil, err
		}
		if route.ProtocolFor(tier) == protocol.Responses {
			body, _ = stripStaleReasoningBody(body)
		}
		cache[tier] = body
		return body, nil
	}, true
}

func (rt *Runtime) doUpstreamTiers(ctx context.Context, route Route, bodies routeBody, ids RequestIDs, attemptOffset int) (*http.Response, Route, int, error) {
	if ids.AccountUID == nil {
		var uid string
		ids.AccountUID = &uid
	}
	if route.GoZenFree {
		resp, err, used := rt.doGoZenFree(ctx, route, bodies, ids, attemptOffset, "")
		return resp, route, attemptOffset + used, err
	}
	var lastResponse *http.Response
	var lastErr error
	effectiveRoute := route
	lastResponseUID := ""
	attempts := attemptOffset
	if route.Anonymous {
		lastErr = provider.CheckDispatch(ctx, provider.AccountRef{Provider: runtimeName, LocalID: "opencode:anonymous"}, runtimePrefix+route.ID)
	}
	if route.Anonymous && lastErr == nil {
		resp, err, used := rt.doAnonymousUpstream(ctx, route, bodies, ids, attemptOffset)
		attempts += used
		if err == nil && resp != nil && resp.StatusCode/100 == 2 || errors.Is(err, streamwatch.ErrResponseTooLarge) {
			return resp, route, attempts, err
		}
		lastResponse, lastErr = resp, err
		if err == nil && deterministicRequestRejection(resp) {
			return resp, route, attempts, nil
		}
		if resp != nil && ids.AccountUID != nil {
			lastResponseUID = *ids.AccountUID
		}
	}
	if ctx.Err() != nil {
		if lastResponse != nil {
			_ = lastResponse.Body.Close()
		}
		return nil, effectiveRoute, attempts, ctx.Err()
	}
	keyTiers := route.KeyTiers
	if !route.Anonymous && len(keyTiers) == 0 && (route.Tier == TierZen || route.Tier == TierGo) {
		keyTiers = []Tier{route.Tier}
	}
	for _, tier := range keyTiers {
		limit := rt.cfg.Retry.MaxAttempts
		if attemptOffset > 0 {
			limit -= attempts
			if limit <= 0 {
				break
			}
		}
		if lastResponse != nil {
			lastResponse = bufferedErrorResponse(lastResponse)
		}
		keyRoute := route
		keyRoute.Tier = tier
		keyRoute.Anonymous = false
		keyRoute.Protocol = route.ProtocolFor(tier)
		resp, err, used := rt.doKeyUpstream(ctx, keyRoute, bodies, ids, attempts, limit)
		attempts += used
		if ctx.Err() != nil {
			if lastResponse != nil {
				_ = lastResponse.Body.Close()
			}
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, keyRoute, attempts, ctx.Err()
		}
		if err == nil && resp != nil && (resp.StatusCode/100 == 2 || rejectionConsumed(resp)) || errors.Is(err, streamwatch.ErrResponseTooLarge) {
			if lastResponse != nil {
				_ = lastResponse.Body.Close()
			}
			return resp, keyRoute, attempts, err
		}
		if tier == TierGo && rt.goKeyCount() > 0 && attempts < rt.cfg.Retry.MaxAttempts && err == nil &&
			route.Protocols[TierZen] != "" && modelTierRejection(resp, TierGo, route.ID) {
			if free, ok := rt.catalog.goZenFreeRoute(route.ID); ok {
				originalUID := *ids.AccountUID
				zenResp, zenErr, used := rt.doGoZenFree(ctx, free, bodies, ids, attempts, originalUID)
				if lastResponse != nil {
					_ = lastResponse.Body.Close()
				}
				if ctx.Err() != nil {
					if zenResp != nil {
						_ = zenResp.Body.Close()
					}
					_ = resp.Body.Close()
					return nil, free, attempts + used, ctx.Err()
				}
				if zenResp != nil && zenErr == nil {
					_ = resp.Body.Close()
					return zenResp, free, attempts + used, nil
				}
				if errors.Is(zenErr, streamwatch.ErrResponseTooLarge) {
					_ = resp.Body.Close()
					return nil, free, attempts + used, zenErr
				}
				if zenResp != nil {
					_ = zenResp.Body.Close()
				}
				*ids.AccountUID = originalUID
				return resp, keyRoute, attempts + used, nil
			}
		}
		if err == nil && deterministicRequestRejection(resp) {
			if lastResponse != nil {
				_ = lastResponse.Body.Close()
			}
			return resp, keyRoute, attempts, nil
		}
		if resp != nil {
			if lastResponse != nil {
				_ = lastResponse.Body.Close()
			}
			lastResponse, effectiveRoute = resp, keyRoute
			if ids.AccountUID != nil {
				lastResponseUID = *ids.AccountUID
			}
		}
		lastErr = err
	}
	if lastResponse != nil {
		if ids.AccountUID != nil {
			*ids.AccountUID = lastResponseUID
		}
		return lastResponse, effectiveRoute, attempts, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no usable upstream route")
	}
	return nil, effectiveRoute, attempts, lastErr
}

// Preserve a real rejection while trying a different tier. A subsequent
// connection failure must not hide its status, Retry-After or provider body.
// Only error bodies are buffered; successful generation stays streaming.
type bufferedErrorBody struct {
	*bytes.Buffer
	consumed bool
}

func bufferedRejection(data []byte) *bufferedErrorBody {
	body := &bufferedErrorBody{Buffer: bytes.NewBuffer(data)}
	if bytes.Contains(data, []byte(`"usage"`)) {
		var value map[string]any
		if json.Unmarshal(data, &value) == nil {
			u, _ := protocol.ResponseUsageFromMap(protocol.Chat, value)
			body.consumed = u.Consumed()
			if !body.consumed {
				u, _ = protocol.ResponseUsageFromMap(protocol.Anthropic, value)
				body.consumed = u.Consumed()
			}
		}
	}
	return body
}

func rejectionConsumed(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	b, ok := resp.Body.(*bufferedErrorBody)
	return ok && b.consumed
}

func (*bufferedErrorBody) Close() error { return nil }

func readErrorBody(body io.Reader, limit int) ([]byte, error) {
	if buffered, ok := body.(*bufferedErrorBody); ok {
		return buffered.Bytes()[:min(buffered.Len(), limit)], nil
	}
	return io.ReadAll(io.LimitReader(body, int64(limit)))
}

func bufferedErrorResponse(resp *http.Response) *http.Response {
	if resp != nil {
		if _, ok := resp.Body.(*bufferedErrorBody); ok {
			return resp
		}
	}
	if resp == nil || resp.Body == nil {
		return resp
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	copy := *resp
	copy.Header = resp.Header.Clone()
	copy.Body = bufferedRejection(body)
	copy.ContentLength = int64(len(body))
	copy.Header.Del("Content-Length")
	return &copy
}

// doAnonymousUpstream tries every currently available proxy at most once via
// the shared "public" credential lane.
func (rt *Runtime) doAnonymousUpstream(ctx context.Context, route Route, bodies routeBody, ids RequestIDs, attemptOffset int) (response *http.Response, resultErr error, used int) {
	var lastResponse *http.Response
	lastUID := ""
	defer func() {
		if lastResponse != nil && lastResponse != response {
			_ = lastResponse.Body.Close()
		}
		if response != nil && response == lastResponse && ids.AccountUID != nil {
			*ids.AccountUID = lastUID
		}
	}()
	var lastErr error
	cursor := rt.anonymous.CursorFor(ids.Session)
	base := rt.anonymousBase()
	limit := rt.anonymous.Len()
	if attemptOffset > 0 {
		limit = min(limit, rt.cfg.Retry.MaxAttempts-attemptOffset)
	}
	attempts := 0
	body, err := bodies(TierZen)
	if err != nil {
		return nil, err, 0
	}
	if len(body) == 0 {
		return nil, errors.New("no prepared Zen request body"), 0
	}
	for attempts < limit {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		node := cursor.Next()
		if node == nil {
			break
		}
		attempts++
		if lastResponse != nil {
			lastResponse = bufferedErrorResponse(lastResponse)
		}
		attemptBody := body
		if route.Protocol == protocol.Responses {
			var err error
			attemptBody, err = provider.PrepareDispatchBody(ctx, provider.AccountRef{Provider: runtimeName, LocalID: "opencode:anonymous"}, runtimePrefix+route.ID, body)
			if err != nil {
				return nil, err, attempts
			}
		}
		req, err := newUpstreamRequest(ctx, base, route.Protocol, attemptBody, ids, anonymousZenKey)
		if err != nil {
			return nil, err, attempts
		}
		if err := provider.CheckDispatch(ctx, provider.AccountRef{Provider: runtimeName, LocalID: "opencode:anonymous"}, runtimePrefix+route.ID); err != nil {
			return nil, err, attempts
		}
		streamwatch.StartAttempt(ctx)
		if ids.AccountUID != nil {
			*ids.AccountUID = "opencode:anonymous"
		}
		resp, err := rt.relayAttempt(node.proxy.client, req, route.Protocol, route.ID, attemptBody, &attempts, rt.cfg.Retry.MaxAttempts-attemptOffset, func() error {
			return provider.CheckDispatch(ctx, provider.AccountRef{Provider: runtimeName, LocalID: "opencode:anonymous"}, runtimePrefix+route.ID)
		}, false)
		if ids.correction != nil && err == nil && resp != nil && resp.StatusCode/100 == 2 {
			ids.correction.client, ids.correction.req = node.proxy.client, req
		}
		err = classifyProxyRoute(node.proxy, err)
		var denied *dispatchRecheckError
		if errors.As(err, &denied) {
			return nil, denied.error, attempts
		}
		attemptStatus := 0
		if resp != nil {
			attemptStatus = resp.StatusCode
		}
		streamwatch.AttemptResult(req.Context(), attemptStatus)
		if errors.Is(err, streamwatch.ErrResponseTooLarge) || rejectionConsumed(resp) {
			return resp, err, attempts
		}
		if resp != nil {
			if lastResponse != nil && lastResponse != resp {
				_ = lastResponse.Body.Close()
			}
			lastResponse = resp
			if ids.AccountUID != nil {
				lastUID = *ids.AccountUID
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err(), attempts
		}
		if err == nil && modelTierRejection(resp, TierZen, route.ID) {
			rt.catalog.rejectModel(route.ID, TierZen, anonymousModelScope)
			return resp, nil, attempts
		}
		if err == nil && deterministicRequestRejection(resp) {
			// A malformed/oversized request says nothing about this exit's health.
			return resp, nil, attempts
		}
		rt.observeAnonymousResult(ctx, node, base, resp, err)
		if err == nil && resp.StatusCode/100 == 2 {
			return resp, nil, attempts
		}
		lastErr = err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err(), attempts
	}
	if lastResponse != nil {
		return lastResponse, nil, attempts
	}
	if lastErr == nil {
		if !rt.transports.hasHealthy() {
			lastErr = errProxyUnavailable
		} else {
			lastErr = errors.New("no healthy anonymous proxies available")
		}
	}
	return nil, lastErr, attempts
}

const anonymousZenKey = "public"

// anonymousCoreTools are the tool names the free tier expects on an
// agent-shaped request. Requests without them are rejected with 403.
var anonymousCoreTools = []string{"shell", "read"}

// shapeFreePayload prepares the agent request before serialization.
func shapeFreePayload(payload map[string]any, proto protocol.Protocol) {
	if proto == protocol.SystemOne {
		return
	}
	payload["stream"] = true
	ensureAnonymousChatUsage(payload, proto)
	ensureAnonymousTools(payload, proto)
}

func ensureAnonymousChatUsage(payload map[string]any, proto protocol.Protocol) bool {
	if proto != protocol.Chat {
		return false
	}
	options, ok := payload["stream_options"].(map[string]any)
	if !ok {
		payload["stream_options"] = map[string]any{"include_usage": true}
		return true
	}
	includeUsage, ok := options["include_usage"].(bool)
	if ok && includeUsage {
		return false
	}
	options["include_usage"] = true
	return true
}

func ensureAnonymousTools(payload map[string]any, proto protocol.Protocol) bool {
	raw, exists := payload["tools"]
	if !exists {
		payload["tools"] = anonymousToolset(proto, nil)
		return true
	}
	items, ok := raw.([]any)
	if !ok {
		return false
	}
	present := make(map[string]bool, len(items))
	for _, item := range items {
		if name := anonymousToolName(proto, item); name != "" {
			present[name] = true
		}
	}
	missing := make([]string, 0, len(anonymousCoreTools))
	for _, name := range anonymousCoreTools {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return false
	}
	payload["tools"] = append(items, anonymousToolset(proto, missing)...)
	return true
}

func anonymousToolName(proto protocol.Protocol, item any) string {
	entry, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	if proto == protocol.Chat {
		return jsonutil.StringAt(entry, "function", "name")
	}
	return jsonutil.StringAt(entry, "name")
}

func anonymousToolset(proto protocol.Protocol, names []string) []any {
	if names == nil {
		names = anonymousCoreTools
	}
	tools := make([]any, 0, len(names))
	for _, name := range names {
		tools = append(tools, anonymousTool(proto, name))
	}
	return tools
}

func anonymousTool(proto protocol.Protocol, name string) map[string]any {
	definition, known := officialTools[name]
	if !known {
		return nil
	}
	description, parameters := definition.Description, definition.Parameters
	switch proto {
	case protocol.Chat:
		return map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": description,
				"parameters":  parameters,
			},
		}
	case protocol.Anthropic:
		return map[string]any{
			"name":         name,
			"description":  description,
			"input_schema": parameters,
		}
	default:
		return map[string]any{
			"type":        "function",
			"name":        name,
			"description": description,
			"parameters":  parameters,
		}
	}
}

func (rt *Runtime) doKeyUpstream(ctx context.Context, route Route, bodies routeBody, ids RequestIDs, attemptOffset, limit int) (response *http.Response, resultErr error, used int) {
	if active, _ := rt.subscriptionSnapshot(); route.Tier == TierGo && active {
		return rt.doSubscriptionUpstream(ctx, route, bodies, ids, attemptOffset)
	}
	var lastResponse *http.Response
	lastUID := ""
	defer func() {
		if lastResponse != nil && lastResponse != response {
			_ = lastResponse.Body.Close()
		}
		if response != nil && response == lastResponse && ids.AccountUID != nil {
			*ids.AccountUID = lastUID
		}
	}()
	var lastErr error
	nodes := rt.zenNodes
	baseURL := rt.cfg.Upstream.Zen
	if route.Tier == TierGo {
		nodes = rt.goNodes
		baseURL = rt.cfg.Upstream.Go
	}
	cursor := nodes.CursorFor(ids.Session)
	if nodes.Len() == 0 {
		return nil, fmt.Errorf("no %s nodes configured", route.Tier), 0
	}
	attempts := 0
	var body []byte
	visited := 0
	for attempts < limit && visited < nodes.Len()*limit {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		node := cursor.Next()
		if node == nil {
			break
		}
		visited++
		uid := PortalKeyUID(node.key)
		if !rt.keySupportsModel(uid, route.ID) {
			continue
		}
		call := provider.CurrentInvocation(ctx)
		if call.Caller.UserID > 0 && !call.Caller.AccountScope[uid] {
			continue
		}
		if body == nil {
			var err error
			body, err = bodies(route.Tier)
			if err != nil {
				return nil, err, attempts
			}
			if len(body) == 0 {
				return nil, fmt.Errorf("no prepared %s request body", route.Tier), attempts
			}
		}
		if err := provider.CheckDispatch(ctx, provider.AccountRef{Provider: runtimeName, LocalID: uid}, runtimePrefix+route.ID); err != nil {
			return nil, err, attempts
		}
		if lastResponse != nil {
			lastResponse = bufferedErrorResponse(lastResponse)
		}
		attempts++
		attemptBody := body
		if route.Protocol == protocol.Responses {
			var err error
			attemptBody, err = provider.PrepareDispatchBody(ctx, provider.AccountRef{Provider: runtimeName, LocalID: uid}, runtimePrefix+route.ID, body)
			if err != nil {
				return nil, err, attempts
			}
		}
		req, err := newUpstreamRequest(ctx, baseURL, route.Protocol, attemptBody, ids, node.key)
		if err != nil {
			return nil, err, attempts
		}
		proxy := nodes.Proxy(node)
		if proxy == nil {
			lastErr = errors.New("upstream key has no proxy binding")
			break
		}
		streamwatch.StartAttempt(ctx)
		if ids.AccountUID != nil {
			*ids.AccountUID = uid
		}
		resp, err := rt.relayAttempt(proxy.client, req, route.Protocol, route.ID, attemptBody, &attempts, rt.cfg.Retry.MaxAttempts-attemptOffset, func() error {
			return provider.CheckDispatch(ctx, provider.AccountRef{Provider: runtimeName, LocalID: uid}, runtimePrefix+route.ID)
		}, false)
		if ids.correction != nil && err == nil && resp != nil && resp.StatusCode/100 == 2 {
			ids.correction.client, ids.correction.req = proxy.client, req
		}
		err = classifyProxyRoute(proxy, err)
		var denied *dispatchRecheckError
		if errors.As(err, &denied) {
			return nil, denied.error, attempts
		}
		attemptStatus := 0
		if resp != nil {
			attemptStatus = resp.StatusCode
		}
		streamwatch.AttemptResult(req.Context(), attemptStatus)
		if errors.Is(err, streamwatch.ErrResponseTooLarge) || rejectionConsumed(resp) {
			return resp, err, attempts
		}
		if resp != nil {
			if lastResponse != nil && lastResponse != resp {
				_ = lastResponse.Body.Close()
			}
			lastResponse = resp
			if ids.AccountUID != nil {
				lastUID = *ids.AccountUID
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err(), attempts
		}
		if err == nil && modelTierRejection(resp, route.Tier, route.ID) {
			rt.catalog.rejectModel(route.ID, route.Tier, "")
			return resp, nil, attempts
		}
		rt.observeKeyResult(ctx, nodes, node, proxy, baseURL, resp, err)
		if err == nil && resp.StatusCode/100 == 2 {
			return resp, nil, attempts
		}
		if isNonRetryableClientResponse(resp, err) {
			return resp, nil, attempts
		}
		lastErr = err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err(), attempts
	}
	if lastResponse != nil {
		return lastResponse, nil, attempts
	}
	if lastErr == nil && provider.CurrentInvocation(ctx).Caller.UserID > 0 {
		lastErr = provider.NewAPIError(403, "没有符合当前模型权限的账号", "account_not_allowed")
	}
	return nil, lastErr, attempts
}

func (rt *Runtime) observeKeyResult(ctx context.Context, nodes *nodePool, node *upstreamNode, proxy *proxyTransport, base string, resp *http.Response, err error) {
	if resp != nil && resp.Request != nil && resp.Request.Context().Value(emptyReplyContextKey{}) == true {
		return
	}
	status := upstreamStatus(resp)
	proxyFailed := rt.syncProxyResult(ctx, proxy, base, status, err)
	if err == nil && status/100 == 2 || isNonRetryableClientResponse(resp, err) {
		nodes.MarkSuccess(node)
		return
	}
	if !proxyFailed || nodes.Proxy(node) == proxy {
		nodes.MarkFailure(node, resp, err)
	}
}

func (rt *Runtime) observeAnonymousResult(ctx context.Context, node *anonymousNode, base string, resp *http.Response, err error) {
	if resp != nil && resp.Request != nil && resp.Request.Context().Value(emptyReplyContextKey{}) == true {
		return
	}
	status := upstreamStatus(resp)
	rt.syncProxyResult(ctx, node.proxy, base, status, err)
	if err == nil && status/100 == 2 {
		rt.anonymous.MarkSuccess(node)
	} else {
		rt.anonymous.MarkFailure(node, resp, err)
	}
}

func upstreamStatus(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func newUpstreamRequest(ctx context.Context, baseURL string, proto protocol.Protocol, body []byte, ids RequestIDs, key string) (*http.Request, error) {
	endpoint := strings.TrimRight(baseURL, "/") + protocol.Path(proto)
	base := strings.TrimRight(baseURL, "/")
	if proto == protocol.SystemOne {
		switch base {
		case "https://opencode.ai/inference", "https://opencode.ai/zen", "https://opencode.ai/zen/go", "https://opencode.ai/inference/systemone", "https://opencode.ai/inference/systemone/v1":
			endpoint = "https://opencode.ai/inference/systemone/v1/systemone"
		}
	} else if base == zenInferenceBase {
		family := "openai"
		if proto == protocol.Anthropic {
			family = "anthropic"
		}
		endpoint = base + "/" + family + protocol.Path(proto)
	}
	// The 2.x inference Messages endpoint uses the official client's beta
	// query flag. Keep legacy Zen and custom endpoints unchanged.
	if proto == protocol.Anthropic && strings.TrimRight(baseURL, "/") == "https://opencode.ai/inference" {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return nil, err
		}
		query := parsed.Query()
		query.Set("beta", "true")
		parsed.RawQuery = query.Encode()
		endpoint = parsed.String()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("x-opencode-client", "cli")
	req.Header.Set("x-opencode-session", ids.Session)
	req.Header.Set("x-opencode-session-id", firstNonEmpty(ids.ChildSession, ids.Session))
	req.Header.Set("x-session-affinity", ids.Session)
	req.Header.Set("X-Session-Id", ids.Session)
	sum := sha256.Sum256([]byte(ids.Project))
	req.Header.Set("x-opencode-project", hex.EncodeToString(sum[:20]))
	if ids.ParentSession != "" {
		req.Header.Set("x-parent-session-id", ids.ParentSession)
	}
	if proto == protocol.Anthropic {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14")
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return req, nil
}

func isNonRetryableClientResponse(resp *http.Response, err error) bool {
	return err == nil && resp != nil && resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests
}

func modelTierRejection(resp *http.Response, tier Tier, model string) bool {
	if resp == nil || resp.Body == nil || (resp.StatusCode != http.StatusGone && (tier != TierGo || resp.StatusCode != http.StatusBadRequest)) {
		return false
	}
	var envelope map[string]any
	if !readRejectionPrefix(resp, &envelope) {
		return false
	}
	message, _ := envelope["error"].(string)
	if inner, ok := envelope["error"].(map[string]any); ok {
		envelope = inner
	}
	message = strings.ToLower(strings.TrimSpace(jsonutil.FirstString(jsonutil.StringAt(envelope, "message"), jsonutil.StringAt(envelope, "msg"), message)))
	name, rest, ok := strings.Cut(strings.TrimPrefix(message, "model "), " ")
	if !strings.HasPrefix(message, "model ") || !ok || strings.Trim(name, "\"'`") != strings.ToLower(model) {
		return false
	}
	if resp.StatusCode == http.StatusGone {
		return strings.HasPrefix(rest, "has been deprecated") || strings.HasPrefix(rest, "has been retired")
	}
	for _, prefix := range []string{"isn't included in opencode", "isn’t included in opencode", "is not included in opencode"} {
		if tail, ok := strings.CutPrefix(rest, prefix); ok {
			tail = strings.TrimPrefix(tail, " go")
			return tail == "" || strings.ContainsRune(".,:!;", rune(tail[0]))
		}
	}
	return false
}

// Only explicit payload/context errors stop cross-tier fallback. In particular,
// unknown 400s and model/tool availability can differ between tiers. Inspect a
// bounded error prefix and replay it exactly; successful SSE is never buffered.
func deterministicRequestRejection(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if rejectionConsumed(resp) {
		return true
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	if (resp.StatusCode != 400 && resp.StatusCode != 422) || resp.Body == nil {
		return false
	}
	var envelope map[string]any
	if !readRejectionPrefix(resp, &envelope) {
		return false
	}
	if inner, ok := envelope["error"].(map[string]any); ok {
		envelope = inner
	}
	for _, field := range []string{"code", "type"} {
		value, _ := envelope[field].(string)
		switch strings.ToLower(value) {
		case "context_length_exceeded", "string_above_max_length", "invalid_json":
			return true
		}
	}
	for _, field := range []string{"message", "msg"} {
		value, _ := envelope[field].(string)
		value = strings.ToLower(value)
		if strings.Contains(value, ".call_id") && protocol.RelayedCallIDRefusal(value) {
			return true
		}
		for _, marker := range []string{"maximum context length", "context length exceeded", "prompt is too long", "request body too large", "invalid json", "malformed json"} {
			if strings.Contains(value, marker) {
				return true
			}
		}
	}
	return false
}

func readRejectionPrefix(resp *http.Response, envelope *map[string]any) bool {
	const limit = 16 << 10
	if body, ok := resp.Body.(*bufferedErrorBody); ok {
		return json.Unmarshal(body.Bytes()[:min(body.Len(), limit)], envelope) == nil
	}
	original := resp.Body
	prefix, err := io.ReadAll(io.LimitReader(original, limit))
	resp.Body = &replayedErrorBody{Reader: io.MultiReader(bytes.NewReader(prefix), original), Closer: original}
	return err == nil && json.Unmarshal(prefix, envelope) == nil
}

type replayedErrorBody struct {
	io.Reader
	io.Closer
}

func (rt *Runtime) anonymousBase() string {
	if rt.cfg.Upstream.Anonymous != "" {
		return rt.cfg.Upstream.Anonymous
	}
	if strings.TrimRight(rt.cfg.Upstream.Zen, "/") == "https://opencode.ai/zen" {
		return "https://opencode.ai/inference"
	}
	return rt.cfg.Upstream.Zen
}
