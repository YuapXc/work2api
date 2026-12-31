package trae

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/taskguard"
	"work2api/internal/tokenusage"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

type eventReader struct {
	request       map[string]any
	nativeTools   taskTools
	task          *taskStream
	v5            *v5Turn
	settle        func(map[string]any)
	observeFinish func(string)
	scanner       *bufio.Scanner
	event         string
	data          []string
	budget        streamwatch.SSEEventBudget
}

func newEvents(reader io.Reader) *eventReader {
	s := bufio.NewScanner(reader)
	s.Buffer(make([]byte, 4096), streamwatch.DefaultMaxLineBytes)
	return &eventReader{scanner: s}
}
func (r *eventReader) readEvent() (*upstream.SOLOEvent, error) {
	for r.scanner.Scan() {
		line := r.scanner.Text()
		if err := r.budget.AddLine(line); err != nil {
			r.data = nil
			return nil, err
		}
		if line == "" {
			if len(r.data) > 0 {
				name, data := r.event, strings.Join(r.data, "\n")
				r.event = ""
				r.data = nil
				return r.parse(name, data)
			}
			r.event = ""
			continue
		}
		if r.event == "" && len(r.data) == 0 && strings.HasPrefix(strings.TrimSpace(line), "{") {
			if code := upstream.BusinessCode([]byte(line)); code != 0 && code != 200 {
				return r.parse("error", line)
			}
		}
		if strings.HasPrefix(line, "event:") {
			r.event = strings.TrimSpace(line[6:])
		} else if strings.HasPrefix(line, "data:") {
			r.data = append(r.data, strings.TrimSpace(line[5:]))
		}
	}
	if err := r.scanner.Err(); err != nil {
		return nil, err
	}
	if len(r.data) > 0 {
		name, data := r.event, strings.Join(r.data, "\n")
		r.event = ""
		r.data = nil
		return r.parse(name, data)
	}
	return nil, io.ErrUnexpectedEOF
}
func (r *eventReader) parse(name, data string) (*upstream.SOLOEvent, error) {
	if r.v5 != nil {
		return r.v5.parse(name, data)
	}
	if r.task != nil {
		return r.task.parse(name, data)
	}
	event, err := upstream.ParseSOLOLine(name, data)
	if err == nil && event != nil && event.Event == "done" && r.observeFinish != nil {
		r.observeFinish(event.FinishReason)
	}
	return event, err
}

func (r *eventReader) repairNativeCall(fn map[string]any) {
	name := text(fn["name"])
	if !strings.Contains(name, `"`) {
		return
	}
	args := taskObject(fn["arguments"])
	if args == nil && fn["arguments"] != nil && fn["arguments"] != "" {
		return
	}
	if r.nativeTools == nil {
		r.nativeTools = agentTools(r.request)
	}
	if fixed, merged := r.nativeTools.repairToolName(name, args); fixed != name {
		fn["name"], fn["arguments"] = fixed, merged
	}
}

func eventError(e *upstream.SOLOEvent) error {
	return &upstream.SOLOStreamError{ExtraHint: e.ExtraHint, Code: e.ErrorCode, Msg: e.ErrorMessage, PlanPresent: e.PlanPresent}
}

var errTraeEmptyReply = errors.New("Trae 上游返回空回复")

// Record a bounded category, not raw upstream messages or response fragments.
func firstEventFailure(err error) string {
	if errors.Is(err, errTraeEmptyReply) {
		return "empty_reply"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected_eof"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, streamwatch.ErrSSEEventTooLarge) || errors.Is(err, bufio.ErrTooLong) {
		return "event_too_large"
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return "invalid_json"
	}
	var shape *json.UnmarshalTypeError
	if errors.As(err, &shape) {
		return "invalid_event_shape"
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "timeout"
	}
	return "stream_read_error"
}

// A terminal error can arrive after usage but before a deliverable delta.
// Preserve the upstream counts even when no final usage chunk was emitted.
func keepTraeUsage(report *provider.UsageReport, raw map[string]any) {
	if raw == nil {
		return
	}
	usage, known := protocol.ResponseUsageFromMap(protocol.Chat, map[string]any{"usage": raw})
	usage.ApplyTo(report, known)
	report.NoRouteReplay = true
}

