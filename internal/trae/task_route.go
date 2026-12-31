package trae

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/streamwatch"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

type taskRoute struct {
	identity *auth.Auth
	until    time.Time
}

type taskAttempt struct {
	before          taskRoute
	attempted       bool
	contextRejected bool
	preferred       bool
	refusal         error
	channelRejected bool
	stream          io.ReadCloser
	events          *eventReader
	first           *upstream.SOLOEvent
	watch           *streamwatch.Watch
}

var taskAccountRefusal = regexp.MustCompile(`(?i)not ?log(ged)? ?in|unauthori[sz]ed|token (is )?(expired|invalid)|jwt|未登录|登录(已)?(过期|失效)|quota|credit|insufficient|exceed|limit|额度|积分|次数|上限|用完`)

func (t *taskAttempt) rejectHTTP(status int, raw []byte) {
	if status == http.StatusRequestEntityTooLarge {
		t.reject(status, 0, upstream.ErrInputTooLarge)
		return
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	detail := asBillingMap(asBillingMap(doc["ResponseMetadata"])["Error"])
	if detail == nil {
		detail = asBillingMap(doc["error"])
	}
	if detail == nil {
		detail = doc
	}
	message := taskField(detail, "message", "msg", "Message")
	if message == "" {
		message = taskField(doc, "message", "msg", "Message", "error")
	}
	code := billingField(detail, "code", "Code", "biz_code")
	if code == nil {
		code = billingField(doc, "code", "biz_code")
	}
	if code == nil {
		if status != 401 && status != 429 && upstream.MsgIndicatesInputTooLarge(message) {
			t.reject(status, 0, upstream.ErrInputTooLarge)
		}
		return
	}
	kind := upstream.Classify(status, string(raw))
	if kind == upstream.ErrNone || kind == upstream.ErrClient || status != 401 && (*code == 4026 || *code == 4011) {
		kind = (&upstream.SOLOStreamError{Code: int64(*code), Msg: message}).Kind()
	}
	if status == 403 && taskAccountRefusal.MatchString(message) && kind != upstream.ErrContextWindow && kind != upstream.ErrInputTooLarge && kind != upstream.ErrChannelRejected {
		return
	}
	t.reject(status, int64(*code), kind)
}
func (t *taskAttempt) reject(status int, code int64, kind upstream.ErrKind) {
	if kind == upstream.ErrChannelRejected {
		t.channelRejected = true
		t.refusal = rejectionError(kind, status, code)
		return
	}
	if kind == upstream.ErrContextWindow || kind == upstream.ErrInputTooLarge {
		t.contextRejected = true
		t.refusal = rejectionError(kind, status, code)
		return
	}
	switch code {
	case 0, 200, 401, 1001, 4011, 429, 1005, 4008:
		return
	}
	if status >= 500 || status == 401 || status == 429 || status == 402 || kind == upstream.ErrSessionDead || kind == upstream.ErrSoftRate || kind == upstream.ErrServer {
		return
	}
	if status < 400 {
		status = 400
	}
	t.refusal = rejectionError(kind, status, code)
}

func (t *taskAttempt) open(ctx context.Context, r *Runtime, request *http.Request, tools taskTools) {
	streamwatch.StartAttempt(ctx)
	resp, err := r.client(ctx).StreamHTTP.Do(request)
	if err != nil {
		streamwatch.AttemptResult(ctx, 0)
		return
	}
	status := resp.StatusCode
	streamwatch.AttemptHeaders(ctx, status, resp.Header)
	streamwatch.AttemptResult(ctx, status)
	if status < 200 || status >= 300 || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		raw, readErr := streamwatch.ReadAndCloseErrorBody(ctx, resp.Body)
		if readErr == nil {
			t.rejectHTTP(status, raw)
		}
		return
	}
	watch := streamwatch.NewWatch(resp.Body, ctx, 300*time.Second, 0)
	events := newEvents(watch.Reader(resp.Body))
	events.task = &taskStream{tools: tools, body: resp.Body, ctx: ctx}
	for {
		e, err := events.next()
		if err != nil {
			break
		}
		watch.SetIdle(120 * time.Second)
		if e.Event == "error" {
			kind := (&upstream.SOLOStreamError{Code: e.ErrorCode, Msg: e.ErrorMessage}).Kind()
			t.reject(status, e.ErrorCode, kind)
			if t.refusal == nil && (events.task.usage != nil || len(events.task.order) > 0) {
				t.refusal = rejectionError(kind, status, e.ErrorCode)
			}
			break
		}
		if e.Event == "done" {
			break
		}
		if e.Response != "" || e.Reasoning != "" || len(e.ToolCalls) > 0 {
			t.first, t.events, t.watch, t.stream = e, events, watch, resp.Body
			return
		}
	}
	// Tool frames can be filtered before delivery, even on a billed turn.
	// Preserve the usage and prevent the caller from replaying it as empty.
	if events.task.usage != nil || len(events.task.order) > 0 {
		t.events = events
		if t.refusal == nil {
			t.refusal = provider.NewAPIError(502, "Trae 任务接口未返回有效回复", "upstream_error")
		}
	}
	watch.Close()
	resp.Body.Close()
}

func (t *taskAttempt) try(ctx context.Context, r *Runtime, ref provider.AccountRef, a *accountState, identity *auth.Auth, info upstream.ModelInfo, model, conv string, body map[string]any, attempt *int) error {
	if t.attempted || !t.preferred && *attempt >= 2 {
		return nil
	}
	if identity.EnterpriseConsole || identity.EnterpriseID != "" || identity.Variant != "cn" && identity.Variant != "solo" {
		return nil
	}
	t.attempted = true
	prompt, system, tools := taskPrompt(body)
	if prompt == "" {
		return nil
	}
	effort, _ := info.NativeEffort(protocol.ExplicitReasoningEffort(body))
	req, err := taskRequest(identity, info.ID, conv, effort, prompt, system, tools)
	if err != nil {
		return err
	}
	if !t.preferred {
		if err := provider.CheckDispatch(ctx, ref, "trae/"+model); err != nil {
			return err
		}
	}
	r.mu.Lock()
	current := r.accounts[ref.LocalID] == a && a.Enabled && a.Identities[identity.Variant] == identity
	t.before = a.task
	r.mu.Unlock()
	if !current {
		if t.preferred {
			return provider.ErrMaintenancePaused
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !t.preferred {
		*attempt++
	}
	t.open(ctx, r, req, tools)
	if ctx.Err() != nil {
		if t.stream != nil {
			t.watch.Close()
			t.stream.Close()
		}
		return ctx.Err()
	}
	if t.channelRejected {
		r.coolRejection(ref.LocalID, model, identity, upstream.ErrChannelRejected, 0)
		return nil
	}
	if t.contextRejected || t.events != nil || !t.preferred {
		return nil
	}
	r.mu.Lock()
	if t.refusal == nil && r.accounts[ref.LocalID] == a && a.Identities[identity.Variant] == identity && a.task == t.before {
		a.task = taskRoute{}
	}
	r.mu.Unlock()
	if *attempt >= 2 {
		if t.refusal != nil {
			return t.refusal
		}
		return provider.NewAPIError(502, "Trae 任务接口未返回有效回复，已达尝试上限", "upstream_error")
	}
	*attempt++
	return provider.CheckDispatch(ctx, ref, "trae/"+model)
}
