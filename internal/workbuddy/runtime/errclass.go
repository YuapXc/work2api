package runtime

// 上游错误分类表 + 处置策略。忠实移植自上游 Workbuddy2API 的
// workbuddy_one/gateway/errors.py（classify / action_for，吸收 Sliverkiss Classify）。
//
// 为什么需要：仅按 HTTP 状态码判罚会把「请求自身的问题」误当成「账号的问题」——
// prompt 超上下文（11115）会白轮健康号并把好号打进冷却；WAF 403 只换号不罚 → 连环
// 403；模型不存在（11102）无负缓存会反复选中坏号；凭证失效（12153）只冷却救不活。
// 分类把三件事拆开：罚不罚号(cooldown) / 换不换号(rotate) / 是否彻底禁用(disable)。
//
// **判定顺序即语义优先级，不要随手调换**（见 ClassifyUpstream 的注释）。

import (
	"encoding/json"
	"math/rand"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"work2api/internal/workbuddy/upstream"
)

// ErrKind 是上游错误的语义分类。
type ErrKind string

const (
	ErrNone           ErrKind = "none"
	ErrHardCredit     ErrKind = "hard_credit"  // 积分耗尽（402 / 429+14018）→ 冷却到次日 04:00
	ErrSoftRate       ErrKind = "soft_rate"    // 限流 → 短冷却
	ErrSessionDead    ErrKind = "session_dead" // 登录态失效（401+12153）→ 禁用
	ErrNotFound       ErrKind = "not_found"    // 404 偶发 → 短冷却
	ErrServer         ErrKind = "server"       // 上游 5xx
	ErrModelProvider  ErrKind = "model_provider_fault"
	ErrModelRate      ErrKind = "model_rate"
	ErrModelDenied    ErrKind = "model_not_allowed"
	ErrModelQueue     ErrKind = "model_queue"
	ErrEmptyText      ErrKind = "empty_text"
	ErrChannelDenied  ErrKind = "channel_denied"  // 11128 请求风控 → 有限兼容/换授权账号，不施加共享冷却
	ErrContentBlocked ErrKind = "content_blocked" // 内容策略拦截 → 不罚号，透传
	ErrBadParams      ErrKind = "bad_params"      // 请求体畸形（11101）→ 不罚号，仍轮转
	ErrModelState     ErrKind = "model_state"
	ErrModelOffline   ErrKind = "model_offline"
	ErrAccountFault   ErrKind = "account_fault"   // 账号级授权/配额故障（11140 / 14017）
	ErrModelBlocked   ErrKind = "model_blocked"   // 11102 该后端无此模型 → (账号,模型) 负缓存
	ErrWAFBlock       ErrKind = "waf_block"       // 403 无业务信封（WAF 拦截）→ 软冷却 + 抖动
	ErrPromptTooLong  ErrKind = "prompt_too_long" // 11115 超上下文 → fail-fast
	ErrImageInvalid   ErrKind = "image_invalid"   // 11135 图片无效 → fail-fast
	ErrClient         ErrKind = "client"          // 其他 4xx → 只换号不罚
)

// ErrAction 是分类到处置的映射结果（三个正交维度 + 元信息）。
type ErrAction struct {
	Rotate      bool    // 换不换号
	Cooldown    float64 // 罚多久（秒），0 表示不罚
	Disable     bool    // 是否彻底禁用账号（终态，需人工重新登录）
	FailFast    bool    // 请求自身的问题：不罚号、不轮转、透传
	ModelScoped bool    // 冷却仅针对 (账号,模型) 组合，而非整个账号
	Offline     bool
	Reason      string
}

