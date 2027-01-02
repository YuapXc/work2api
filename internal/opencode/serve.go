package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

func externalProtocol(p provider.Protocol) protocol.Protocol {
	switch p {
	case provider.ProtocolAnthropic:
		return protocol.Anthropic
	case provider.ProtocolSystemOne:
		return protocol.SystemOne
	case provider.ProtocolResponses:
		return protocol.Responses
	default:
		return protocol.Chat
	}
}

func (rt *Runtime) reasoningClaim(req provider.ServeRequest, route Route, model, account string) func(protocol.Usage) {
	if req.Protocol != provider.ProtocolResponses || !(strings.Contains(strings.ToLower(req.Headers.Get("User-Agent")), "codex") || strings.Contains(strings.ToLower(req.Headers.Get("Originator")), "codex")) {
		return nil
	}
	thread := jsonutil.FirstString(provider.BoundedSessionID(req.Headers.Get("Thread-Id")), provider.BoundedSessionID(req.Headers.Get("X-Client-Request-Id")), provider.HeaderSessionID(req.Headers))
	if thread == "" || account == "" {
		return nil
	}
	key := provider.ScopedSessionID(req.Caller, req.Headers, "opencode/"+string(route.Tier)+"/"+account, model, thread)
	rt.reasoningMu.Lock()
	_, all := rt.reasoningAll[key]
	rt.reasoningMu.Unlock()
	if all && route.Protocol == protocol.Responses {
		req.Writer.Header().Set("X-Reasoning-Included", "true")
	}
	return func(usage protocol.Usage) {
		if route.Protocol != protocol.Responses {
			usage.ReasoningContext = "current_turn"
		}
		if usage.ReasoningContext == "" || usage.FinishReason == "error" || usage.FinishReason == "" {
			return
		}
		rt.reasoningMu.Lock()
		defer rt.reasoningMu.Unlock()
		if usage.ReasoningContext != "all_turns" {
			delete(rt.reasoningAll, key)
			return
		}
		if rt.reasoningAll == nil {
			rt.reasoningAll = make(map[string]time.Time)
		}
		if _, exists := rt.reasoningAll[key]; !exists && len(rt.reasoningAll) >= 512 {
			oldest := ""
			for id, seen := range rt.reasoningAll {
				if oldest == "" || seen.Before(rt.reasoningAll[oldest]) {
					oldest = id
				}
			}
			delete(rt.reasoningAll, oldest)
		}
		rt.reasoningAll[key] = time.Now()
	}
}

