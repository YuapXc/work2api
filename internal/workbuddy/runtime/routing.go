package runtime

import (
	"context"
	"errors"
	"log"
	"maps"
	"math"
	"strconv"
	"strings"
	"work2api/internal/core/provider"
	"work2api/internal/requestdiag"
	"work2api/internal/streamwatch"
	"work2api/internal/taskguard"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/pool"
	"work2api/internal/workbuddy/siterouting"
	"work2api/internal/workbuddy/upstream"
)

type apiError = provider.APIError

var errBody = provider.NewAPIError

func (o *Runtime) ModelCooldownUntil(uid, model string) float64 {
	o.CooldownMu.Lock()
	defer o.CooldownMu.Unlock()
	e, ok := o.Cooldowns[uid+"|"+model]
	if !ok {
		return 0
	}
	if e.Until <= nowSec() {
		delete(o.Cooldowns, uid+"|"+model)
		return 0
	}
	return e.Until
}

func (o *Runtime) MarkDailyModelLimit(acc *pool.Account, model string, raw []byte) bool {
	reset, reason, ok := DailyModelLimit(raw, 0)
	if !ok {
		return false
	}
	o.CooldownMu.Lock()
	o.Cooldowns[acc.UID+"|"+model] = CooldownEntry{Until: reset, Reason: reason}
	o.CooldownMu.Unlock()
	_ = o.db.SetModelCooldown(acc.UID, model, reset, reason)
	return true
}

// PenalizeAccount 对失败请求做统一处置：先看是否 6004 每日模型上限（有明确重置墙钟，
// 走 (账号,模型) 冷却），否则按错误分类表决定 禁用 / (账号,模型)负缓存 / 账号冷却 /
// 不罚（fail-fast 与 client）。返回的 ErrAction 由调用方据 Rotate/FailFast 决定是否换号。
// 这是账号池处罚的**唯一权威点**：handler 侧的错误日志一律 updatePool:false。

func (o *Runtime) PenalizeAccount(acc *pool.Account, model string, ue *upstream.UpstreamError) ErrAction {
	return o.penalizeAccount(acc, model, ue, o.Manager(acc.UID))
}

func (o *Runtime) penalizeAccount(acc *pool.Account, model string, ue *upstream.UpstreamError, mgr *credentials.Manager) ErrAction {
	// 6004 每日模型上限：上游给了明确重置时间，按 (账号,模型) 冷却到该时刻。
	if o.MarkDailyModelLimit(acc, model, ue.Raw) {
		return ErrAction{Rotate: true, ModelScoped: true, Reason: "该模型今日已达上限"}
	}
	now := nowSec()
	kind := ClassifyUpstream(ue.StatusCode, ue.Raw, ue.Header)
	act := ActionFor(kind, ue.Raw, ue.Header, now)
	if kind == ErrModelOffline && o.Catalog != nil && o.Manager(acc.UID) == mgr {
		retired, _, _ := upstream.OfflineModel(ue.Raw)
		if retired == "" {
			retired = model
		}
		o.Catalog.SetModelOffline(acc.UID, retired, true)
	}
	switch {
	case act.Disable:
		if !o.authorizationInvalid(acc.UID) {
			o.Pool.SetEnabled(acc.UID, false, act.Reason)
		}
	case act.ModelScoped && act.Cooldown > 0:
		o.AccountMu.Lock()
		defer o.AccountMu.Unlock()
		if o.Manager(acc.UID) != mgr {
			return act
		}
		until := now + act.Cooldown
		o.CooldownMu.Lock()
		o.Cooldowns[acc.UID+"|"+model] = CooldownEntry{Until: until, Reason: act.Reason}
		o.CooldownMu.Unlock()
		_ = o.db.SetModelCooldown(acc.UID, model, until, act.Reason)
	case act.FailFast:
		// 请求自身的问题：不罚号、不换号，透传原文
	case kind == ErrHardCredit && act.Cooldown > 0:
		if o.Manager(acc.UID) == mgr {
			revision := o.Pool.OnCreditExhaustion(acc.UID, act.Cooldown)
			if ue.StatusCode == 402 || BusinessCode(string(ue.Raw), "14018") {
				o.queueCreditRecheck(acc, mgr, revision)
			}
		}
	case act.Cooldown > 0:
		o.Pool.OnFailure(acc.UID, act.Cooldown)
	default:
		// client / none：只换号不罚
	}
	return act
}

func (o *Runtime) ModelAccountUIDs(model string) (map[string]bool, *apiError) {
	entry, ready := o.Catalog.CachedModel(model)
	if !ready {
		return nil, errBody(503, "模型目录尚未就绪，请稍后重试或在管理端刷新模型目录", "model_unavailable")
	}
	if entry == nil {
		return nil, errBody(400, "模型 "+model+" 不在当前模型目录中，请检查模型名或刷新模型目录", "invalid_request_error")
	}
	return o.ModelEntryAccountUIDs(entry), nil
}

