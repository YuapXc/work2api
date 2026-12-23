package croli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

// endpointFor 返回各客户端协议在上游对应的原生端点。Croli 的 new-api
// 网关同时提供 chat、messages 与 responses，因此请求按原协议直连，避免
// 无谓的协议往返转换。
func endpointFor(external protocol.Protocol) (string, error) {
	switch external {
	case protocol.Chat:
		return "/v1/chat/completions", nil
	case protocol.Anthropic:
		return "/v1/messages", nil
	case protocol.Responses:
		return "/v1/responses", nil
	default:
		return "", errors.New("Croli 渠道不支持该协议")
	}
}

func externalProtocol(p provider.Protocol) protocol.Protocol {
	switch p {
	case provider.ProtocolAnthropic:
		return protocol.Anthropic
	case provider.ProtocolResponses:
		return protocol.Responses
	default:
		return protocol.Chat
	}
}

// Serve 处理一次推理请求。返回的 UsageReport 由网关统一记账。
func (rt *Runtime) Serve(ctx context.Context, req provider.ServeRequest) (report provider.UsageReport, serveErr error) {
	external := externalProtocol(req.Protocol)
	if req.Protocol == provider.ProtocolSystemOne {
		return report, provider.NewAPIError(http.StatusBadRequest, "Croli 渠道不支持 System One 决策协议", "invalid_request_error")
	}
	path, err := endpointFor(external)
	if err != nil {
		return report, provider.NewAPIError(http.StatusBadRequest, err.Error(), "invalid_request_error")
	}
	if !rt.Ready() {
		return report, provider.NewAPIError(http.StatusServiceUnavailable, "尚未添加 Croli 账号，请先在渠道页授权登录", "provider_unavailable")
	}
	payload := jsonutil.CloneMap(req.Payload)
	if payload == nil {
		payload = map[string]any{}
	}
	model := strings.TrimPrefix(jsonutil.StringAt(payload, "model"), runtimePrefix)
	if model == "" {
		return report, provider.NewAPIError(http.StatusBadRequest, "缺少模型名", "invalid_request_error")
	}
	payload["model"] = model

	acct, err := rt.pickAccount(req.Caller.TestAccount)
	if err != nil {
		return report, provider.NewAPIError(http.StatusServiceUnavailable, err.Error(), "provider_unavailable")
	}
	report.AccountUID = acct.uid()
	if scope := req.Caller.AccountScope; scope != nil && !scope[report.AccountUID] {
		return report, provider.NewAPIError(403, "当前账号不在授权范围内", "account_not_allowed")
	}
	pool, err := rt.connection(ctx, acct, false)
	if err != nil {
		return report, apiErrorFor(err)
	}
	if !req.InputNormalized {
		normalized, err := protocol.PrepareRequest(external, external, payload, pool.BaseURL)
		if err != nil {
			return report, provider.NewAPIError(http.StatusBadRequest, "请求无法归一化："+err.Error(), "invalid_request_error")
		}
		payload = normalized
		payload["model"] = model
	}
	stream := jsonutil.BoolAt(payload, "stream")
	body, err := json.Marshal(payload)
	if err != nil {
		return report, provider.NewAPIError(http.StatusBadRequest, "请求体包含不支持的 JSON 值", "invalid_request_error")
	}
	if external == protocol.Responses {
		body, err = provider.PrepareDispatchBody(ctx, provider.AccountRef{Provider: runtimeName, LocalID: report.AccountUID}, runtimePrefix+model, body)
		if err != nil {
			return report, err
		}
	}
	response, err := rt.signedDo(ctx, acct, http.MethodPost, path, body, runtimePrefix+model)
	if err != nil {
		return report, apiErrorFor(err)
	}
	if response.StatusCode/100 != 2 {
		raw, readErr := streamwatch.ReadAndCloseErrorBody(ctx, response.Body)
		if readErr != nil {
			return report, apiErrorFor(readErr)
		}
		failure := decodeCloudError(response.StatusCode, raw)
		mapped := apiErrorFor(failure)
		if api, ok := mapped.(*provider.APIError); ok {
			if seconds, e := strconv.Atoi(response.Header.Get("Retry-After")); e == nil && seconds > 0 {
				api.RetryAfter = seconds
			}
		}
		return provider.UsageReport{Status: "error", AccountUID: report.AccountUID, Error: failure.Message}, mapped
	}
	defer response.Body.Close()
	w := req.Writer
	contentType := strings.ToLower(response.Header.Get("Content-Type"))
	sse := stream || strings.Contains(contentType, "text/event-stream")
	if stream {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		watch := streamwatch.NewWatch(response.Body, ctx, 0, 0)
		defer watch.Close()
		usage, known, streamErr := protocol.ForwardStreamWithSafeErrors(ctx, w, watch.Reader(response.Body), external, model)
		report = mergeUsage(report, usage, known, external)
		if protocol.ClientCanceled(ctx, streamErr) {
			report.Status, report.Error = "incomplete", "client canceled"
			return report, nil
		}
		if streamErr != nil {
			report.Status, report.Error = "error", "Croli 上游流异常结束"
			return report, errors.New(report.Error)
		}
		return report, nil
	}
	var responseBody []byte
	var usage protocol.Usage
	var known bool
	if sse {
		watch := streamwatch.NewWatch(response.Body, ctx, 0, 0)
		defer watch.Close()
		responseBody, usage, known, err = protocol.CollapseStreamWithUsageContext(ctx, watch.Reader(response.Body), external, model)
	} else {
		responseBody, err = streamwatch.ReadBody(ctx, response.Body, 0)
		if err == nil {
			var reply map[string]any
			if err = json.Unmarshal(responseBody, &reply); err == nil {
				if reply == nil || hasReplyError(reply["error"]) || reply["type"] == "error" || reply["status"] == "failed" || reply["success"] == false {
					report.Status, report.Error = "error", "Croli 上游返回失败"
					return report, apiErrorFor(decodeCloudError(http.StatusBadGateway, responseBody))
				}
				usage, known = protocol.ResponseUsageFromMap(external, reply)
			}
		}
	}
	if err != nil {
		return provider.UsageReport{Status: "error", AccountUID: report.AccountUID, Error: "上游返回无法解析"}, provider.NewAPIError(http.StatusBadGateway, "Croli 上游返回无法解析", "upstream_error")
	}
	report = mergeUsage(report, usage, known, external)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err = w.Write(responseBody); err != nil {
		report.Status, report.Error = "error", err.Error()
		return report, nil
	}
	return report, nil
}