func (rt *Runtime) Serve(ctx context.Context, req provider.ServeRequest) (result provider.UsageReport, serveErr error) {
	if !rt.Ready() {
		return provider.UsageReport{}, errors.New("opencode 未配置")
	}
	external := externalProtocol(req.Protocol)
	w := req.Writer
	payload := req.Payload
	if payload == nil {
		payload = map[string]any{}
	}

	rawModel := jsonutil.StringAt(payload, "model")
	model := strings.TrimPrefix(rawModel, runtimePrefix)
	if model == "" {
		protocol.WriteError(w, external, http.StatusBadRequest, "model is required", "invalid_request_error", "model")
		return provider.UsageReport{Status: "error", Error: "model is required"}, nil
	}
	// Route and catalog lookups use the bare (un-namespaced) id, and the
	// upstream body must carry it too.
	payload["model"] = model

	_, subscription := rt.subscriptionSnapshot()
	subscriptionModel := false
	if subscription != nil {
		_, subscriptionModel = subscription.Routes[model]
	}
	route, err := rt.resolveRoute(model, req.Caller)
	if !route.GoZenFree && !rt.catalog.Supported(model) && !subscriptionModel {
		if rt.catalog.Retired(model) {
			msg := fmt.Sprintf("model %q is retired or unavailable in the upstream catalog", model)
			protocol.WriteError(w, external, http.StatusGone, msg, "model_not_found", "model")
			return provider.UsageReport{Status: "error", Error: msg}, nil
		}
		msg := "the model is unavailable or uses an upstream protocol that opencode does not expose"
		protocol.WriteError(w, external, http.StatusBadRequest, msg, "invalid_request_error", "model")
		return provider.UsageReport{Status: "error", Error: msg}, nil
	}
	if err != nil {
		var apiErr *provider.APIError
		if errors.As(err, &apiErr) {
			fault, _ := apiErr.Body["error"].(map[string]any)
			protocol.WriteError(w, external, apiErr.Status, jsonutil.StringAt(fault, "message"), jsonutil.StringAt(fault, "type"), "model")
			return provider.UsageReport{Status: "error", Error: jsonutil.StringAt(fault, "message")}, nil
		}
		protocol.WriteError(w, external, http.StatusBadRequest, err.Error(), "invalid_request_error", "model")
		return provider.UsageReport{Status: "error", Error: err.Error()}, nil
	}

	if external == protocol.SystemOne && route.Protocol != protocol.SystemOne {
		msg := "该模型不使用 SystemOne 决策协议"
		protocol.WriteError(w, external, http.StatusBadRequest, msg, "invalid_request_error", "model")
		return provider.UsageReport{Status: "error", Error: msg}, nil
	}
	stream := jsonutil.BoolAt(payload, "stream")
	if stream {
		ctx = context.WithValue(ctx, clientStreamKey{}, true)
	}
	ids := deriveCallerRequestIDs(req)
	accountUID := ""
	ids.AccountUID = &accountUID
	defer func() { result.AccountUID = accountUID }()

	// System One decision payloads share no shape with the message bridge, so
	// they are relayed verbatim to every tier.
	if route.Protocol == protocol.SystemOne {
		return rt.serveSystemOne(ctx, w, external, payload, route, ids)
	}

	free := rt.catalog.IsFreeModel(model) && !(subscriptionModel && route.Tier == TierGo)
	compatibilityTools := route.Anonymous || free
	var native map[string]bool
	if route.GoZenFree || route.Anonymous && strings.TrimRight(rt.anonymousBase(), "/") == zenInferenceBase {
		native = nativeZenTools(payload, external)
	}
	payload, toolNames := aliasClientTools(payload, external, route.Anonymous, compatibilityTools, native)
	payload = describeClientTools(payload, external, toolNames, compatibilityTools)
	var aliasWriter *toolAliasWriter
	var heard func(protocol.Usage)
	var usage protocol.Usage
	defer func() {
		if heard != nil && serveErr == nil && result.Status == "ok" && ctx.Err() == nil {
			heard(usage)
		}
	}()
	if len(toolNames) > 0 || compatibilityTools {
		blocked := map[string]bool{}
		for _, original := range toolNames {
			blocked[original] = true
		}
		if compatibilityTools {
			for _, name := range anonymousCoreTools {
				if !native[name] {
					blocked[name] = true
				}
			}
		}
		aliasWriter = &toolAliasWriter{ResponseWriter: w, names: toolNames, blocked: blocked}
		w = aliasWriter
		defer func() {
			if err := aliasWriter.Finish(); err != nil && result.Error == "" {
				result.Status = "error"
				result.Error = err.Error()
				serveErr = err
			}
		}()
	}
	bodies, bodyLimits, err := rt.prepareRouteBodiesWithLimits(external, route, payload, free, req.InputNormalized)
	if err != nil {
		protocol.WriteError(w, external, http.StatusBadRequest, err.Error(), "invalid_request_error", "")
		return provider.UsageReport{Status: "error", Error: err.Error()}, nil
	}

	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(rt.cfg.Retry.TimeoutSeconds)*time.Second)
	defer cancel()
	if compatibilityTools && rt.cfg.Retry.MaxAttempts > 1 && rt.ZenCorrectionEnabled != nil && rt.ZenCorrectionEnabled() {
		ids.correction = &zenCorrection{native: native}
	}
	resp, upstreamRoute, err := rt.doUpstream(requestCtx, route, bodies, ids)
	if z := ids.correction; z != nil && err == nil && resp != nil && resp.StatusCode/100 == 2 && upstreamRoute.Tier == TierZen && z.attempts < rt.cfg.Retry.MaxAttempts {
		resp, err = rt.correctZen(requestCtx, resp, upstreamRoute, accountUID, z)
		if z.continued {
			defer func() { z.addReport(&result) }()
			aliasWriter.ResponseWriter = &toolAliasWriter{ResponseWriter: aliasWriter.ResponseWriter, prior: &z.first, external: external}
		}
	}
	// No further correction can be sent. Don't keep GetBody (and the
	// encoded conversation it closes over) alive while the reply streams.
	if z := ids.correction; z != nil {
		z.req = nil
	}
	if err != nil {
		if errors.Is(err, streamwatch.ErrResponseTooLarge) {
			return responseTooLarge(w, external, ids.Request, provider.UsageReport{}), err
		}
		rt.logger.Warn("all upstream attempts failed", "component", "opencode.upstream", "request_id", ids.Request, "model", model, "error", err)

		if protocol.ClientCanceled(ctx, err) {
			w.WriteHeader(499)
			return provider.UsageReport{Status: "incomplete", Error: "client canceled"}, nil
		}
		if errors.Is(err, errProxyUnavailable) {
			protocol.WriteError(w, external, http.StatusServiceUnavailable, "configured proxy route unavailable", "proxy_error", ids.Request)
			return provider.UsageReport{Status: "error", Error: "proxy route unavailable"}, nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			protocol.WriteError(w, external, http.StatusGatewayTimeout, "upstream request timed out", "upstream_timeout", ids.Request)
			return provider.UsageReport{Status: "error", Error: "upstream timeout"}, nil
		}
		var api *provider.APIError
		if errors.As(err, &api) {
			protocol.WriteError(w, external, api.Status, "当前模型或账号权限已改变，请重新发起请求", "account_not_allowed", ids.Request)
			return provider.UsageReport{Status: "error", Error: api.Error()}, api
		}
		protocol.WriteError(w, external, http.StatusBadGateway, "all upstream attempts failed", "upstream_error", ids.Request)
		return provider.UsageReport{Status: "error", Error: "upstream error"}, nil
	}
	defer resp.Body.Close()
	defer func() { result.EffectiveLimits = bodyLimits[upstreamRoute.Tier] }()

	w.Header().Set("x-request-id", ids.Request)
	if resp.StatusCode/100 != 2 {
		return copyErrorResponse(w, external, upstreamRoute.Protocol, resp, ids.Request), nil
	}
	if z := ids.correction; z != nil && z.repeated != nil {
		note := "(This session doesn't have the tool " + z.repeated.last + ".)"
		usage = z.repeated.usage
		usage.FinishReason = "stop"
		report := usageReport(usage, usage.InputKnown && usage.OutputKnown)
		if err := protocol.WriteTextReply(w, external, model, note, usage, stream); err != nil {
			report.Status, report.Error = "error", err.Error()
			return report, err
		}
		return report, nil
	}
	heard = rt.reasoningClaim(req, upstreamRoute, model, accountUID)

	if stream {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		// 看门狗：空闲 180s / 总时长 30min，防上游建流后挂住（三通道同款）。
		watch := streamwatch.NewWatch(resp.Body, ctx, 0, 0)
		defer watch.Close()
		var known bool
		if external == protocol.Chat && upstreamRoute.Protocol == protocol.Chat && aliasWriter != nil {
			w.Header().Del("Content-Length")
			usage, known, err = protocol.ForwardChatStreamWithRewrite(ctx, aliasWriter.ResponseWriter, watch.Reader(resp.Body), model, func(event map[string]any) (bool, error) {
				changed := aliasWriter.rewriteObject(event)
				return changed, aliasWriter.failure
			})
		} else if external == upstreamRoute.Protocol {
			usage, known, err = protocol.ForwardStream(ctx, w, watch.Reader(resp.Body), upstreamRoute.Protocol, model)
		} else if upstreamRoute.Protocol == protocol.Chat && aliasWriter != nil {
			usage, known, err = protocol.TranscodeStreamWithRewrite(ctx, aliasWriter.ResponseWriter, watch.Reader(resp.Body), protocol.Chat, external, model, aliasWriter.rewriteEvent)
		} else {
			usage, known, err = protocol.TranscodeStream(ctx, w, watch.Reader(resp.Body), upstreamRoute.Protocol, external, model)
		}
		report := usageReport(usage, known)
		if protocol.ClientCanceled(ctx, err) {
			report.Status, report.Error = "incomplete", "client canceled"
		}
		if err != nil && !protocol.ClientCanceled(ctx, err) {
			rt.logger.Warn("downstream stream ended with an error", "component", "opencode.stream", "request_id", ids.Request, "model", model, "error", err)
			report.Status = "error"
			report.Error = err.Error()
		}
		return report, nil
	}

	var responseBody []byte
	var known bool
	responseProtocol := upstreamRoute.Protocol
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") ||
		(upstreamRoute.Anonymous || free) && !strings.Contains(contentType, "json") {
		watch := streamwatch.NewWatch(resp.Body, ctx, 0, 0)
		defer watch.Close()
		if upstreamRoute.Protocol == protocol.Chat {
			var rewrite func(map[string]any) error
			if aliasWriter != nil {
				rewrite = aliasWriter.rewriteEvent
				w = aliasWriter.ResponseWriter
			}
			responseBody, usage, known, err = protocol.CollapseChatStreamAs(ctx, watch.Reader(resp.Body), external, model, rewrite)
			responseProtocol = external
		} else {
			responseBody, usage, known, err = protocol.CollapseStreamWithUsageContext(ctx, watch.Reader(resp.Body), upstreamRoute.Protocol, model)
		}
		if err != nil {
			rt.logger.Warn("stream collapse failed", "component", "opencode.conversion", "request_id", ids.Request, "model", model, "error", err)
			if errors.Is(err, streamwatch.ErrResponseTooLarge) {
				return responseTooLarge(w, external, ids.Request, usageReport(usage, known)), nil
			}
			if errors.Is(err, protocol.ErrToolArgumentsLoop) {
				protocol.WriteError(w, external, http.StatusBadGateway, err.Error(), "reply_loop", ids.Request)
				report := usageReport(usage, known)
				report.Status, report.Error = "error", err.Error()
				return report, nil
			}
			protocol.WriteError(w, external, http.StatusBadGateway, "unsupported upstream response", "upstream_error", ids.Request)
			report := usageReport(usage, known)
			report.Status, report.Error = "error", "collapse failed"
			return report, nil
		}
	} else {
		responseBody, err = streamwatch.ReadBody(ctx, resp.Body, 0)
		if err != nil {
			if errors.Is(err, streamwatch.ErrResponseTooLarge) {
				return responseTooLarge(w, external, ids.Request, provider.UsageReport{}), nil
			}
			protocol.WriteError(w, external, http.StatusBadGateway, "failed to read upstream response", "upstream_error", ids.Request)
			return provider.UsageReport{Status: "error", Error: "read upstream failed"}, nil
		}
		usage, known = protocol.ResponseUsage(upstreamRoute.Protocol, responseBody)
		if !known && resp.Request != nil && resp.Request.Context().Value(mislabeledJSONKey{}) == true && !json.Valid(responseBody) {
			protocol.WriteError(w, external, http.StatusBadGateway, "unsupported upstream response", "upstream_error", ids.Request)
			return provider.UsageReport{Status: "error", Error: "invalid upstream JSON"}, nil
		}
	}
	if external != responseProtocol {
		responseBody, err = protocol.ConvertResponse(responseProtocol, external, responseBody)
		if err != nil {
			rt.logger.Warn("response protocol conversion failed", "component", "opencode.conversion", "request_id", ids.Request, "model", model, "error", err)
			protocol.WriteError(w, external, http.StatusBadGateway, "unsupported upstream response", "upstream_error", ids.Request)
			report := usageReport(usage, known)
			report.Status, report.Error = "error", "conversion failed"
			return report, nil
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	report := usageReport(usage, known)
	if _, err := w.Write(responseBody); err != nil {
		report.Status = "error"
		report.Error = err.Error()
		return report, err
	}
	return report, nil
}

// serveSystemOne relays a System One decision payload verbatim to every tier.
func (rt *Runtime) serveSystemOne(ctx context.Context, w http.ResponseWriter, external protocol.Protocol, payload map[string]any, route Route, ids RequestIDs) (provider.UsageReport, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		protocol.WriteError(w, external, http.StatusBadRequest, "request contains unsupported JSON values", "invalid_request_error", "")
		return provider.UsageReport{Status: "error", Error: "bad payload"}, nil
	}
	bodies := func(Tier) ([]byte, error) { return body, nil }
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(rt.cfg.Retry.TimeoutSeconds)*time.Second)
	defer cancel()
	resp, upstreamRoute, err := rt.doUpstream(requestCtx, route, bodies, ids)
	if err != nil {

		if protocol.ClientCanceled(ctx, err) {
			w.WriteHeader(499)
			return provider.UsageReport{Status: "incomplete", Error: "client canceled"}, nil
		}
		if errors.Is(err, errProxyUnavailable) {
			protocol.WriteError(w, protocol.SystemOne, http.StatusServiceUnavailable, "configured proxy route unavailable", "proxy_error", ids.Request)
			return provider.UsageReport{Status: "error", Error: "proxy route unavailable"}, nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			protocol.WriteError(w, protocol.SystemOne, http.StatusGatewayTimeout, "upstream request timed out", "upstream_timeout", ids.Request)
			return provider.UsageReport{Status: "error", Error: "upstream timeout"}, nil
		}
		var api *provider.APIError
		if errors.As(err, &api) {
			protocol.WriteError(w, protocol.SystemOne, api.Status, "当前模型或账号权限已改变，请重新发起请求", "account_not_allowed", ids.Request)
			return provider.UsageReport{Status: "error", Error: api.Error()}, api
		}
		protocol.WriteError(w, protocol.SystemOne, http.StatusBadGateway, "all upstream attempts failed", "upstream_error", ids.Request)
		return provider.UsageReport{Status: "error", Error: "upstream error"}, nil
	}
	defer resp.Body.Close()
	w.Header().Set("x-request-id", ids.Request)
	if resp.StatusCode/100 != 2 {
		return copyErrorResponse(w, protocol.SystemOne, upstreamRoute.Protocol, resp, ids.Request), nil
	}
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		watch := streamwatch.NewWatch(resp.Body, ctx, 0, 0)
		defer watch.Close()
		_, err = io.Copy(flushingWriter{w}, watch.Reader(resp.Body))
		report := usageReport(protocol.Usage{}, false)
		if protocol.ClientCanceled(ctx, err) {
			report.Status, report.Error = "incomplete", "client canceled"
		} else if err != nil {
			report.Status, report.Error = "error", err.Error()
		}
		return report, nil
	}
	responseBody, err := streamwatch.ReadBody(ctx, resp.Body, 0)
	if err != nil {
		if errors.Is(err, streamwatch.ErrResponseTooLarge) {
			return responseTooLarge(w, protocol.SystemOne, ids.Request, provider.UsageReport{}), nil
		}
		protocol.WriteError(w, protocol.SystemOne, http.StatusBadGateway, "failed to read upstream response", "upstream_error", ids.Request)
		return provider.UsageReport{Status: "error", Error: "read upstream failed"}, nil
	}
	usage, known := protocol.ResponseUsage(upstreamRoute.Protocol, responseBody)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(responseBody)
	return usageReport(usage, known), nil
}