func (o *Runtime) ModelEntryAccountUIDs(entry map[string]any) map[string]bool {
	out := map[string]bool{}
	if uids, ok := entry["account_uids"].([]string); ok {
		for _, u := range uids {
			out[u] = true
		}
		return out
	}
	profiles := map[string]bool{}
	if ps, ok := entry["profiles"].([]string); ok {
		for _, p := range ps {
			profiles[p] = true
		}
	}
	for _, a := range o.Pool.Accounts() {
		if profiles[a.Profile] {
			out[a.UID] = true
		}
	}
	return out
}

// pickAccountFor returns the account picker entry point for a principal.
// Portal principals schedule ONLY inside their shared-group scope (HANDOFF §7
// 池隔离): failure/rotation/cooldowns stay within that candidate set and can
// never fall back to the private pool.

func (o *Runtime) PickAccount(model, sessionKey string) (*pool.Account, *apiError) {
	return o.PickAccountExcluding(model, sessionKey, nil)
}

// PickAccountExcluding is PickAccount with a set of already-tried UIDs removed
// from the ready candidates, so failover can rotate through fresh accounts until
// the candidate set is exhausted. tried nil = first pick (no exclusions).

func (o *Runtime) PickAccountExcluding(model, sessionKey string, tried map[string]bool) (*pool.Account, *apiError) {
	return o.PickAccountExcludingIn(model, sessionKey, tried, nil)
}

// PickAccountExcludingIn is PickAccountExcluding with an optional UID scope
// (nil = whole pool). Portal principals pass AccountScope so neither the
// initial pick nor any failover rotation can leave the shared pool (HANDOFF
// §7 池隔离).

func (o *Runtime) PickAccountExcludingIn(model, sessionKey string, tried map[string]bool, scope map[string]bool) (*pool.Account, *apiError) {
	if scope != nil {
		return o.PickInScope(model, sessionKey, tried, scope)
	}
	allowed, aerr := o.ModelAccountUIDs(model)
	if aerr != nil {
		return nil, aerr
	}
	privateOnly, err := o.db.PrivatePoolExcludedUIDs()
	if err != nil {
		return nil, errBody(503, "账号权限查询失败", "server_error")
	}
	for uid := range privateOnly {
		delete(allowed, uid)
	}
	if allowed != nil && len(allowed) == 0 {
		return nil, errBody(503, "模型 "+model+" 当前没有可调用账号，请检查账号状态或刷新模型目录", "model_unavailable")
	}
	ready := map[string]bool{}
	now := nowSec()
	for uid := range allowed {
		if tried[uid] || o.authorizationInvalid(uid) {
			continue
		}
		if o.ModelCooldownUntil(uid, model) <= now {
			ready[uid] = true
		}
	}
	if len(allowed) > 0 && len(ready) == 0 {
		return nil, o.accountUnavailable(model, allowed, tried)
	}

	// 会话粘性：此前绑定的账号若仍可用（在候选集、未模型冷却、账号冷却≤30s、启用、
	// 且本轮未试过），直接复用以保住上游 prompt cache 命中；否则解粘回池按权重重选并重绑。
	if sessionKey != "" {
		if uid := o.Sessions.Lookup(sessionKey); uid != "" && !tried[uid] {
			if ready[uid] {
				if a := o.Pool.Get(uid); a != nil && o.ModelCallable(a, model) && a.CooldownUntil-now <= SessionStickyMaxCooldown {
					return o.PreferDomesticSession(model, sessionKey, a, ready, o.ModelCostByUID(model, ready), o.ExpiryWindowDays()), nil
				}
			}
			o.Sessions.Unbind(sessionKey)
		}
	}
	acc := o.pickModel(model, ready, o.ModelCostByUID(model, ready), o.ExpiryWindowDays())
	if acc == nil {
		return nil, o.accountUnavailable(model, allowed, tried)
	}
	if acc.CooldownUntil-now > SessionStickyMaxCooldown {
		return nil, o.accountUnavailable(model, allowed, tried)
	}
	if sessionKey != "" {
		o.Sessions.Bind(sessionKey, acc.UID)
	}
	return acc, nil
}

// PickInScope is the scoped candidate filter (portal shared pool): the same
// pick pipeline but candidates ∩ scope from the start, so a portal request
// never touches a private account — including via failover rotation.