const (
	SoftCooldownSec   = 60.0
	NotFoundCooldown  = 60.0
	WafCooldownBase   = 60.0
	ServerCooldown    = 120.0
	SoftRateMax       = 7200.0
	ModelBlockBaseTTL = 6 * 3600.0
	RetryAfterSanity  = 7200.0

	modelBlockedReason  = "模型在该账号不可用（11102）"
	modelDeniedReason   = "该账号套餐不支持此模型（11158）"
	modelProviderReason = "上游模型服务暂时不可用（11134）"
	modelRateReason     = "当前模型暂时限流（6004，未返回有效重置时间）"
	modelMissingReason  = "模型服务信息不可用"
)

var (
	RateMarkers           = []string{"rate limit", "rate-limiting", "rate-limited", "frequency limit", "too many requests", "usage limit", "请求过于频繁", "使用频率", "限流"}
	SessionDeadMarkers    = []string{"Offline user session not found"}
	AccountFaultMarkers   = []string{"trial not activated", "trial version is not yet activated"}
	PromptTooLongMarkers  = []string{`"code":11115`, `"code":"11115"`, "prompt is too long"}
	ContentBlockedMarkers = []string{"blocked by security policy", "unapproved channel", "illegal api invocation"}
	BadParamsMarkers      = []string{"Unmarshal chat params failed"}
	InvalidImageMarkers   = []string{"invalid image_url content", "invalid_image_data", "replace the image"}
	HardCreditMarkers     = []string{"insufficient credit", "no credit", "credit exhausted", "credits exhausted", "out of credit", "quota exceeded", "quota exhaust", "payment required", "credit not enough", "not enough credit", "积分不足", "额度不足", "余额不足", "积分用完", "额度用尽", "没有积分"}
	PromptTooLongStatuses = map[int]bool{400: true, 404: true, 413: true}
	ResetRe               = regexp.MustCompile(`(?i)(?:将在|reset at)\s*(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})`)
	RetryAfterHeaders     = []string{"Retry-After", "Retry-After-Ms", "X-Ratelimit-Reset"}
	CodeMarkerCache       = map[string]*regexp.Regexp{}
)

// 预编译用到的业务码正则（只读，避免运行期并发写 map）。
func init() {
	for _, code := range []string{"11115", "11135", "11101", "14018"} {
		CodeMarkerCache[code] = regexp.MustCompile(`"code"\s*:\s*"?` + regexp.QuoteMeta(code) + `"?`)
	}
}

func HitFold(text, lower string, patterns []string) bool {
	for _, p := range patterns {
		if strings.Contains(lower, strings.ToLower(p)) || strings.Contains(text, p) {
			return true
		}
	}
	return false
}

func HitLower(lower string, patterns []string) bool {
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// CodeMarker 在（已小写的）原文里找 `"code": <code>` 形态，容忍 JSON 空白与字符串形态。
func CodeMarker(lower, code string) bool {
	re := CodeMarkerCache[code]
	if re == nil {
		return false
	}
	return re.MatchString(lower)
}

func JsonRoot(text string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return nil
	}
	return m
}

// IsModelBlocked 判定 11102「该后端无此模型」——只比对 code/msg 独立字段，绝不整段
// 子串匹配（错误体带 requestId 等，整段匹配会把 "11102" 撞在 ID 上）。仅 400/404。
func IsModelBlocked(status int, text, lower string) bool {
	if (status != 400 && status != 404) || text == "" {
		return false
	}
	if fault := upstream.ParseBusinessFault([]byte(text)); fault.Code == "11102" || strings.Contains(strings.ToLower(fault.Message), "service info not found") {
		return true
	}
	if !strings.Contains(text, "11102") && !strings.Contains(lower, "service info not found") {
		return false
	}
	root := JsonRoot(text)
	if root == nil {
		return false
	}
	nodes := []map[string]any{root}
	if inner, ok := root["error"].(map[string]any); ok {
		nodes = append(nodes, inner)
	}
	code, msg := "", ""
	for _, node := range nodes {
		for _, k := range []string{"code", "errCode", "error_code"} {
			if v := strings.TrimSpace(ToStr(node[k])); v != "" && code == "" {
				code = v
			}
		}
		for _, k := range []string{"msg", "message"} {
			if v, ok := node[k].(string); ok && strings.TrimSpace(v) != "" && msg == "" {
				msg = strings.TrimSpace(v)
			}
		}
	}
	if code == "11102" {
		return true
	}
	return strings.Contains(strings.ToLower(msg), "service info not found")
}

