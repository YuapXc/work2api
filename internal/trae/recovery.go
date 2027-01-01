package trae

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/httpx"
	"work2api/internal/statebackup"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

func (r *Runtime) sendPreparedChat(ctx context.Context, identity *auth.Auth, body []byte, console, desktop bool) (io.ReadCloser, int, []byte, http.Header, error, bool) {
	var connected, handshakeFailed atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			handshakeFailed.Store(err != nil && (transientConnectError(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)))
		},
	}
	stream, status, raw, headers, err := r.client(httptrace.WithClientTrace(ctx, trace)).ChatPreparedStreamWithHeaders(identity, body, console, desktop)
	var dial *net.OpError
	var dns *net.DNSError
	beforeSend := err != nil && ctx.Err() == nil && !connected.Load() && (handshakeFailed.Load() ||
		!errors.As(err, &dns) && errors.As(err, &dial) && dial.Op == "dial" && transientConnectError(dial))
	return stream, status, raw, headers, err, beforeSend
}

func transientConnectError(err error) bool {
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout() || httpx.ConnectionTimeout(err) || httpx.ConnectionRefused(err) || httpx.ConnectionReset(err)
}

func retryable(kind upstream.ErrKind) bool {
	return kind == upstream.ErrSoftRate || kind == upstream.ErrServer || kind == upstream.ErrSessionDead || kind == upstream.ErrPlanLimit || kind == upstream.ErrModelPlan || kind == upstream.ErrContextWindow
}

func retryAfter(value string, now time.Time) time.Duration {
	var delay time.Duration
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds > 86400 {
			seconds = 86400
		}
		delay = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		delay = at.Sub(now)
	}
	if delay < 0 {
		return 0
	}
	if delay > 24*time.Hour {
		delay = 24 * time.Hour
	}
	return delay
}

// Return a useful classification and numeric code, without echoing an upstream
// body that may contain credentials, signed links, or fragments of user input.
func rejectionError(kind upstream.ErrKind, status int, code int64, hint ...string) *provider.APIError {
	message, errorType := "Trae 上游拒绝请求", "upstream_error"
	switch kind {
	case upstream.ErrContextWindow:
		status, message, errorType = 400, "输入超出当前 Trae 账号可接受的窗口，请压缩上下文后重试", "context_length_exceeded"
	case upstream.ErrInputTooLarge:
		status, message, errorType = 400, "Trae 上游拒绝过大的输入，请压缩上下文或缩小请求", "context_length_exceeded"
	case upstream.ErrModelPlan:
		status, message, errorType = 403, "该模型不在当前 Trae 账号套餐权益内，请选择其他模型或有权账号", "model_unavailable"
	case upstream.ErrModelUnavailable:
		status, message, errorType = 400, "该模型不在当前 Trae 产品聊天通道可用，请刷新模型目录并选择可用模型", "model_unavailable"
	case upstream.ErrPlanLimit:
		status, message, errorType = 429, "Trae 账号的积分或模型配额不足，请等待额度恢复或使用其他有权账号", "quota_exceeded"
	case upstream.ErrChannelRejected:
		status, message, errorType = 429, "Trae 拒绝了当前调用入口（U002），无法据此判断账号额度，请稍后重试或更换渠道", "channel_rejected"
	case upstream.ErrSoftRate:
		status, message, errorType = 429, "Trae 上游限流，请稍后重试", "rate_limit_exceeded"
		if code == 4011 {
			message = "Trae 提示 AI 问答今日用量已达上限，可次日再试。若同账号在官方 IDE 中仍可调用，可在网关重新授权后用同一模型复测一次"
		}
	case upstream.ErrSessionDead:
		status, message, errorType = 503, "Trae 账号授权已失效，自动刷新未恢复，请重新授权", "account_unavailable"
	case upstream.ErrServer:
		status, message = 502, "Trae 上游服务暂不可用，请稍后重试"
	}
	if status < 400 || status > 599 {
		status = 502
	}
	if code != 0 {
		message += fmt.Sprintf("（上游 code=%d）", code)
	}
	if len(hint) > 0 && hint[0] != "" {
		message += "（" + hint[0] + "）"
	}
	e := provider.NewAPIError(status, message, errorType)
	if kind == upstream.ErrModelPlan || kind == upstream.ErrModelUnavailable || kind == upstream.ErrChannelRejected || kind == upstream.ErrSoftRate && code == 4011 {
		e.Body["error"].(map[string]any)["code"] = code
	}
	return e
}

type rateAsk struct {
	identity *auth.Auth
	at       time.Time
	idle     time.Duration
}