func (o *Runtime) PickInScope(model, sessionKey string, tried map[string]bool, scope map[string]bool) (*pool.Account, *apiError) {
	allowed, aerr := o.ModelAccountUIDs(model)
	if aerr != nil {
		return nil, aerr
	}
	if len(allowed) == 0 {
		return nil, errBody(503, "模型 "+model+" 当前授权范围内没有可用账号", "model_unavailable")
	}
	for uid := range allowed {
		if !scope[uid] {
			delete(allowed, uid)
		}
	}
	ready := map[string]bool{}
	now := nowSec()
	for uid := range allowed {
		if tried[uid] || !scope[uid] {
			continue
		}
		if account := o.Pool.Get(uid); account == nil || !account.Enabled || o.authorizationInvalid(uid) {
			continue
		}
		if o.ModelCooldownUntil(uid, model) <= now {
			ready[uid] = true
		}
	}
	if len(ready) == 0 {
		return nil, o.accountUnavailable(model, allowed, tried)
	}

	if sessionKey != "" {
		if uid := o.Sessions.Lookup(sessionKey); uid != "" {
			if ready[uid] {
				if a := o.Pool.Get(uid); a != nil && o.ModelCallable(a, model) && a.CooldownUntil-now <= SessionStickyMaxCooldown {
					return o.PreferDomesticSession(model, sessionKey, a, ready, o.ModelCostByUID(model, ready), o.ExpiryWindowDays()), nil
				}
			}
			o.Sessions.Unbind(sessionKey)
		}
	}
	acc := o.pickModel(model, ready, o.ModelCostByUID(model, ready), o.ExpiryWindowDays())
	if acc == nil {
		return nil, o.accountUnavailable(model, allowed, nil)
	}
	if acc.CooldownUntil-now > SessionStickyMaxCooldown {
		return nil, o.accountUnavailable(model, allowed, tried)
	}
	if sessionKey != "" {
		o.Sessions.Bind(sessionKey, acc.UID)
	}
	return acc, nil
}