// The 11128 envelope covers client fingerprints and policy rejection, whose
// display messages are not a reliable distinction. Explicit role validation is
// handled by request normalization, not by changing the client's identity.
func IsChannelDenied(status int, text string) bool {
	if (status != 400 && status != 403) || !BusinessCode(text, "11128", "11-128") {
		return false
	}
	if strings.Contains(strings.ToLower(upstream.ParseBusinessFault([]byte(text)).Message), "first message is not system prompt") {
		return false
	}
	root := JsonRoot(text)
	nodes := []map[string]any{root}
	if inner, ok := root["error"].(map[string]any); ok {
		nodes = append(nodes, inner)
	}
	for _, node := range nodes {
		for _, key := range []string{"msg", "message"} {
			value, ok := node[key].(string)
			if ok && strings.Contains(strings.ToLower(value), "first message is not system prompt") {
				return false
			}
		}
	}
	return true
}

func HasBusinessEnvelope(text string) bool {
	return strings.Contains(text, `"code":`) || strings.Contains(text, `"msg":`)
}

// Only explicit business-code fields may invalidate a credential.
func BusinessCode(text string, wanted ...string) bool {
	code := upstream.ParseBusinessFault([]byte(text)).Code
	for _, want := range wanted {
		if code == strings.ReplaceAll(want, "11-128", "11128") {
			return true
		}
	}
	return false
}

func IsWAFBlocked(status int, text string) bool {
	return status == 403 && !HasBusinessEnvelope(text)
}

func ParseRateReset(raw string) (float64, bool) {
	m := ResetRe.FindStringSubmatch(raw)
	if m == nil {
		return 0, false
	}
	loc := time.FixedZone("UTC+8", 8*3600)
	t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], loc)
	if err != nil {
		return 0, false
	}
	return float64(t.Unix()), true
}

func ParseRetryAfter(headers http.Header, now float64) (float64, bool) {
	if headers == nil {
		return 0, false
	}
	for _, name := range RetryAfterHeaders {
		raw := strings.TrimSpace(headers.Get(name))
		if raw == "" {
			continue
		}
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil { // 非纯数字（HTTP-Date 等）不解析
			continue
		}
		switch strings.ToLower(name) {
		case "retry-after-ms":
			n /= 1000.0
		case "x-ratelimit-reset":
			if n > 1e11 { // 毫秒级 epoch
				n /= 1000.0
			}
			n -= now
		}
		if n <= 0 || n > RetryAfterSanity {
			continue
		}
		return n, true
	}
	return 0, false
}

// NextDay4am 返回 now 之后最近的一个 04:00（本地时区）epoch 秒。上游签到在 04:00
// 结算积分，余额耗尽的账号冷却到这里。
func NextDay4am(now float64) float64 {
	n := time.Unix(int64(now), 0)
	target := time.Date(n.Year(), n.Month(), n.Day(), 4, 0, 0, 0, n.Location())
	if n.Hour() >= 4 {
		target = target.AddDate(0, 0, 1)
	}
	return float64(target.Unix())
}

func SoftRateCooldown(raw string, headers http.Header, now float64) float64 {
	if reset, ok := ParseRateReset(raw); ok {
		return ClampFloat(reset-now, 60.0, SoftRateMax)
	}
	if ra, ok := ParseRetryAfter(headers, now); ok {
		return ClampFloat(ra, 1.0, SoftRateMax)
	}
	return SoftCooldownSec
}