func hasReplyError(value any) bool {
	switch value {
	case nil, false, "", float64(0):
		return false
	}
	return true
}

// mergeUsage 把协议层统计写入 UsageReport，并保留早已填好的账号信息。
func mergeUsage(report provider.UsageReport, usage protocol.Usage, known bool, external protocol.Protocol) provider.UsageReport {
	status := "ok"
	switch usage.FinishReason {
	case "length", "content_filter":
		status = "incomplete"
	}
	report.Status = status
	report.FinishReason = usage.FinishReason
	report.InputTokens = usage.Input
	report.OutputTokens = usage.Output
	report.TokensKnown = &known
	if usage.CachedKnown {
		cached := usage.Cached
		report.CachedTokens = &cached
	}
	if usage.ReasoningKnown {
		reasoning := usage.Reasoning
		report.ReasoningTokens = &reasoning
	}
	if usage.CacheCreationKnown {
		creation := usage.CacheCreation
		report.CacheCreationTokens = &creation
	}
	report.UpstreamRoute = string(external)
	return report
}

// apiErrorFor 把云端与鉴权错误映射为网关可直接返回的状态码。
func apiErrorFor(err error) error {
	var api *provider.APIError
	if errors.As(err, &api) {
		return api
	}
	var dispatch *provider.DispatchError
	if errors.As(err, &dispatch) {
		return provider.NewAPIError(dispatch.Status, dispatch.Message, dispatch.Type)
	}
	var auth *authError
	if errors.As(err, &auth) {
		return provider.NewAPIError(http.StatusUnauthorized, auth.Error(), "authentication_error")
	}
	var cloud *cloudError
	if errors.As(err, &cloud) {
		status := cloud.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		message := cloud.Message
		switch cloud.Code {
		case "access_denied":
			message = "Croli 拒绝了本机设备：" + message
		case "model_not_found":
			message = "Croli 当前没有可用实例：" + message
		}
		apiErr := provider.NewAPIError(status, message, "upstream_error")
		if cloud.Code != "" {
			apiErr.Body["error"].(map[string]any)["code"] = cloud.Code
		}
		if status == http.StatusTooManyRequests {
			apiErr.RetryAfter = 30
		}
		return apiErr
	}
	if errors.Is(err, streamwatch.ErrResponseTooLarge) {
		return provider.NewAPIError(502, "Croli 上游错误响应过大", "response_limit")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return provider.NewAPIError(502, "Croli 上游错误响应中断", "upstream_error")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return provider.NewAPIError(http.StatusGatewayTimeout, "Croli 上游请求超时", "upstream_timeout")
	}
	if errors.Is(err, errUntrustedPool) {
		return provider.NewAPIError(http.StatusBadGateway, errUntrustedPool.Error(), "untrusted_upstream")
	}
	return provider.NewAPIError(http.StatusBadGateway, "Croli 渠道请求失败，请检查渠道账号与网络", "upstream_error")
}