func (r *Runtime) rateAsked(id string, identity *auth.Auth) rateAsk {
	if identity.Variant != "cn" && identity.Variant != "solo" {
		return rateAsk{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if a := r.accounts[id]; a != nil && a.Identities[identity.Variant] == identity {
		ask := rateAsk{at: now, identity: identity}
		if !a.AskedAt.IsZero() {
			ask.idle = now.Sub(a.AskedAt)
		}
		a.AskedAt = now
		return ask
	}
	return rateAsk{}
}

func (r *Runtime) classifyRejection(id string, kind upstream.ErrKind, status int, code int64, ask rateAsk, headers http.Header, hint string) (error, time.Duration) {
	rejection := rejectionError(kind, status, code, hint)
	if kind != upstream.ErrSoftRate {
		return rejection, 0
	}
	delay := retryAfter(headers.Get("Retry-After"), time.Now())
	if delay == 0 {
		delay = time.Minute
	}
	if code != 4011 || ask.identity == nil {
		return rejection, delay
	}
	r.mu.Lock()
	a := r.accounts[id]
	long := false
	if a != nil && a.Identities[ask.identity.Variant] == ask.identity {
		if a.RateSince.IsZero() {
			a.RateSince, a.RateIdle = ask.at, ask.idle
		}
		long = time.Since(a.RateSince) >= 30*time.Minute || a.RateIdle >= 30*time.Minute
	}
	r.mu.Unlock()
	if long {
		detail := rejection.Body["error"].(map[string]any)
		detail["message"] = detail["message"].(string) + "。该账号已持续受限或在长时间空闲后仍受限"
	}
	if long && r.db != nil {
		settings, err := r.db.GetSettings()
		if err == nil && settings["trae_long_rate_cooldown"] == "1" {
			delay = max(delay, 30*time.Minute)
		}
	}
	return rejection, delay
}

func (r *Runtime) rateAnswered(id string, identity *auth.Auth) {
	if identity.Variant != "cn" && identity.Variant != "solo" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if a := r.accounts[id]; a != nil && a.Identities[identity.Variant] == identity {
		a.RateSince, a.RateIdle = time.Time{}, 0
	}
}

func (r *Runtime) forceRefresh(ctx context.Context, id string, identity *auth.Auth) error {
	if accountID(identity.UID) != id {
		return errors.New("Trae 账号授权已变更")
	}
	before, captured := identity.TryMaintenanceIdentity()
	err := r.refreshCredentials(ctx, identity, true)
	if err != nil && captured {
		r.observeMaintenance(identity, "auth", before, err)
	}
	return err
}

func (r *Runtime) setConsoleV3(a *accountState, model string, before taskRoute, identity *auth.Auth) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a.consoleV3[model] != before {
		return
	}
	if identity == nil {
		delete(a.consoleV3, model)
		return
	}
	if a.Identities[identity.Variant] != identity {
		return
	}
	if a.consoleV3 == nil {
		a.consoleV3 = make(map[string]taskRoute)
	}
	now := time.Now()
	if len(a.consoleV3) >= 256 {
		for k, route := range a.consoleV3 {
			if !now.Before(route.until) {
				delete(a.consoleV3, k)
			}
		}
	}
	if len(a.consoleV3) < 256 {
		a.consoleV3[model] = taskRoute{identity, now.Add(time.Hour)}
	}
}

func (r *Runtime) fallbackEnterprise(ctx context.Context, id string, identity *auth.Auth) bool {
	if !r.switchToConsumer(identity) {
		return false
	}
	if ctx.Err() == nil {
		_ = r.RefreshAccount(ctx, id)
		_ = r.refreshQuota(ctx, id, false)
	}
	return true
}

func (r *Runtime) invalidateConsoleRoute(identity *auth.Auth) {
	id := accountID(identity.UID)
	r.mu.Lock()
	a := r.accounts[id]
	if a == nil || a.Identities[identity.Variant] != identity {
		r.mu.Unlock()
		return
	}
	var siblings []*auth.Auth
	for product, candidate := range a.Identities {
		if candidate.EnterpriseConsole {
			siblings = append(siblings, candidate)
			delete(a.Catalogs, product)
			delete(a.CatalogTimes, product)
		}
	}
	a.mergeModels()
	a.Remaining, a.Total, a.Expiry = nil, nil, nil
	a.QuotaUnit, a.QuotaReset, a.QuotaUnlimited = "credits", nil, false
	a.CreditPackages, a.QuotaAt, a.QuotaProbeAt = nil, time.Time{}, time.Time{}
	if a.CooldownKind == upstream.ErrPlanLimit {
		a.Cooldown, a.CooldownKind = time.Time{}, upstream.ErrNone
	}
	r.mu.Unlock()
	for _, candidate := range siblings {
		if _, err := candidate.FallbackToConsumer(); err != nil {
			log.Printf("trae console fallback persistence failed: %T", err)
		}
	}
}

func (r *Runtime) switchToConsumer(identity *auth.Auth) bool {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	leave := statebackup.Enter()
	defer leave()
	r.mu.Lock()
	a := r.accounts[accountID(identity.UID)]
	current := a != nil && a.Identities[identity.Variant] == identity
	r.mu.Unlock()
	if !current && identity.FilePath != "" {
		return false
	}
	changed, saveErr := identity.FallbackToConsumer()
	if !changed {
		return false
	}
	if saveErr != nil {
		log.Printf("trae console fallback persistence failed: %T", saveErr)
	}
	if current {
		r.invalidateConsoleRoute(identity)
	}
	return true
}

type channelKey struct {
	identity *auth.Auth
	model    string
}

// U002 is an entry refusal, not an account quota or a model entitlement.
func (a *accountState) denyChannel(identity *auth.Auth, model string) {
	if identity.EnterpriseConsole || identity.EnterpriseID != "" || identity.Variant != "cn" && identity.Variant != "solo" {
		return
	}
	now := time.Now()
	if a.channelDenials == nil {
		a.channelDenials = make(map[channelKey]time.Time)
	}
	for k, until := range a.channelDenials {
		if !now.Before(until) {
			delete(a.channelDenials, k)
		}
	}
	key := channelKey{identity, strings.ToLower(model)}
	if len(a.channelDenials) < 256 || !a.channelDenials[key].IsZero() {
		a.channelDenials[key] = now.Add(time.Minute)
	}
}

type modelAccess struct {
	ready, plan  bool
	channelUntil time.Time
}

func (a *accountState) modelAccess(model string, image bool, now time.Time, authorized func(*auth.Auth) bool) modelAccess {
	var access modelAccess
	identity, _ := a.modelIdentityFor(model, image, func(candidate *auth.Auth) bool {
		if !authorized(candidate) {
			return false
		}
		return access.allow(a, candidate, model, now)
	})
	if identity != nil {
		return modelAccess{ready: true}
	}
	return access
}

func (access *modelAccess) allow(a *accountState, identity *auth.Auth, model string, now time.Time) bool {
	if len(a.ModelCooldowns) == 0 && len(a.channelDenials) == 0 {
		return true
	}
	key := strings.ToLower(model)
	until := a.channelDenials[channelKey{identity, key}]
	if plan := a.ModelCooldowns[identity][key]; now.Before(plan) && !plan.Before(until) {
		access.plan = true
		return false
	}
	if !now.Before(until) {
		return true
	}
	if access.channelUntil.IsZero() || until.Before(access.channelUntil) {
		access.channelUntil = until
	}
	return false
}

func (r *Runtime) modelIdentityAvailableLocked(a *accountState, identity *auth.Auth, model string) bool {
	var access modelAccess
	return r.identityAvailableLocked(identity) && access.allow(a, identity, model, time.Now())
}

func (r *Runtime) coolRejection(id, model string, identity *auth.Auth, kind upstream.ErrKind, delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.accounts[id]
	if a == nil || a.Identities[identity.Variant] != identity {
		return
	}
	if kind == upstream.ErrChannelRejected {
		a.denyChannel(identity, model)
		return
	}
	if kind != upstream.ErrModelPlan {
		a.coolLocked(kind, delay)
		return
	}
	if a.ModelCooldowns == nil {
		a.ModelCooldowns = map[*auth.Auth]map[string]time.Time{}
	}
	if a.ModelCooldowns[identity] == nil {
		a.ModelCooldowns[identity] = map[string]time.Time{}
	}
	values := a.ModelCooldowns[identity]
	now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	for key, until := range values {
		if !now.Before(until) {
			delete(values, key)
		}
	}
	if len(values) >= 256 {
		var oldest string
		var at time.Time
		for key, until := range values {
			if at.IsZero() || until.Before(at) {
				oldest, at = key, until
			}
		}
		delete(values, oldest)
	}
	until := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	if !identity.EnterpriseConsole && !upstream.IsIntlVariant(identity.Variant) {
		until = now.Add(6 * time.Hour)
	}
	values[strings.ToLower(model)] = until
}

func (r *Runtime) beforeStreamRetry(ctx context.Context, ref provider.AccountRef, identity *auth.Auth, model string, attempt int) error {
	delay := [2]int{400, 1200}[attempt] + rand.IntN(200)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(delay) * time.Millisecond):
	}
	r.mu.Lock()
	a := r.accounts[ref.LocalID]
	allowed := a != nil && a.Enabled && a.Identities[identity.Variant] == identity && r.modelIdentityAvailableLocked(a, identity, model)
	if allowed {
		allowed = false
		for _, entry := range a.Catalogs[identity.Variant] {
			if entry.MatchesID(model) {
				allowed = true
				break
			}
		}
	}
	r.mu.Unlock()
	if !allowed {
		return provider.NewAPIError(403, "账号已变更，请重新发起请求", "account_unavailable")
	}
	return provider.CheckDispatch(ctx, ref, "trae/"+model)
}