func WafCooldown(headers http.Header, now float64) float64 {
	if ra, ok := ParseRetryAfter(headers, now); ok {
		return ClampFloat(ra, 1.0, SoftRateMax)
	}
	return WafCooldownBase * (0.75 + rand.Float64()*0.5) // 基 60s ±25% 抖动，避免惊群
}

func ClampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func workBuddyQueue(raw []byte) bool {
	const title = "queue.waiting.title"
	if strings.TrimSpace(string(raw)) == title {
		return true
	}
	var body struct {
		Message string
		Msg     string
		Error   struct {
			Message string
			Msg     string
		}
	}
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	for _, s := range []string{body.Error.Message, body.Error.Msg, body.Message, body.Msg} {
		if s != "" {
			return strings.TrimSpace(s) == title
		}
	}
	return false
}

// A model rejection is safe to return to shared callers. Keep the wire code
// and public type identical for an upstream refusal and its cached result.
func modelRejection(code string) *apiError {
	var e *apiError
	switch code {
	case "11158":
		e = errBody(403, modelDeniedReason, "model_not_allowed")
	case "11102":
		e = errBody(404, modelBlockedReason, "model_unavailable")
	case "11134":
		e = errBody(503, modelProviderReason, "model_provider_error")
	default:
		return nil
	}
	n, _ := strconv.Atoi(code)
	e.Body["error"].(map[string]any)["code"] = n
	return e
}

// ClassifyUpstream 把上游响应分类为 ErrKind。判定顺序即语义优先级，改前先读上游注释。
func ClassifyUpstream(status int, raw []byte, _ http.Header) ErrKind {
	status = (&upstream.UpstreamError{StatusCode: status, Raw: raw}).Normalized().StatusCode
	fault := upstream.ParseBusinessFault(raw)
	text := string(raw)
	lower := strings.ToLower(text)
	if status >= 400 && (fault.Code == "11166" || strings.Contains(lower, "is offline since")) {
		if _, _, offline := upstream.OfflineModel(raw); offline {
			return ErrModelOffline
		}
	}
	switch {
	case IsChannelDenied(status, text):
		// The structured 11128 code takes precedence over ambiguous prose such
		// as "request illegal", which must not disable a healthy credential.
		return ErrChannelDenied
	case status >= 400 && fault.Code == "11158":
		return ErrModelDenied
	case status >= 400 && fault.Code == "11134":
		return ErrModelProvider
	case IsModelBlocked(status, text, lower):
		return ErrModelBlocked
	case status == 400 && fault.Code == "11133":
		return ErrModelState
	case status == 429 && fault.Code == "6004":
		return ErrModelRate
	case status == 402:
		return ErrHardCredit
	case status >= 400 && (fault.Code == "12153" || HitFold(text, lower, SessionDeadMarkers)):
		return ErrSessionDead
	case status == 429 && fault.Code == "11140":
		return ErrSoftRate
	case status >= 400 && (fault.Code == "11140" || fault.Code == "14017" || HitFold(text, lower, AccountFaultMarkers)):
		return ErrAccountFault
	case status == 429 && fault.Code == "14018":
		return ErrHardCredit
	case status == 429 && workBuddyQueue(raw):
		return ErrModelQueue
	case status == 429:
		return ErrSoftRate
	case HitFold(text, lower, HardCreditMarkers):
		return ErrHardCredit
	case HitFold(text, lower, RateMarkers):
		return ErrSoftRate
	case PromptTooLongStatuses[status] && (fault.Code == "11115" || HitFold(text, lower, PromptTooLongMarkers) || CodeMarker(lower, "11115")):
		return ErrPromptTooLong
	case status == 404:
		return ErrNotFound
	case status >= 500:
		return ErrServer
	case IsWAFBlocked(status, text):
		return ErrWAFBlock
	case status == 400 && (fault.Code == "11135" || HitFold(text, lower, InvalidImageMarkers) || CodeMarker(lower, "11135")):
		return ErrImageInvalid
	case status == 400 && fault.Code == "11151":
		return ErrEmptyText
	case status >= 400:
		if HitLower(lower, ContentBlockedMarkers) {
			return ErrContentBlocked
		}
		if fault.Code == "11101" || HitFold(text, lower, BadParamsMarkers) || CodeMarker(lower, "11101") {
			return ErrBadParams
		}
		return ErrClient
	}
	return ErrNone
}