func (r *Runtime) Serve(ctx context.Context, req provider.ServeRequest) (report provider.UsageReport, result error) {
	report.Status = "error"
	body, err := protocol.ConvertRequest(protocol.Protocol(req.Protocol), protocol.Chat, req.Payload)
	if err != nil {
		return report, provider.NewAPIError(400, "请求无法转换为 Trae 协议", "invalid_request_error")
	}
	model := strings.TrimPrefix(text(body["model"]), "trae/")
	if model == "" || model == "auto" {
		return report, provider.NewAPIError(400, "请选择具体 Trae 模型", "invalid_request_error")
	}
	if n, present := body["n"]; present && number(n) != 1 {
		return report, provider.NewAPIError(400, "Trae 当前仅支持 n=1", "invalid_request_error")
	}
	if body["max_tokens"] == nil && body["max_completion_tokens"] != nil {
		body["max_tokens"] = body["max_completion_tokens"]
	}
	if body["response_format"] != nil {
		return report, provider.NewAPIError(400, "该 Trae 路径尚未验证结构化输出，请移除 response_format", "unsupported_parameter")
	}
	body, err = protocol.FunctionToolSubset(body, protocol.Chat)
	if err != nil {
		return report, provider.NewAPIError(400, err.Error(), "invalid_request_error")
	}
	toolNames := map[string]bool{}
	if raw := body["tools"]; raw != nil {
		tools, ok := raw.([]any)
		if !ok {
			return report, provider.NewAPIError(400, "tools 必须是工具定义数组", "invalid_request_error")
		}
		for _, item := range tools {
			tool, valid := item.(map[string]any)
			if !valid || tool["type"] != "function" {
				return report, provider.NewAPIError(400, "Trae 原生路径只支持调用方 function 工具", "unsupported_tool")
			}
			fn, ok := tool["function"].(map[string]any)
			if !ok || text(fn["name"]) == "" {
				return report, provider.NewAPIError(400, "工具缺少函数定义", "invalid_request_error")
			}
			toolNames[text(fn["name"])] = true
		}
	}
	if choice := body["tool_choice"]; choice != nil {
		valid := false
		switch value := choice.(type) {
		case string:
			valid = value == "auto" || value == "none" || value == "required" && len(toolNames) > 0
		case map[string]any:
			fn, _ := value["function"].(map[string]any)
			valid = value["type"] == "function" && toolNames[text(fn["name"])]
		}
		if !valid {
			return report, provider.NewAPIError(400, "tool_choice 必须为 auto、none、required 或已定义的 function", "invalid_request_error")
		}
	}
	body["model"] = model
	image := hasImageInput(body)
	explicit := provider.ExplicitSessionID(req.Headers, req.Payload)
	session := ""
	if explicit != "" {
		session = provider.ScopedSessionID(req.Caller, req.Headers, "trae", model, explicit)
	}
	invocation := provider.CurrentInvocation(ctx)
	settledUsage := r.settledUsageEnabled() && !invocation.Diagnostic
	retryAccount := func(kind upstream.ErrKind) bool {
		return retryable(kind) && (kind != upstream.ErrContextWindow || !invocation.RouteFallback)
	}
	wireSession := ""
	if settledUsage {
		wireSession = conversationID(session)
		body["session_id"] = wireSession
	}
	var encoded []byte
	encodeChat := func() error {
		if encoded != nil {
			return nil
		}
		var encodeErr error
		encoded, encodeErr = json.Marshal(body)
		return encodeErr
	}
	tried := map[string]bool{}
	admittedAffinity := r.affinitySnapshot(session)
	refreshed := map[*auth.Auth]bool{}
	var lastRejection error
	var lastTransportFailure error
	lastRetryDelay := time.Duration(0)
	returnRejection := func() (provider.UsageReport, error) {
		if lastRetryDelay > 0 {
			req.Writer.Header().Set("Retry-After", fmt.Sprint(int64((lastRetryDelay+time.Second-1)/time.Second)))
		}
		return report, lastRejection
	}
	r.refreshBlockedQuotas(ctx, req, model, image)
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		selectFn := func(busy map[string]bool) (provider.AccountRef, error) {
			id, e := r.selectAccountFor(req, model, session, tried, busy, image)
			return provider.AccountRef{Provider: "trae", LocalID: id}, e
		}
		var ref provider.AccountRef
		if coordinator := provider.CurrentInvocation(ctx).Select; coordinator != nil {
			ref, err = coordinator(ctx, selectFn)
		} else {
			ref, err = selectFn(nil)
		}
		if err != nil {
			if ctx.Err() == nil && lastRejection != nil {
				return returnRejection()
			}
			if ctx.Err() == nil && lastTransportFailure != nil {
				return report, lastTransportFailure
			}
			return report, err
		}
		tried[ref.LocalID] = true
		report.AccountUID = ref.LocalID
		r.mu.Lock()
		a := r.accounts[ref.LocalID]
		var identityModel string
		var identity *auth.Auth
		var identityInfo upstream.ModelInfo
		var task taskAttempt
		if a != nil {
			identity, identityModel = a.modelIdentityFor(model, image, func(candidate *auth.Auth) bool { return r.modelIdentityAvailableLocked(a, candidate, model) })
			effort := protocol.ExplicitReasoningEffort(body)
			if effort != "" {
				preferred, preferredModel := a.modelIdentityFor(model, image, func(candidate *auth.Auth) bool {
					if !r.modelIdentityAvailableLocked(a, candidate, model) {
						return false
					}
					for _, info := range a.Catalogs[candidate.Variant] {
						if info.MatchesID(model) {
							if _, ok := info.NativeEffort(effort); ok {
								return true
							}
						}
					}
					return false
				})
				if preferred != nil {
					identity, identityModel = preferred, preferredModel
				}
			}
			if identity != nil {
				task.preferred = a.task.identity == identity && time.Now().Before(a.task.until)
				for _, info := range a.Catalogs[identity.Variant] {
					if info.ID == identityModel {
						identityInfo = info
						break
					}
				}
			}
		}
		r.mu.Unlock()
		if a == nil || identity == nil {
			continue
		}
		identityInfo = identityInfo.WithMaxMode(r.maxModeEnabled())
		consoleRoute := identity.UsesEnterpriseConsole()
		if identityInfo.Enterprise != nil && !consoleRoute {
			continue
		}
		if err = r.ensure(ctx, identity); err != nil {
			if ctx.Err() == nil && attempt < 2 {
				r.coolRejection(ref.LocalID, model, identity, upstream.ErrSessionDead, 0)
				continue
			}
			return report, err
		}
		if ent := identityInfo.Enterprise; consoleRoute && ent != nil && ent.Direct != nil && ent.ModelName != "" {
			key := ref.LocalID + ":" + identity.Variant + ":" + identityModel
			if r.directAllowed(key, ent.Direct) {
				if err := provider.CheckDispatch(ctx, ref, "trae/"+model); err != nil {
					return report, err
				}
				if err := encodeChat(); err != nil {
					return report, err
				}
				report.UpstreamRoute, report.UpstreamModel = "enterprise_direct", ent.ModelName
				streamwatch.StartAttempt(ctx)
				report.EffectiveLimits = map[string]int{}
				directStream, status, directErr := r.openDirect(ctx, ent.Direct, encoded, identityInfo, report.EffectiveLimits)
				streamwatch.AttemptHeaders(ctx, status, nil)
				streamwatch.AttemptResult(ctx, status)
				if directErr == nil {
					usage, known, readErr := deliverDirect(ctx, req, directStream, "trae/"+model)
					report.UpstreamFinishReason = usage.FinishReason
					return r.finishUsage(report, usage, known, readErr, a, session, ref.LocalID, admittedAffinity)
				}
				var consumed *directUsageError
				if errors.As(directErr, &consumed) {
					consumed.usage.ApplyTo(&report, true)
					return report, provider.NewAPIError(502, consumed.Error(), "upstream_error")
				}
				if errors.Is(directErr, streamwatch.ErrResponseTooLarge) {
					report.NoRouteReplay = true
					return report, directErr
				}
				r.rememberDirectRefusal(key, ent.Direct, status)
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				if attempt >= 2 {
					return report, provider.NewAPIError(502, "Trae 专用端点调用失败，已达本次尝试上限", "upstream_error")
				}
				attempt++
			}
		}
		useV5 := v5Eligible(identity, identityInfo)
		var via taskRoute
		var tryConsoleV3 bool
		if useV5 && consoleRoute {
			r.mu.Lock()
			via = a.consoleV3[identityModel]
			r.mu.Unlock()
			useV5 = via.identity != identity || !time.Now().Before(via.until)
		}
		if !useV5 {
			err = provider.CheckDispatch(ctx, ref, "trae/"+model)
		} else if image {
			err = invocation.ValidateDispatch(ctx, ref, "trae/"+model)
		}
		if err != nil {
			return report, err
		}
		report.EffectiveLimits = nil
		report.UpstreamRoute = "consumer"
		if consoleRoute {
			report.UpstreamRoute = "enterprise"
		}
		report.UpstreamModel = identityModel
		if consoleRoute && identityInfo.Enterprise != nil && identityInfo.Enterprise.ModelName != "" {
			report.UpstreamModel = identityInfo.Enterprise.ModelName
		}
		report.UpstreamFinishReason = ""
		var settlement *settlementLease
		billSession := wireSession
		if settledUsage && !consoleRoute && !useV5 {
			settlement = r.beginSettlement(ref.LocalID + "\x00" + identity.Variant + "\x00" + wireSession)
			defer settlement.close()
		}
		deliver := func(stream io.Closer, events *eventReader, first *upstream.SOLOEvent, initialUsage map[string]any) (provider.UsageReport, error) {
			events.observeFinish = func(reason string) {
				switch reason {
				case "stop", "length", "tool_calls", "function_call", "content_filter", "aborted", "insufficient_system_resource", "":
					report.UpstreamFinishReason = reason
				default:
					report.UpstreamFinishReason = "other"
				}
			}
			var err error
			r.rateAnswered(ref.LocalID, identity)
			// Cancellation closes both sides and the HTTP body; no detached reader
			// survives the downstream consumer or service shutdown.
			pipeReader, pipeWriter := io.Pipe()
			if settlement != nil && !consoleRoute {
				clientStream, _ := req.Payload["stream"].(bool)
				events.settle = func(usage map[string]any) {
					if clientStream {
						done := make(chan struct{})
						timer := time.AfterFunc(2*time.Second, func() { defer close(done); io.WriteString(pipeWriter, ": keepalive\n\n") })
						defer func() {
							if !timer.Stop() {
								<-done
							}
						}()
					}
					report.Credits = settlement.settle(ctx, identity, billSession, usage)
				}
			}
			streaming, _ := req.Payload["stream"].(bool)
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				defer taskguard.Recover("trae.stream", func(err error) { pipeWriter.CloseWithError(err) })
				defer stream.Close()
				readErr := normalizeStream(pipeWriter, events, first, "trae/"+model, initialUsage, report.EffectiveLimits["max_tokens"])
				var rejection *provider.APIError
				if streaming && ctx.Err() == nil && errors.As(readErr, &rejection) {
					rejection.Body["error"].(map[string]any)["status"] = rejection.Status
					raw, _ := json.Marshal(rejection.Body)
					fmt.Fprintf(pipeWriter, "data: %s\n\n", raw)
				}
				pipeWriter.CloseWithError(readErr)
			}()
			stop := context.AfterFunc(ctx, func() { stream.Close(); pipeReader.CloseWithError(ctx.Err()) })
			var usage protocol.Usage
			var known bool
			if streaming {
				req.Writer.Header().Set("Content-Type", "text/event-stream")
				req.Writer.Header().Set("Cache-Control", "no-cache")
				usage, known, err = protocol.TranscodeStream(ctx, req.Writer, pipeReader, protocol.Chat, protocol.Protocol(req.Protocol), "trae/"+model)
			} else {
				var reply []byte
				reply, usage, known, err = protocol.CollapseChatStreamAs(ctx, pipeReader, protocol.Protocol(req.Protocol), "trae/"+model, nil)
				if err == nil {
					req.Writer.Header().Set("Content-Type", "application/json")
					_, err = req.Writer.Write(reply)
				}
			}
			stop()
			pipeReader.Close()
			stream.Close()
			<-readerDone
			out, err := r.finishUsage(report, usage, known, err, a, session, ref.LocalID, admittedAffinity)
			if err != nil && !known {
				if events.task != nil {
					keepTraeUsage(&out, events.task.usage)
				} else if events.v5 != nil {
					keepTraeUsage(&out, events.v5.usage)
				} else {
					keepTraeUsage(&out, initialUsage)
				}
			}
			return out, err
		}
		tryTask := func() (provider.UsageReport, error, bool) {
			if !task.attempted {
				conv := wireSession
				if conv == "" {
					conv = conversationID(session)
				}
				if err := task.try(ctx, r, ref, a, identity, identityInfo, model, conv, body, &attempt); err != nil {
					return report, err, true
				}
				if task.events != nil {
					report.UpstreamRoute = "agent_task"
					report.EffectiveLimits = map[string]int{}
					report.NoRouteReplay = true
					if task.stream == nil {
						keepTraeUsage(&report, task.events.task.usage)
						return report, task.refusal, true
					}
					defer task.watch.Close()
					out, err := deliver(task.stream, task.events, task.first, nil)
					if err == nil && ctx.Err() == nil && !task.preferred {
						r.mu.Lock()
						if r.accounts[ref.LocalID] == a && a.Identities[identity.Variant] == identity && a.task == task.before {
							a.task = taskRoute{identity, time.Now().Add(time.Hour)}
						}
						r.mu.Unlock()
					}
					return out, err, true
				}
			}
			if (!task.preferred || task.channelRejected || task.contextRejected) && task.refusal != nil {
				report.UpstreamRoute = "agent_task"
				report.EffectiveLimits = map[string]int{}
				return report, task.refusal, true
			}
			return report, nil, false
		}
		if useV5 {
			report.UpstreamRoute = "agent_v5"
			if consoleRoute {
				report.UpstreamRoute, report.UpstreamModel = "enterprise", identityInfo.ConfigName
			}
			report.EffectiveLimits = map[string]int{}
			asked := r.rateAsked(ref.LocalID, identity)
			scope := session
			if image || invocation.Diagnostic || settledUsage && !consoleRoute {
				scope = ""
			}
			turn, first, fail, openErr := r.startV5(ctx, identity, identityInfo, body, ref, model, scope, &attempt)
			if fail != nil {
				report.NoRouteReplay = !fail.canReplay
				keepTraeUsage(&report, fail.usage)
			}
			if openErr != nil {
				return report, openErr
			}
			if turn != nil {
				defer r.endV5(ctx, turn)
				report.NoRouteReplay = true
				if settledUsage && !consoleRoute && turn.messageID != "" {
					billSession = turn.messageID
					settlement = &settlementLease{r: r, fresh: true}
				}
				out, err := deliver(turn, &eventReader{v5: turn}, first, nil)
				r.finishV5Session(turn, err == nil && out.Status == "ok" && ctx.Err() == nil)
				return out, err
			}
			if fail != nil && fail.consoleV3 {
				tryConsoleV3 = true
			} else if fail != nil {
				if consoleRoute && fail.code == 4245 && fail.canReplay && attempt < 2 && ctx.Err() == nil && r.fallbackEnterprise(ctx, ref.LocalID, identity) {
					return report, provider.NewAPIError(403, "Trae 企业控制台不可用，已切换到个人网关，请重新选择可用模型", "model_unavailable")
				}
				if fail.canReplay && fail.kind == upstream.ErrSessionDead && !refreshed[identity] && identity.RefreshTokenValue() != "" && attempt < 2 {
					refreshed[identity] = true
					if r.forceRefresh(ctx, ref.LocalID, identity) == nil {
						delete(tried, ref.LocalID)
						continue
					}
				}
				lastRejection, lastRetryDelay = r.classifyRejection(ref.LocalID, fail.kind, fail.status, fail.code, asked, fail.header, fail.hint)
				r.coolRejection(ref.LocalID, model, identity, fail.kind, lastRetryDelay)
				if fail.canReplay && fail.kind != upstream.ErrContextWindow && retryable(fail.kind) && attempt < 2 {
					continue
				}
				return returnRejection()
			}
			report.UpstreamRoute = "consumer"
			if consoleRoute {
				report.UpstreamRoute = "enterprise"
			} else if settledUsage {
				settlement = r.beginSettlement(ref.LocalID + "\x00" + identity.Variant + "\x00" + wireSession)
				defer settlement.close()
			}
		}
		if task.preferred {
			if out, err, done := tryTask(); done {
				return out, err
			}
		}
		if err := encodeChat(); err != nil {
			return report, err
		}
		seatRefused := func(kind upstream.ErrKind) bool {
			if !consoleRoute || kind != upstream.ErrSessionDead || upstream.IsIntlVariant(identity.Variant) || ctx.Err() != nil || !identity.UsesEnterpriseConsole() {
				return false
			}
			if !r.client(ctx).SeatSignedIn(ctx, identity) {
				return false
			}
			lastRejection = provider.NewAPIError(403, "Trae 企业账号登录有效，但该席位的聊天请求被拒绝，请检查席位权限", "account_unavailable")
			lastRetryDelay = 0
			return true
		}
		prepared, limits := upstream.PrepareBodyResolvedWithLimits(encoded, identity.Variant, identityModel, identityInfo)
		report.EffectiveLimits = limits
	retryStream:
		streamwatch.StartAttempt(ctx)
		asked := r.rateAsked(ref.LocalID, identity)
		stream, status, errorBody, headers, sendErr, beforeSend := r.sendPreparedChat(ctx, identity, prepared, consoleRoute, identityInfo.Desktop)
		streamwatch.AttemptHeaders(ctx, status, headers)
		streamwatch.AttemptResult(ctx, status)
		if sendErr != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			lastTransportFailure = errors.New("Trae 上游连接失败")
			if beforeSend && attempt < 2 {
				continue
			}
			return report, lastTransportFailure
		}
		if stream == nil && (status == 502 || status == 503 || status == 504) && upstream.BusinessCode(errorBody) == 0 && headers.Get("Retry-After") == "" && attempt < 2 && !provider.CurrentInvocation(ctx).Diagnostic {
			if err := r.beforeStreamRetry(ctx, ref, identity, model, attempt); err != nil {
				return report, err
			}
			attempt++
			goto retryStream
		}
		if stream == nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			if upstream.BusinessCode(errorBody) == 4245 && identity.UsesEnterpriseConsole() && attempt < 2 && ctx.Err() == nil && r.fallbackEnterprise(ctx, ref.LocalID, identity) {
				delete(tried, ref.LocalID)
				continue
			}
			if via.identity == identity {
				r.setConsoleV3(a, identityModel, via, nil)
			}
			kind := upstream.Classify(status, string(errorBody))
			if seatRefused(kind) {
				if attempt < 2 {
					continue
				}
				return returnRejection()
			}
			if kind == upstream.ErrSessionDead && !refreshed[identity] && identity.RefreshTokenValue() != "" && attempt < 2 {
				refreshed[identity] = true
				if refreshErr := r.forceRefresh(ctx, ref.LocalID, identity); refreshErr == nil {
					if checkErr := provider.CheckDispatch(ctx, ref, "trae/"+model); checkErr != nil {
						return report, checkErr
					}
					attempt++ // the same-identity retry shares the total dispatch budget
					streamwatch.StartAttempt(ctx)
					stream, status, errorBody, headers, sendErr, beforeSend = r.sendPreparedChat(ctx, identity, prepared, consoleRoute, identityInfo.Desktop)
					streamwatch.AttemptHeaders(ctx, status, headers)
					streamwatch.AttemptResult(ctx, status)
					if sendErr != nil {
						if ctx.Err() != nil {
							return report, ctx.Err()
						}
						lastTransportFailure = errors.New("Trae 上游连接失败")
						if beforeSend && attempt < 2 {
							continue
						}
						return report, lastTransportFailure
					}
					kind = upstream.Classify(status, string(errorBody))
				}
			}
			if stream == nil {
				if upstream.BusinessCode(errorBody) == 4245 && identity.UsesEnterpriseConsole() && attempt < 2 && ctx.Err() == nil && r.fallbackEnterprise(ctx, ref.LocalID, identity) {
					delete(tried, ref.LocalID)
					continue
				}
				if kind == upstream.ErrSoftRate && upstream.BusinessCode(errorBody) == 4011 {
					task.preferred = false
					if out, err, done := tryTask(); done {
						return out, err
					}
				}
				log.Printf("trae rejection stage=http model=%q status=%d kind=%s code=%d", model, status, kind, upstream.BusinessCode(errorBody))
				lastRejection, lastRetryDelay = r.classifyRejection(ref.LocalID, kind, status, upstream.BusinessCode(errorBody), asked, headers, upstream.RejectionHint(errorBody))
				r.coolRejection(ref.LocalID, model, identity, kind, lastRetryDelay)
				if retryAccount(kind) && attempt < 2 {
					continue
				}
				return returnRejection()
			}
		}
		watch := streamwatch.NewWatch(stream, ctx, 300*time.Second, 0)
		defer watch.Close()
		events := newEvents(watch.Reader(stream))
		if len(toolNames) > 0 && body["tool_choice"] != "none" {
			events.request = body
		}

		var first *upstream.SOLOEvent
		var initialUsage map[string]any
		heard := false
		for {
			first, err = events.next()
			if err != nil {
				break
			}
			if !heard {
				heard = true
				watch.SetIdle(120 * time.Second)
			}
			if first.Event == "error" {
				err = eventError(first)
				break
			}
			if first.Event == "token_usage" {
				initialUsage = first.Usage
			}
			if first.Event == "done" {
				err = errTraeEmptyReply
				break
			}
			if first.Response != "" || first.Reasoning != "" || len(first.ToolCalls) > 0 && string(first.ToolCalls) != "null" && string(first.ToolCalls) != "[]" || first.Event == "extra_info" && text(first.Usage["reasoning_content"]) != "" {
				break
			}
		}
		if err != nil {
			stream.Close()
			keepTraeUsage(&report, initialUsage)
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			var rejection *upstream.SOLOStreamError
			if errors.As(err, &rejection) {
				if !report.NoRouteReplay && rejection.Code == 4245 && identity.UsesEnterpriseConsole() && attempt < 2 && ctx.Err() == nil && r.fallbackEnterprise(ctx, ref.LocalID, identity) {
					watch.Close()
					delete(tried, ref.LocalID)
					continue
				}
				if via.identity == identity {
					r.setConsoleV3(a, identityModel, via, nil)
				}
				kind := rejection.Kind()
				if consoleRoute && rejection.Code == 1001 {
					kind = upstream.ErrSessionDead
				}
				if !report.NoRouteReplay && seatRefused(kind) {
					watch.Close()
					if attempt < 2 {
						continue
					}
					return returnRejection()
				}
				if !report.NoRouteReplay && kind == upstream.ErrSoftRate && rejection.Code == 4011 {
					watch.Close()
					task.preferred = false
					if out, err, done := tryTask(); done {
						return out, err
					}
				}
				log.Printf("trae rejection stage=first_event model=%q kind=%s code=%d", model, kind, rejection.Code)
				lastRejection, lastRetryDelay = r.classifyRejection(ref.LocalID, kind, 0, rejection.Code, asked, headers, rejection.ExtraHint)
				r.coolRejection(ref.LocalID, model, identity, kind, lastRetryDelay)
				if !report.NoRouteReplay && retryAccount(kind) && attempt < 2 {
					continue
				}
				return returnRejection()
			}
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			var breach *streamwatch.BreachError
			idle := errors.As(watch.Err(), &breach) && breach.Kind == "idle"
			if !heard && attempt < 2 && !provider.CurrentInvocation(ctx).Diagnostic && (idle || errors.Is(err, io.ErrUnexpectedEOF) || transientConnectError(err)) {
				watch.Close()
				if err := r.beforeStreamRetry(ctx, ref, identity, model, attempt); err != nil {
					return report, err
				}
				attempt++
				goto retryStream
			}
			// Class alone is enough to correlate a parser/transport failure; raw
			// upstream errors may include request content or credential material.
			log.Printf("trae rejection stage=first_event model=%q reason=%s error_type=%T", model, firstEventFailure(err), err)
			return report, err
		}
		out, err := deliver(stream, events, first, initialUsage)
		if tryConsoleV3 && err == nil && out.Status == "ok" && ctx.Err() == nil {
			r.setConsoleV3(a, identityModel, via, identity)
		}
		return out, err
	}
	if lastRejection != nil {
		return returnRejection()
	}
	if lastTransportFailure != nil {
		return report, lastTransportFailure
	}
	return report, errors.New("Trae 可用账号已尝试完毕")
}
func (a *accountState) coolLocked(kind upstream.ErrKind, delay time.Duration) {
	if !retryable(kind) || kind == upstream.ErrModelPlan || kind == upstream.ErrContextWindow {
		return
	}
	a.Failures++
	duration := time.Minute
	if kind == upstream.ErrPlanLimit {
		now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
		duration = time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location()).Sub(now)
	}
	if kind == upstream.ErrSoftRate && delay > 0 {
		duration = delay
	}
	until := time.Now().Add(duration)
	if !until.After(a.Cooldown) {
		return
	}
	a.Cooldown = until
	a.CooldownKind = kind
}