type flushingWriter struct{ http.ResponseWriter }

func (w flushingWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
		if errors.Is(err, http.ErrNotSupported) {
			err = nil
		}
	}
	return n, err
}

type routeBody func(Tier) ([]byte, error)

func (rt *Runtime) prepareRouteBodiesWithLimits(from protocol.Protocol, route Route, input map[string]any, free bool, normalized ...bool) (routeBody, map[Tier]map[string]int, error) {
	type prepared struct {
		body []byte
		err  error
	}
	cache := make(map[Tier]prepared, len(route.KeyTiers)+1)
	limits := make(map[Tier]map[string]int, len(route.KeyTiers)+1)
	get := func(tier Tier) ([]byte, error) {
		if p, ok := cache[tier]; ok {
			return p.body, p.err
		}
		body, effective, err := rt.prepareRouteBody(from, route, input, free, tier, normalized...)
		cache[tier] = prepared{body, err}
		limits[tier] = effective
		return body, err
	}
	if _, err := get(route.Tier); err != nil {
		return nil, nil, err
	}
	return get, limits, nil
}

func (rt *Runtime) prepareRouteBody(from protocol.Protocol, route Route, input map[string]any, free bool, tier Tier, normalized ...bool) ([]byte, map[string]int, error) {
	if tier != TierZen && tier != TierGo {
		return nil, nil, errors.New("no usable upstream tier")
	}
	proto := route.ProtocolFor(tier)
	baseURL := rt.cfg.Upstream.Zen
	if tier == TierGo {
		baseURL = rt.cfg.Upstream.Go
		if active, subscription := rt.subscriptionSnapshot(); active && subscription != nil {
			if remote, ok := subscription.Routes[route.ID]; ok {
				baseURL = remote.BaseURL
			}
		}
	} else if route.GoZenFree {
		baseURL = zenInferenceBase
	} else if route.Anonymous {
		baseURL = rt.anonymousBase()
	}
	prepare := protocol.PrepareRequest
	if len(normalized) > 0 && normalized[0] {
		prepare = protocol.PrepareNormalizedRequest
	}
	upstreamPayload, err := prepare(from, proto, input, baseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare %s upstream request: %w", tier, err)
	}
	// Only this endpoint requires a minimum Responses budget; never change
	// public protocol conversion or larger caller-provided limits.
	if proto == protocol.Responses {
		var n float64
		switch v := upstreamPayload["max_output_tokens"].(type) {
		case int:
			n = float64(v)
		case float64:
			n = v
		case json.Number:
			n, _ = v.Float64()
		}
		if n > 0 && n < 16 && math.Trunc(n) == n {
			upstreamPayload["max_output_tokens"] = 16
		}
	}
	if effort := rt.cfg.ForcedEffort(jsonutil.StringAt(upstreamPayload, "model")); effort != "" {
		protocol.ForcedEffort(proto, upstreamPayload, effort)
	}
	if (route.Anonymous && tier == TierZen) || free {
		shapeFreePayload(upstreamPayload, proto)
	}
	if proto == protocol.Chat && officialInferenceURL(baseURL) {
		if value, exists := upstreamPayload["max_tokens"]; exists {
			if _, explicit := upstreamPayload["max_completion_tokens"]; !explicit {
				upstreamPayload["max_completion_tokens"] = value
			}
			delete(upstreamPayload, "max_tokens")
		}
	}
	encoded, err := json.Marshal(upstreamPayload)
	if err != nil {
		return nil, nil, errors.New("request contains unsupported JSON values")
	}
	var limits map[string]int
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		var n float64
		switch value := upstreamPayload[key].(type) {
		case float64:
			n = value
		case int:
			n = float64(value)
		case json.Number:
			n, _ = value.Float64()
		}
		if n > 0 && n <= 1<<30 && n == float64(int(n)) {
			if limits == nil {
				limits = map[string]int{}
			}
			limits[key] = int(n)
		}
	}
	return encoded, limits, nil
}