// ActionFor 把 ErrKind 映射为处置策略（运营决策，与分类解耦）。
func ActionFor(kind ErrKind, raw []byte, headers http.Header, now float64) ErrAction {
	switch kind {
	case ErrEmptyText:
		return ErrAction{FailFast: true, Reason: "请求包含上游不接受的空文本片段（11151）"}
	case ErrHardCredit:
		return ErrAction{Rotate: true, Cooldown: MaxFloat(60.0, NextDay4am(now)-now), Reason: "余额不足"}
	case ErrModelQueue:
		return ErrAction{FailFast: true, Reason: "模型正在排队"}
	case ErrSoftRate:
		return ErrAction{Rotate: true, Cooldown: SoftRateCooldown(string(raw), headers, now), Reason: "429 限流"}
	case ErrWAFBlock:
		return ErrAction{Rotate: true, Cooldown: WafCooldown(headers, now), Reason: "WAF 403 拦截"}
	case ErrSessionDead:
		return ErrAction{Rotate: true, Cooldown: 0, Disable: true, Reason: "登录态失效（12153），请重新扫码登录"}
	case ErrNotFound:
		return ErrAction{Rotate: true, Cooldown: NotFoundCooldown, Reason: "上游 404"}
	case ErrAccountFault:
		if BusinessCode(string(raw), "11140") {
			return ErrAction{Rotate: true, Cooldown: 0, Disable: true, Reason: "账号被上游限制使用（11140），请在官方客户端核实状态"}
		}
		return ErrAction{Rotate: true, Cooldown: SoftCooldownSec, Reason: "账号级故障（试用未激活）"}
	case ErrServer:
		return ErrAction{Rotate: true, Cooldown: ServerCooldown, Reason: "上游 5xx"}
	case ErrModelProvider:
		return ErrAction{Rotate: true, Cooldown: SoftCooldownSec, ModelScoped: true, Reason: modelProviderReason}
	case ErrModelRate:
		return ErrAction{Rotate: true, Cooldown: SoftRateCooldown(string(raw), headers, now), ModelScoped: true, Reason: modelRateReason}
	case ErrChannelDenied:
		// The same envelope also covers input-dependent policy decisions. Exclude
		// within this request; do not cool the shared model for unrelated users.
		return ErrAction{Rotate: true, Reason: "上游请求校验或风控拒绝（11128）"}
	case ErrContentBlocked, ErrPromptTooLong, ErrImageInvalid:
		return ErrAction{Rotate: false, Cooldown: 0, FailFast: true}
	case ErrModelDenied:
		return ErrAction{Rotate: true, Cooldown: 300, ModelScoped: true, Reason: modelDeniedReason}
	case ErrModelBlocked:
		reason := modelBlockedReason
		if upstream.ParseBusinessFault(raw).Code != "11102" {
			// A message-only hint may cool this account, but cannot authorize route fallback.
			reason = modelMissingReason
		}
		return ErrAction{Rotate: true, Cooldown: ModelBlockBaseTTL, ModelScoped: true, Reason: reason}
	case ErrModelState:
		return ErrAction{Rotate: true, Reason: "上游模型暂时拒绝（11133）"}
	case ErrModelOffline:
		return ErrAction{Rotate: true, ModelScoped: true, Offline: true, Reason: "上游已下线模型（11166）"}
	case ErrBadParams:
		return ErrAction{Rotate: true, Cooldown: 0, Reason: "请求体畸形（不罚号）"}
	default: // ErrClient / ErrNone：只换号不罚
		return ErrAction{Rotate: true, Cooldown: 0}
	}
}

func MaxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