// ModelCostByUID uses each account's own quote, retaining unknown costs as
// unknown. Disabling cost preference does not revoke a free entitlement.
func (o *Runtime) ModelCostByUID(model string, ready map[string]bool) map[string]float64 {
	settings, _ := o.db.GetSettings()
	if v, ok := settings["cost_aware_routing"]; ok && v != "1" {
		return nil
	}
	out := map[string]float64{}
	for _, a := range o.Pool.Accounts() {
		if !ready[a.UID] {
			continue
		}
		if c := o.Catalog.AccountCost(a.Profile, a.UID, model); c != nil {
			out[a.UID] = *c
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ExpiryWindowDays is the configured look-ahead (setting expiry_priority_days)
// for soon-to-expire credit prioritization in Pick; falls back to the pool
// default on a missing/invalid value. Cheap now that GetSettings is memoized.

func (o *Runtime) ExpiryWindowDays() float64 {
	settings, _ := o.db.GetSettings()
	if v, ok := settings["expiry_priority_days"]; ok {
		if d, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && d > 0 {
			return d
		}
	}
	return pool.DefaultExpiryWindowDays
}

func (o *Runtime) EnhanceBody(body map[string]any) map[string]any { return o.enhanceBody(body) }

func (o *Runtime) OpenUpstream(ctx context.Context, acc *pool.Account, body map[string]any, model, sessionKey string, sink func(string) error, onRetryFail func(*pool.Account, *upstream.UpstreamError)) (*pool.Account, error) {
	return o.OpenUpstreamScoped(ctx, acc, body, model, sessionKey, sink, onRetryFail, nil)
}

func (o *Runtime) OpenUpstreamScoped(ctx context.Context, acc *pool.Account, body map[string]any, model, sessionKey string, sink func(string) error, onRetryFail func(*pool.Account, *upstream.UpstreamError), scope map[string]bool) (served *pool.Account, callErr error) {
	defer func() {
		if scope != nil {
			if ue, ok := callErr.(*upstream.UpstreamError); ok {
				copyErr := *ue
				copyErr.Raw = []byte(`{"error":{"message":"共享上游暂不可用，请稍后重试","type":"upstream_error"}}`)
				if IsChannelDenied(ue.StatusCode, string(ue.Raw)) {
					copyErr.Raw = []byte(`{"code":11128,"error":{"message":"上游未接受本次请求，兼容恢复未成功，请调整请求或稍后重试","type":"channel_rejected","code":11128}}`)
				}

				callErr = &copyErr
			}
		}
	}()
	const maxFailoverAttempts = 5
	ctx = context.WithValue(ctx, recoveryBudgetKey{}, &recoveryBudget{remaining: maxFailoverAttempts})
	tried := map[string]bool{}
	compatTries := 0
	compatUID := ""
	compatLevel := 0
	requestCompatLevel := 0
	imageRecoveryStage := 0
	cutRetried := false
	var candidates [3]struct {
		body           map[string]any
		matched, ready bool
	}
	compatibleBody := func(level int) (map[string]any, bool) {
		candidate := &candidates[level]
		if !candidate.ready {
			candidate.body, candidate.matched = ChannelCompatibilityBody(body, level)
			candidate.ready = true
		}
		return candidate.body, candidate.matched
	}
	originalBody := body
	var fingerprint string
	getFingerprint := func() string {
		if fingerprint == "" {
			if imageRecoveryStage == 0 {
				normalized, _ := compatibleBody(2)
				fingerprint = compatibilityFingerprint(normalized)
			} else {
				fingerprint = CompatibilityFingerprint(originalBody)
			}
		}
		return fingerprint
	}
	maxCompatLevel := 1
	if o.cfg.ChannelMetadataCompat {
		maxCompatLevel = 2
	}
	for attempt := 0; ; attempt++ {

		SessionPhase(ctx, false)
		call, tracked := ctx.Value(SessionCallKey{}).(*SessionCall)
		if selectAccount := provider.CurrentInvocation(ctx).Select; selectAccount != nil || tracked {
			leased := selectAccount != nil
			for revisionRetry := 0; ; revisionRetry++ {
				selection := &SessionSelection{Key: sessionKey}
				selection.Call, _ = ctx.Value(SessionCallKey{}).(*SessionCall)
				choose, chooseErr := o.AccountSelector(model, acc.UID, tried, scope, selection)
				if chooseErr != nil {
					return acc, chooseErr
				}
				var selected *pool.Account
				var selectErr error
				if leased {
					ref, err := selectAccount(ctx, func(busy map[string]bool) (provider.AccountRef, error) {
						a, e := choose(busy)
						if e != nil {
							return provider.AccountRef{}, e
						}
						if a == nil {
							return provider.AccountRef{}, nil
						}
						return provider.AccountRef{Provider: "workbuddy", LocalID: a.UID}, nil
					})
					selectErr = err
					if ref.Provider == "workbuddy" {
						selected = o.Pool.Get(ref.LocalID)
					}
				} else {
					var aerr *apiError
					selected, aerr = choose(map[string]bool{})
					if aerr != nil {
						selectErr = aerr
					}
				}
				if selectErr != nil {
					return acc, selectErr
				}
				if selected == nil && !leased && revisionRetry < 3 {
					continue
				}
				acc = selected
				if acc == nil {
					return acc, errBody(503, "账号暂不可用", "model_unavailable")
				}
				// A private account may be moved to shared-only while this request
				// waits. Recheck ownership after waiting, before reading credentials.
				if scope == nil {
					excluded, err := o.db.PrivatePoolExcludedUIDs()
					if err != nil {
						return acc, errBody(503, "账号权限查询失败", "server_error")
					}
					if excluded[acc.UID] {
						if selection.Action == "switch" || selection.Action == "reselect" {
							o.Sessions.Reject(selection.Key, selection.Version)
						}
						return acc, errBody(403, "账号使用范围已变更，请重新请求", "permission_error")
					}
				}
				if validate := provider.CurrentInvocation(ctx).Check; validate != nil {
					if aerr := validate(ctx, provider.AccountRef{Provider: "workbuddy", LocalID: acc.UID}, model); aerr != nil {
						if selection.Action == "switch" || selection.Action == "reselect" {
							o.Sessions.Reject(selection.Key, selection.Version)
						}
						return acc, aerr
					}
				}
				// Catalog prices can change while this request is queued. Recheck
				// outside admission's mutex before consuming a manual preference.
				if selection.Action == "switch" || selection.Action == "reselect" {
					fresh := o.ModelCostByUID(model, map[string]bool{selection.Baseline: true, selection.Target: true})
					base, baseOK := fresh[selection.Baseline]
					target, targetOK := fresh[selection.Target]
					if !baseOK || !targetOK || base < 0 || target < 0 || math.IsNaN(base) || math.IsNaN(target) || math.IsInf(base, 0) || math.IsInf(target, 0) || target > base+1e-9 {
						o.Sessions.Reject(selection.Key, selection.Version)
						if revisionRetry >= 3 {
							return acc, errBody(503, "会话账号调整频繁，请重试", "session_routing_changed")
						}
						continue
					}
				}
				if o.Sessions.Commit(selection, acc.UID) {
					break
				}
				if revisionRetry >= 3 {
					return acc, errBody(503, "会话账号调整频繁，请重试", "session_routing_changed")
				}
			}

			if sessionKey != "" && !tracked {
				o.Sessions.Bind(sessionKey, acc.UID)
			}
		}
		// A balance or catalog refresh may have revoked the free entitlement
		// since selection. Never dispatch an exhausted account on a paid model.
		if !o.ModelCallable(acc, model) {
			return acc, errBody(503, "账号当前无法调用此模型，请刷新账号或模型状态后重试", "model_unavailable")
		}
		SessionPhase(ctx, true)
		tried[acc.UID] = true
		// A verified rejection may activate a request-local template adaptation.
		// Account changes must preserve that adaptation, not spend the remaining
		// budget resending the already-rejected original template. No region gate.
		streamwatch.StartAttempt(ctx)
		attemptBody := body
		level := 0
		if o.cfg.ChannelIdentityCompat && nativeMessagesEndpoint(acc.Profile, model) == "" {
			level = o.Sessions.Compatibility(sessionKey, acc.UID, maxCompatLevel, getFingerprint)
			level = max(level, requestCompatLevel)
			if acc.UID == compatUID {
				level = compatLevel
			}
			if level > 0 {
				var matched bool
				attemptBody, matched = compatibleBody(level)
				if !matched {
					level = 0
					attemptBody = body
				}
			}
		}
		compatUID, compatLevel = "", 0
		if d := requestdiag.Diagnostic(ctx); d != nil {
			d.FinishReason, d.ErrorKind, d.Started = "", "", false
			d.EffectiveLimits = requestdiag.OutputLimits(attemptBody)
			d.Compatibility = CompatibilityName(level)
			d.BillingDomain = siterouting.ProfileSite(acc.Profile)
			d.BillingCoefficient = o.Catalog.AccountCost(acc.Profile, acc.UID, model)
		}
		attemptManager := o.Manager(acc.UID)
		started, err := o.RunOnce(ctx, acc, attemptBody, sink)
		if d := requestdiag.Diagnostic(ctx); d != nil {
			d.ErrorKind = DiagnosticErrorKind(ctx, err)
		}
		if err == nil {
			saved := ""
			if sessionKey != "" && level > 0 {
				saved = getFingerprint()
			}
			o.Sessions.RememberCompatibility(sessionKey, acc.UID, saved, level)
		}
		ue, upstreamErr := err.(*upstream.UpstreamError)
		denied := upstreamErr && IsChannelDenied(ue.StatusCode, string(ue.Raw))
		if denied && started {
			o.Sessions.unbindAttempt(sessionKey, acc.UID, call)
		}

		o.Sessions.attemptOutcome(ctx, acc.UID, err, started)
		status := 200
		if ue, ok := err.(*upstream.UpstreamError); ok {
			status = ue.StatusCode
		}
		streamwatch.AttemptResult(ctx, status)
		if err == nil {
			if o.Catalog != nil && o.Manager(acc.UID) == attemptManager {
				o.Catalog.SetModelOffline(acc.UID, model, false)
			}
			return acc, nil
		}
		if errors.Is(err, streamwatch.ErrResponseTooLarge) || errors.Is(err, taskguard.ErrPanic) {
			return acc, err
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return acc, err
		}
		if aerr, ok := err.(*apiError); ok && (aerr.Status == 429 || aerr.Status == 401 || aerr.Status == 403) {
			return acc, err
		}
		if upstreamErr && ue.StatusCode == 429 && ClassifyUpstream(ue.StatusCode, ue.Raw, ue.Header) == ErrModelQueue {
			queued := errBody(429, "WorkBuddy 模型正在排队，请稍后重试或选择其他模型", "upstream_queued")
			if seconds, ok := ParseRetryAfter(ue.Header, nowSec()); ok && seconds > 0 && seconds < 7*86400 {
				queued.RetryAfter = int(math.Ceil(seconds))
			}
			return acc, queued
		}
		if upstreamErr && ue.ToolArgumentsLoop {
			return acc, err
		}
		if upstreamErr && ue.ToolCallCut {
			if started || cutRetried || attempt+1 >= maxFailoverAttempts || !recoveryAvailable(ctx) || provider.CurrentInvocation(ctx).Diagnostic {
				return acc, err
			}
			cutRetried = true
			compatUID, compatLevel = acc.UID, level
			delete(tried, acc.UID)
			continue
		}
		if started {
			if upstreamErr {
				switch ClassifyUpstream(ue.StatusCode, ue.Raw, ue.Header) {
				case ErrEmptyText, ErrModelState, ErrImageInvalid:
					return acc, err
				case ErrModelBlocked, ErrModelProvider, ErrModelRate, ErrModelOffline:
					o.penalizeAccount(acc, model, ue, attemptManager)
					return acc, err
				}
				if denied || (nativeMessagesEndpoint(acc.Profile, model) != "" && BusinessCode(string(ue.Raw), "11159")) {
					return acc, err
				}
			}
			// Transport failures do not establish account failure; never replay started output.
			if !transportFailure(err) {
				o.Pool.OnFailure(acc.UID, CooldownSoft)
			}
			return acc, err
		}
		if !upstreamErr {
			// Fail transport errors without penalizing accounts or replaying the request.
			if !transportFailure(err) {
				o.Pool.OnFailure(acc.UID, CooldownSoft)
			}
			return acc, err
		}
		// Recover only explicit 11135 errors before any output. Never penalize an
		// account or cache this request-local, lossy fallback.
		if nativeMessagesEndpoint(acc.Profile, model) == "" && imageRecoveryStage < 2 && ue.StatusCode == 400 && BusinessCode(string(ue.Raw), "11135") && attempt+1 < maxFailoverAttempts && recoveryAvailable(ctx) {
			var reduced map[string]any
			fixed, count := 0, 0
			mode := "partial"
			// Reserve room for the full fallback rather than spend the final
			// dispatch on a partial repair that cannot recover unknown bad URLs.
			if imageRecoveryStage == 0 && attempt+2 < maxFailoverAttempts && recoveryAvailable(ctx, 2) {
				reduced, fixed, count = locallyCompatibleImages(body, ue.Raw)
				imageRecoveryStage = 1
			}
			if fixed+count == 0 {
				reduced, count = withoutRequestImages(body)
				imageRecoveryStage, mode = 2, "all"
			}
			if fixed+count > 0 {
				body = reduced
				for i := range candidates {
					candidates[i].ready = false
				}
				compatUID, compatLevel = acc.UID, level
				delete(tried, acc.UID)
				if d := requestdiag.Diagnostic(ctx); d != nil {
					d.ImagesRemoved += count
					d.ImagesRepaired += fixed
					d.ImageRecovery = mode
				}
				log.Printf("图片恢复: model=%s mode=%s repaired=%d removed=%d attempt=%d", model, mode, fixed, count, attempt+1)
				continue
			}
		}
		if denied {
			requestCompatLevel = max(requestCompatLevel, level)
			_, identityMatch := compatibleBody(1)
			_, metadataMatch := compatibleBody(2)
			log.Printf("渠道拒绝诊断: profile=%s model=%s compatibility=%s compat_enabled=%t metadata_enabled=%t identity_match=%t metadata_match=%t started=%t attempt=%d", acc.Profile, model, CompatibilityName(level), o.cfg.ChannelIdentityCompat, o.cfg.ChannelMetadataCompat, identityMatch, metadataMatch, started, attempt+1)
		}
		if nativeMessagesEndpoint(acc.Profile, model) == "" && denied && o.cfg.ChannelIdentityCompat && compatTries < 2 && attempt+1 < maxFailoverAttempts && recoveryAvailable(ctx) {
			for next := level + 1; next <= maxCompatLevel; next++ {
				if _, matched := compatibleBody(next); matched {
					compatUID, compatLevel = acc.UID, next
					requestCompatLevel = max(requestCompatLevel, next)
					compatTries++
					delete(tried, acc.UID)
					break
				}
			}
			if compatUID != "" {
				continue
			}
		}

		// 分类并对该账号施加处罚（禁用/负缓存/冷却/不罚），返回是否应换号。
		act := o.penalizeAccount(acc, model, ue, attemptManager)
		if act.FailFast || !act.Rotate {
			return acc, err
		}
		if act.Offline {
			failed := o.Pool.RouteIdentity(acc.UID)
			if failed != nil {
				site := failed.Endpoint()
				for _, other := range o.Pool.Accounts() {
					if identity := o.Pool.RouteIdentity(other.UID); identity != nil && identity.Endpoint() == site {
						tried[other.UID] = true
					}
				}
			}
		}
		o.Sessions.unbindAttempt(sessionKey, acc.UID, call)
		retryKey := sessionKey
		if tracked {
			retryKey = ""
		}
		if attempt+1 >= maxFailoverAttempts || !recoveryAvailable(ctx) {
			return acc, err
		}
		alt, aerr := o.PickAccountExcludingIn(model, retryKey, tried, scope)
		if aerr != nil {
			return acc, err // 候选耗尽：返回最后一次的上游错误
		}
		if onRetryFail != nil {
			onRetryFail(acc, ue)
		}
		acc = alt
	}
}

// Capture authorized candidates outside admission's mutex. Dispatch consults
// live cooldown/enable state; portal authority is revalidated just before sending.
// The selector is synchronous and does not perform network or database I/O.

func (o *Runtime) AccountSelector(model, preferred string, tried map[string]bool, scope map[string]bool, routing ...*SessionSelection) (func(map[string]bool) (*pool.Account, *apiError), *apiError) {
	allowed, aerr := o.ModelAccountUIDs(model)
	if aerr != nil {
		return nil, aerr
	}
	if scope == nil {
		excluded, err := o.db.PrivatePoolExcludedUIDs()
		if err != nil {
			return nil, errBody(503, "账号权限查询失败", "server_error")
		}
		for uid := range excluded {
			delete(allowed, uid)
		}
	} else {
		for uid := range allowed {
			if !scope[uid] {
				delete(allowed, uid)
			}
		}
	}
	diagnosticAllowed := allowed
	if len(tried) > 0 {
		diagnosticAllowed = maps.Clone(allowed)
	}
	for uid := range tried {
		delete(allowed, uid)
	}
	cost := o.ModelCostByUID(model, allowed)
	window := o.ExpiryWindowDays()
	var migrationFrom, migrationTarget string
	return func(busy map[string]bool) (*pool.Account, *apiError) {
		ready := map[string]bool{}
		now := nowSec()
		for _, candidate := range o.Pool.Accounts() {
			// Keep the original selected account's short account-cooldown grace;
			// model cooldown remains a strict exclusion as in the original picker.
			preferredGrace := candidate.UID == preferred && o.ModelCallable(candidate, model) && candidate.CooldownUntil-now <= SessionStickyMaxCooldown
			if !allowed[candidate.UID] || (!o.ModelHealthy(candidate, model, now) && !preferredGrace) || o.ModelCooldownUntil(candidate.UID, model) > now {
				continue
			}
			ready[candidate.UID] = true
		}
		if len(ready) == 0 {
			return nil, o.accountUnavailable(model, diagnosticAllowed, tried)
		}
		// Preserve original routing before considering occupancy. Busy accounts
		// must not lose affinity or cost/expiry preference merely to fill slots.

		routePreferred := preferred
		if len(routing) > 0 && routing[0].Key != "" {
			selection := routing[0]
			uid, action, target, baseline, version := o.Sessions.Route(selection.Key)
			selection.Version = version
			selection.Action, selection.Target, selection.Baseline = action, target, baseline
			if uid != "" {
				routePreferred = uid
			}
			switch action {
			case "reselect":
				routePreferred = ""
				baseCost, known := cost[baseline]
				alternatives := map[string]bool{}
				for uid := range ready {
					if value, ok := cost[uid]; uid != baseline && known && ok && baseCost >= 0 && !math.IsNaN(baseCost) && !math.IsInf(baseCost, 0) && value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0) && value <= baseCost+1e-9 {
						alternatives[uid] = true
					}
				}
				if len(alternatives) == 0 {
					o.Sessions.Reject(selection.Key, version, "没有其他同成本或更低成本的健康授权账号，保留原选择")
					return nil, nil
				}
				ready = alternatives
				routePreferred = preferred
			case "switch":
				baseCost, baseKnown := cost[baseline]
				targetCost, targetKnown := cost[target]
				candidate := o.Pool.Get(target)
				if !ready[target] || candidate == nil || !o.ModelHealthy(candidate, model, now) || !baseKnown || !targetKnown || baseCost < 0 || targetCost < 0 || math.IsNaN(baseCost) || math.IsNaN(targetCost) || math.IsInf(baseCost, 0) || math.IsInf(targetCost, 0) || targetCost > baseCost+1e-9 {
					o.Sessions.Reject(selection.Key, version)
					return nil, nil // Retry selection against the new version on the queue wakeup.
				}
				routePreferred = target
			}
		}
		var selected *pool.Account
		if ready[routePreferred] {

			selected = o.Pool.Get(routePreferred)
			if len(routing) == 0 || routing[0].Action == "" {
				key := func() string {
					if len(routing) > 0 {
						return routing[0].Key
					}
					return ""
				}()
				if migrationFrom == routePreferred && ready[migrationTarget] && !o.Sessions.ManuallyPinned(key, routePreferred) {
					selected = o.Pool.Get(migrationTarget)
				} else {
					selected = o.PreferDomesticSession(model, key, selected, ready, cost, window)
					if selected != nil && selected.UID != routePreferred {
						migrationFrom, migrationTarget = routePreferred, selected.UID
					} else {
						migrationFrom, migrationTarget = "", ""
					}
				}
			}
		} else {
			selected = o.pickModel(model, ready, cost, window)
			if selected != nil {
				preferred = selected.UID
			}
		}
		if selected != nil && busy[selected.UID] {
			return nil, nil
		}
		if selected != nil && len(routing) > 0 && routing[0].Action == "reselect" {
			routing[0].Target = selected.UID
		}
		return selected, nil
	}, nil
}

// Migrate automatic paid international bindings only when the cheapest healthy
// authorized group has a domestic option. Explicit administrator pins win.

func (o *Runtime) PreferDomesticSession(model, key string, current *pool.Account, ready map[string]bool, costs map[string]float64, window float64) *pool.Account {
	if current == nil || siterouting.ProfileSite(current.Profile) != siterouting.International || o.Sessions.ManuallyPinned(key, current.UID) {
		return current
	}
	base, known := costs[current.UID]
	if !known || base <= 0 || math.IsNaN(base) || math.IsInf(base, 0) {
		return current
	}
	minimum := math.Inf(1)
	for _, candidate := range o.Pool.Accounts() {
		if !ready[candidate.UID] || !o.ModelHealthy(candidate, model, nowSec()) {
			continue
		}
		if cost, ok := costs[candidate.UID]; ok && cost >= 0 && !math.IsNaN(cost) && !math.IsInf(cost, 0) && cost < minimum {
			minimum = cost
		}
	}
	if minimum <= 0 || minimum > base+1e-9 {
		return current
	}
	for _, candidate := range o.Pool.Accounts() {
		cost, ok := costs[candidate.UID]
		if ready[candidate.UID] && o.ModelHealthy(candidate, model, nowSec()) && siterouting.ProfileSite(candidate.Profile) == siterouting.Domestic && ok && math.Abs(cost-minimum) <= 1e-9 {
			if selected := o.pickModel(model, ready, costs, window); selected != nil {
				return selected
			}
		}
	}
	return current
}
func ErrPoolExhausted(model string, tried map[string]bool) *apiError {
	message := "模型 " + model + " 当前授权范围内没有可用账号，请检查账号状态"
	if len(tried) > 0 {
		message = "模型 " + model + " 本次可用候选已尝试完毕，请检查上游返回的错误"
	}
	return errBody(503, message, "account_unavailable")
}

func (o *Runtime) accountUnavailable(model string, allowed, tried map[string]bool) *apiError {
	counts := map[string]int{}
	now := nowSec()
	earliest := math.Inf(1)
	eligible := 0
	for uid, permitted := range allowed {
		if !permitted {
			continue
		}
		eligible++
		a := o.Pool.Get(uid)
		reason := "unavailable"
		switch {
		case tried[uid]:
			reason = "attempted"
		case a == nil:
			reason = "removed"
		case !a.Enabled:
			reason = "disabled"
		case o.authorizationInvalid(uid):
			reason = "authorization_invalid"
		case !a.CallableFor(o.ModelFree(a, model)):
			reason = "quota_exhausted"
		default:
			modelUntil := o.ModelCooldownUntil(uid, model)
			if modelUntil > now {
				reason = "model_cooldown"
			} else if a.CooldownUntil > now {
				reason = "account_cooldown"
			}
			if until := max(modelUntil, a.CooldownUntil); until > now {
				earliest = min(earliest, until)
			}
		}
		counts[reason]++
	}
	status, kind := 503, "account_unavailable"
	cooldown := counts["model_cooldown"] + counts["account_cooldown"]
	if len(tried) == 0 && cooldown > 0 && cooldown == eligible {
		status, kind = 429, "rate_limit_error"
	}
	parts := []string{}
	for _, item := range [][2]string{{"disabled", "已停用"}, {"authorization_invalid", "授权失效"}, {"quota_exhausted", "额度不可用"}, {"model_cooldown", "模型冷却"}, {"account_cooldown", "账号冷却"}, {"attempted", "本次已尝试"}, {"removed", "账号已移除"}, {"unavailable", "暂不可用"}} {
		if n := counts[item[0]]; n > 0 {
			parts = append(parts, item[1]+" "+strconv.Itoa(n))
		}
	}
	message := "模型 " + model + " 当前授权范围内没有可用账号"
	if len(parts) > 0 {
		message += "（" + strings.Join(parts, "；") + "）"
	}
	result := errBody(status, message, kind)
	if status == 429 && !math.IsInf(earliest, 0) {
		result.RetryAfter = int(min(300, math.Ceil(earliest-now)))
	}
	if len(counts) > 0 {
		if detail, ok := result.Body["error"].(map[string]any); ok {
			detail["availability"] = counts
		}
	}
	return result
}

// Free entitlement comes only from this account's own model quote. Regional
// aggregates, display promotions and routing preferences cannot grant it.
func (o *Runtime) ModelFree(a *pool.Account, model string) bool {
	if a == nil || o.Catalog == nil {
		return false
	}
	cost := o.Catalog.AccountCost(a.Profile, a.UID, model)
	return cost != nil && *cost == 0
}

func (o *Runtime) ModelCallable(a *pool.Account, model string) bool {
	return a != nil && !o.authorizationInvalid(a.UID) && a.CallableFor(o.ModelFree(a, model))
}

func (o *Runtime) ModelHealthy(a *pool.Account, model string, now float64) bool {
	return a != nil && !o.authorizationInvalid(a.UID) && a.HealthyFor(now, o.ModelFree(a, model))
}

// AccountHealthy reports whether at least one model can use this account.
// Per-model rows must use ModelHealthy instead of this aggregate status.
func (o *Runtime) AccountHealthy(a *pool.Account, now float64) bool {
	if a == nil || !a.Enabled || o.authorizationInvalid(a.UID) || a.CooldownUntil > now {
		return false
	}
	if a.Callable() {
		return true
	}
	if o.Catalog == nil {
		return false
	}
	for _, cost := range o.Catalog.AccountCosts(a.Profile, a.UID) {
		if cost == 0 {
			return true
		}
	}
	return false
}

func (o *Runtime) pickModel(model string, ready map[string]bool, costs map[string]float64, window float64) *pool.Account {
	free := map[string]bool{}
	// Filter a private copy: caller scopes and session preferences remain intact.
	eligible := map[string]bool{}
	for uid, ok := range ready {
		if ok && !o.authorizationInvalid(uid) {
			eligible[uid] = true
		}
	}
	ready = eligible
	for _, a := range o.Pool.Accounts() {
		if ready[a.UID] && o.ModelFree(a, model) {
			free[a.UID] = true
		}
	}
	return o.Pool.PickFor(ready, costs, window, free)
}

func (o *Runtime) authorizationInvalid(uid string) bool {
	mgr := o.Manager(uid)
	return mgr != nil && mgr.AuthorizationInvalid()
}