func copyErrorResponse(w http.ResponseWriter, proto, upstream protocol.Protocol, resp *http.Response, requestID string) provider.UsageReport {
	body, _ := readErrorBody(resp.Body, 4<<20)
	if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	message := http.StatusText(resp.StatusCode)
	report := provider.UsageReport{Status: "error"}
	kind := "upstream_error"
	var value map[string]any
	if json.Unmarshal(body, &value) == nil {
		if usage, known := protocol.ResponseUsageFromMap(upstream, value); known {
			usage.ApplyTo(&report, known)
		}
		message = jsonutil.FirstString(jsonutil.StringAt(value, "error", "message"), jsonutil.StringAt(value, "message"), message)
		if resp.StatusCode == 400 || resp.StatusCode == 413 || resp.StatusCode == 422 {
			if detail, ok := value["error"].(map[string]any); ok {
				value = detail
			}
			if value["code"] == "context_length_exceeded" || value["type"] == "context_length_exceeded" {
				kind = "context_length_exceeded"
			}
		}
	}
	protocol.WriteError(w, proto, resp.StatusCode, message, kind, requestID)
	report.Error = message
	return report
}

func responseTooLarge(w http.ResponseWriter, proto protocol.Protocol, requestID string, report provider.UsageReport) provider.UsageReport {
	report.NoRouteReplay, report.Status, report.Error = true, "error", "上游响应超过缓冲上限"
	protocol.WriteError(w, proto, http.StatusBadGateway, report.Error, "response_too_large", requestID)
	return report
}

func usageReport(usage protocol.Usage, known bool) provider.UsageReport {
	status := "ok"
	if usage.FinishReason == "length" || usage.FinishReason == "content_filter" {
		status = "incomplete"
	}
	report := provider.UsageReport{Status: status}
	usage.ApplyTo(&report, known)
	return report
}