func normalizeStream(w io.Writer, events *eventReader, first *upstream.SOLOEvent, model string, initialUsage map[string]any, sentLimit ...int) error {
	id := fmt.Sprintf("chatcmpl-trae-%d", time.Now().UnixNano())
	var toolIndexes protocol.ToolCallIndexes
	emit := func(delta map[string]any, finish any, usage map[string]any) error {
		if calls, ok := delta["tool_calls"].([]any); ok {
			toolIndexes.NormalizeTools(0, calls)
			if err := toolIndexes.Err(); err != nil {
				return err
			}
		}
		chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if usage != nil {
			chunk["usage"] = usage
		}
		raw, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "data: %s\n\n", raw)
		return err
	}
	reasoning := sha256.New()
	reasoningBytes := 0
	remember := func(delta string) {
		reasoning.Write([]byte(delta))
		reasoningBytes += len(delta)
	}
	if initialUsage != nil {
		if err := emit(map[string]any{}, nil, initialUsage); err != nil {
			return err
		}
	}
	var textTools protocol.TextToolParser
	var taskText writtenTools
	var filtered, spoke bool
	toolsSeen := false
	emitText := func(text string, final bool) error {
		if events.v5 != nil && len(events.v5.tools) > 0 {
			if text == "" {
				return nil
			}
			return emit(map[string]any{"content": text}, nil, nil)
		}
		if events.task != nil && len(events.task.tools) > 0 {
			tools := events.task.tools
			plain, calls, err := taskText.feed(text, final, tools)
			if err != nil {
				return err
			}
			if plain != "" {
				spoke = spoke || strings.TrimSpace(plain) != ""
				if err := emit(map[string]any{"content": plain}, nil, nil); err != nil {
					return err
				}
			}
			for _, c := range calls {
				name, args := tools.unwrapCall(c.name, c.args, "toolName")
				if tools.placeholder(name) || taskInternal(name) && !tools.declared(name) {
					filtered = true
					continue
				}
				if args == nil || name == "" {
					return errors.New("Trae 工具参数无效")
				}
				call := map[string]any{"id": "call_" + randomID()[:24], "type": "function", "function": map[string]any{"name": name, "arguments": taskJSON(args)}}
				if err := emit(map[string]any{"tool_calls": []any{call}}, nil, nil); err != nil {
					return err
				}
				toolsSeen = true
			}
			return nil
		}
		parts, err := textTools.Feed(text, final)
		if err != nil {
			return err
		}
		for _, part := range parts {
			delta := map[string]any{}
			if part.Text != "" {
				delta["content"] = part.Text
			}
			if (events.v5 != nil || events.task != nil) && len(part.Calls) > 0 {
				kept := part.Calls[:0]
				for _, call := range part.Calls {
					fn := asBillingMap(asBillingMap(call)["function"])
					name := jsonutil.StringAt(fn, "name")
					switch name {
					case "DeferExecuteTool":
						name = taskField(taskObject(fn["arguments"]), "toolName", "tool_name", "name")
					case "run_mcp":
						name = taskField(taskObject(fn["arguments"]), "tool_name", "name")
					}
					if taskTools(nil).placeholder(name) {
						filtered = true
						if events.v5 != nil && events.v5.exchange != nil {
							events.v5.exchange.next.count = 0
						}
						continue
					}
					kept = append(kept, call)
				}
				part.Calls = kept
			}
			if len(part.Calls) > 0 {
				delta["tool_calls"] = part.Calls
				toolsSeen = true
			}
			if len(delta) == 0 {
				continue
			}
			spoke = spoke || strings.TrimSpace(part.Text) != ""
			if err := emit(delta, nil, nil); err != nil {
				return err
			}
		}
		return nil
	}
	var settlementUsage map[string]any
	if events.settle != nil {
		settlementUsage = tokenusage.Merge(nil, initialUsage)
	}
	completionTokens, _ := initialUsage["completion_tokens"].(float64)
	reasoningTokens := 0
	if n := tokenusage.Reasoning(initialUsage); n != nil {
		reasoningTokens = *n
	}
	for e := first; e != nil; {
		switch e.Event {
		case "error":
			return rejectionError((&upstream.SOLOStreamError{Code: e.ErrorCode, Msg: e.ErrorMessage, PlanPresent: e.PlanPresent}).Kind(), 0, e.ErrorCode, e.ExtraHint)
		case "output":
			delta := map[string]any{}
			if e.Response != "" {
				if err := emitText(e.Response, false); err != nil {
					return err
				}
			}
			if e.Reasoning != "" {
				delta["reasoning_content"] = e.Reasoning
				remember(e.Reasoning)
			}
			if len(e.ToolCalls) > 0 && string(e.ToolCalls) != "null" {
				var tools any
				if err := jsonutil.UnmarshalPayload(e.ToolCalls, &tools); err != nil {
					return err
				}
				if single, ok := tools.(map[string]any); ok {
					tools = []any{single}
				}
				if list, ok := tools.([]any); ok {
					for index, v := range list {
						if tool, ok := v.(map[string]any); ok {
							if tool["index"] == nil {
								tool["index"] = index
							}
							if fn, ok := tool["function_call"].(map[string]any); ok {
								tool["function"] = fn
								delete(tool, "function_call")
							}
							if fn, ok := tool["function"].(map[string]any); ok {
								if events.request != nil {
									events.repairNativeCall(fn)
								}
								if arguments, ok := fn["arguments"].(map[string]any); ok {
									raw, _ := json.Marshal(arguments)
									fn["arguments"] = string(raw)
								}
							}
						}
					}
					delta["tool_calls"] = list
					toolsSeen = toolsSeen || len(list) != 0
				}
			}
			if len(delta) > 0 {
				if err := emit(delta, nil, nil); err != nil {
					return err
				}
			}
		case "extra_info":
			// extra_info is an accumulated snapshot, not a second reasoning delta.
			if full, ok := e.Usage["reasoning_content"].(string); ok && len(full) > reasoningBytes {
				prefix := sha256.Sum256([]byte(full[:reasoningBytes]))
				if !bytes.Equal(prefix[:], reasoning.Sum(nil)) {
					break
				}
				suffix := full[reasoningBytes:]
				if suffix != "" {
					if err := emit(map[string]any{"reasoning_content": suffix}, nil, nil); err != nil {
						return err
					}
					remember(suffix)
				}
			}
		case "token_usage":
			if events.settle != nil {
				settlementUsage = tokenusage.Merge(settlementUsage, e.Usage)
			}
			if n, ok := e.Usage["completion_tokens"].(float64); ok {
				completionTokens = n
			}
			if n := tokenusage.Reasoning(e.Usage); n != nil {
				reasoningTokens = *n
			}
			if err := emit(map[string]any{}, nil, e.Usage); err != nil {
				return err
			}
		case "done":

			if err := emitText("", true); err != nil {
				return err
			}
			if (filtered || taskText.over) && !spoke && !toolsSeen {
				return errTraeEmptyReply
			}
			finish := e.FinishReason
			if finish == "" || finish == "tool_calls" && filtered && !toolsSeen {
				finish = "stop"
			}
			if toolsSeen && finish == "stop" {
				finish = "tool_calls"
			} else if finish == "stop" && len(sentLimit) != 0 && sentLimit[0] > 0 && (completionTokens == float64(sentLimit[0]) || completionTokens-float64(reasoningTokens) >= float64(sentLimit[0])) {
				finish = "length"
			}
			if err := emit(map[string]any{}, finish, nil); err != nil {
				return err
			}
			if events.settle != nil {
				if settlementUsage == nil {
					settlementUsage = map[string]any{}
				}
				events.settle(settlementUsage)
				if err := emit(map[string]any{}, nil, settlementUsage); err != nil {
					return err
				}
			}
			_, err := io.WriteString(w, "data: [DONE]\n\n")
			return err
		}
		var err error
		e, err = events.next()
		if err != nil {
			return err
		}
	}
	return io.ErrUnexpectedEOF
}

func (r *Runtime) finishUsage(report provider.UsageReport, usage protocol.Usage, known bool, err error, a *accountState, session, id string, admitted affinitySnapshot) (provider.UsageReport, error) {
	usage.ApplyTo(&report, known)
	if err != nil {
		report.Status = "incomplete"
		return report, err
	}
	report.Status = "ok"
	if report.FinishReason == "length" || report.FinishReason == "content_filter" {
		report.Status = "incomplete"
	}
	r.mu.Lock()
	a.Failures = 0
	a.LastUsed = nowSec()
	if session != "" {
		r.commitAffinity(session, id, admitted)
	}
	r.mu.Unlock()
	return report, nil
}
