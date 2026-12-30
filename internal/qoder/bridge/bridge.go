package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/qoder/cosy"

	"work2api/internal/qoder/account"
	"work2api/internal/qoder/logger"
	"work2api/internal/streamwatch"
	"work2api/internal/taskguard"
	"work2api/internal/toolschema"
)

func qoderChatStreamURL(region account.Region) string {
	return account.GetEndpoints(region).ChatStreamURL
}

func qoderModelListURL(region account.Region) string {
	return account.GetEndpoints(region).ModelListURL
}

func ParseOAuthSecret(secret string) (deviceToken, refreshToken string) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return "", ""
	}
	if strings.HasPrefix(secret, "dt-") || strings.HasPrefix(secret, "drt-") {
		return secret, ""
	}
	var payload struct {
		DeviceToken  string `json:"device_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal([]byte(secret), &payload); err != nil {
		return secret, ""
	}
	return payload.DeviceToken, payload.RefreshToken
}

func ResolveOAuthUserID(userInfo map[string]interface{}) string {
	if id := StrVal(userInfo, "id"); id != "" {
		return id
	}
	if id := StrVal(userInfo, "userId"); id != "" {
		return id
	}
	return StrVal(userInfo, "uid")
}

func FetchUserInfoWithToken(token string, region account.Region) (map[string]interface{}, error) {
	return FetchUserInfoWithTokenContext(context.Background(), token, region)
}

func FetchUserInfoWithTokenContext(ctx context.Context, token string, region account.Region) (map[string]interface{}, error) {
	ep := account.GetEndpoints(region)
	req, _ := http.NewRequestWithContext(ctx, "GET", ep.UserinfoBase, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo HTTP %d", resp.StatusCode)
	}
	var result map[string]interface{}
	raw, err := streamwatch.ReadBody(ctx, resp.Body, 8<<20)
	if err != nil {
		return nil, fmt.Errorf("userinfo read: %w", err)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	// DEBUG 用途排查原始 userinfo 响应结构：降为 Debug 级并截断至 500 字节，
	// 默认日志级别不再落盘用户名/组织等 PII，保留低级别排查能力
	logger.Debug("userinfo raw (%d bytes): %s", len(raw), truncate(string(raw), 500))
	return result, nil
}

type Bridge struct {
	sess            *cosy.SessionContext
	client          *BearerClient
	region          account.Region
	templateBase    map[string]interface{}
	thinkingCatalog atomic.Pointer[map[string]qoderThinking]
	refModes        sync.Map
	// chatStreamURL 测试注入用：非空时覆盖 region 对应的上游 chat 流地址
	chatStreamURL string
}

// QoderModel 是返回给前端的精简模型条目（仅保留下拉选择必要字段）
type ContextTier struct {
	Name    string `json:"name"`
	Tokens  int    `json:"tokens"`
	Default bool   `json:"is_default"`
}

type qoderThinking struct {
	efforts    []string
	canDisable bool
}

type QoderModel struct {
	thinking     qoderThinking
	ContextTiers []ContextTier `json:"context_tiers,omitempty"`
	Key          string        `json:"key"`
	DisplayName  string        `json:"display_name"`
	Enable       bool          `json:"enable"`
	IsDefault    bool          `json:"is_default"`
	IsReasoning  bool          `json:"is_reasoning,omitempty"`
	// IsVL 上游 vision-language 标记（model/list 条目的 is_vl 字段）：
	// true 表示该模型接受图片输入（多模态）。Go 版此前漏读该字段导致
	// 整个 qoder 目录被标成纯文本。
	IsVL            bool     `json:"is_vl,omitempty"`
	ContextWindow   int      `json:"context_window,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	MaxInputTokens  int      `json:"max_input_tokens,omitempty"`
	PriceFactor     *float64 `json:"price_factor,omitempty"`
}

func (m QoderModel) ReasoningMetadata() map[string]any {
	if !m.IsReasoning && len(m.thinking.efforts) == 0 && !m.thinking.canDisable {
		return nil
	}
	return map[string]any{
		"supportsReasoning":  true,
		"supportedEfforts":   slices.Clone(m.thinking.efforts),
		"canDisableThinking": m.thinking.canDisable,
	}
}

func readThinkingConfig(model map[string]any) qoderThinking {
	var out qoderThinking
	source := model["reasoning_efforts"]
	if config, ok := model["thinking_config"].(map[string]any); ok {
		switch value := config["disabled"].(type) {
		case bool:
			out.canDisable = value
		case map[string]any:
			out.canDisable = true
		}
		enabled, _ := config["enabled"].(map[string]any)
		source = enabled["efforts"]
	}
	seen := map[string]bool{}
	switch values := source.(type) {
	case map[string]any:
		for name := range values {
			seen[name] = true
		}
	case []any:
		for _, value := range values {
			if name, ok := value.(string); ok {
				seen[name] = true
			}
		}
	}
	for _, name := range []string{"minimal", "low", "medium", "high", "xhigh", "max"} {
		if seen[name] {
			out.efforts = append(out.efforts, name)
		}
	}
	return out
}

// tokenPrefix 安全截取 token 前 n 字节用于日志展示（不足 n 返回全串）。
// 防止用户误粘贴短 token 时 pat[:10] 之类切片越界 panic；日志只输出前缀不输出全文。
func tokenPrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// NewBridge 创建 API 转换桥接。
// 支持两种认证方式：
//  1. OAuth device token (dt-xxx): 直接使用，调用 /api/v1/userinfo 获取用户信息
//  2. Personal Access Token (PAT): 调用 ExchangeJobToken 转换为 session token
func NewBridge(pat string, region account.Region, templateBase map[string]interface{}) (*Bridge, error) {
	return NewBridgeContext(context.Background(), pat, region, templateBase)
}

func NewBridgeContext(ctx context.Context, pat string, region account.Region, templateBase map[string]interface{}, fingerprints ...*account.CheckinFingerprint) (*Bridge, error) {
	logger.Debug("Bridge using token: %s (prefix: %s)", tokenPrefix(pat, 10), tokenPrefix(pat, 4))

	var identity cosy.AuthIdentity
	var name, id string

	deviceToken, refreshToken := ParseOAuthSecret(pat)
	if strings.HasPrefix(deviceToken, "dt-") {
		userInfo, err := FetchUserInfoWithTokenContext(ctx, deviceToken, region)
		if err != nil {
			return nil, fmt.Errorf("fetch user info: %w", err)
		}
		name = StrVal(userInfo, "name")
		id = ResolveOAuthUserID(userInfo)
		identity = cosy.AuthIdentity{
			Name:               name,
			Aid:                id,
			Uid:                id,
			OrganizationId:     StrVal(userInfo, "organization_id"),
			OrganizationName:   StrVal(userInfo, "organization_name"),
			UserType:           StrValDefault(userInfo, "userType", "personal_standard"),
			SecurityOauthToken: deviceToken,
			RefreshToken:       refreshToken,
		}
	} else {
		// jobToken 交换发生在拿到 uid 之前：机器头用凭证种子稳定派生
		// （hub 的交换请求不带机器头，此处保留 QCCG 原有行为但消除随机漂移）
		seed := cosy.FingerprintSeed("", pat)
		jt, err := cosy.ExchangeJobTokenContext(ctx, pat, cosy.DeriveMachineID(seed), cosy.DeriveMachineToken(seed), cosy.DeriveMachineType(seed), account.GetEndpoints(region).JobTokenURL)
		if err != nil {
			return nil, fmt.Errorf("exchangeJobToken: %w", err)
		}
		name = StrVal(jt, "name")
		id = StrVal(jt, "id")
		identity = cosy.AuthIdentity{
			Name:               name,
			Aid:                id,
			Uid:                id,
			UserType:           StrValDefault(jt, "userType", "personal_standard"),
			SecurityOauthToken: StrVal(jt, "securityOauthToken"),
			RefreshToken:       StrVal(jt, "refreshToken"),
		}
	}

	logger.Debug("Bridge session for %s (%s)", name, id)
	// 稳定设备指纹：优先 uid 派生（双区统一、重启不变），uid 缺失退回凭证种子
	seed := cosy.FingerprintSeed(id, pat)
	mid := cosy.DeriveMachineID(seed)
	mtoken := cosy.DeriveMachineToken(seed)
	mtype := cosy.DeriveMachineType(seed)
	logger.Debug("Bridge fingerprint machineid=%s (stable derive)", mid)
	sess, err := cosy.NewSession(identity, mid, mtoken, mtype)
	if err != nil {
		return nil, err
	}
	client := NewBearerClient(sess)
	if len(fingerprints) > 0 && fingerprints[0] != nil {
		fp := *fingerprints[0]
		if fp.MachineID == "" || fp.MachineToken == "" || fp.MachineType == "" {
			return nil, errors.New("桌面设备指纹不完整")
		}
		for _, v := range []string{fp.MachineID, fp.MachineToken, fp.MachineType, fp.ClientIP} {
			if len(v) > 4096 || strings.ContainsAny(v, "\r\n") {
				return nil, errors.New("桌面设备指纹格式无效")
			}
		}
		client.fingerprint = &fp
	}

	return &Bridge{
		sess:         sess,
		client:       client,
		region:       region,
		templateBase: templateBase,
	}, nil
}

// retiredModelKeys 上游仍返回、但官方已标记过时的模型 key（buddy-proxy #119 实测
// 2026-10-07：GLM-5.2 / Kimi-K2.8-Preview / MiniMax-M2.7 被上游收回又恢复后已不在
// 官方客户端下拉中）。隐藏 ≠ 停用：客户端点名仍可调用，只是模型列表不再展示，
// 避免用户选中大概率报错的过时模型。上游若恢复展示，从集合中删除对应 key 即可。
var retiredModelKeys = map[string]bool{
	"gm51model": true, // GLM-5.2
	"kmodel":    true, // Kimi-K2.8-Preview
	"mmodel":    true, // MiniMax-M2.7
}

// ListAvailableModels 通过 cosy 签名调用 /algo/api/v2/model/list 拉取上游模型清单。
// 返回顶层 assistant 数组中 enable=true 的模型，按 is_default desc + display_name asc 排序。
func (b *Bridge) ListAvailableModels() ([]QoderModel, error) {
	return b.ListAvailableModelsContext(context.Background())
}

func (b *Bridge) ListAvailableModelsContext(ctx context.Context) ([]QoderModel, error) {
	modelListURL := qoderModelListURL(b.region)
	types := []string{"0", "5"}
	if b.client.fingerprint != nil {
		types = append(types, "10")
	}
	type catalogResult struct {
		index  int
		models []QoderModel
		err    error
	}
	results := make(chan catalogResult, len(types))
	for index, clientType := range types {
		go func(index int, clientType string) {
			defer taskguard.Recover("qoder.catalog", func(err error) { results <- catalogResult{index: index, err: err} })
			resp, err := b.client.callCatalogGet(ctx, modelListURL, clientType)
			var models []QoderModel
			if err == nil {
				models, err = decodeModelCatalog(resp)
			}
			results <- catalogResult{index, models, err}
		}(index, clientType)
	}
	ordered := make([]catalogResult, len(types))
	for range types {
		read := <-results
		ordered[read.index] = read
	}
	var models []QoderModel
	seen := map[string]bool{}
	var lastErr error
	for _, read := range ordered {
		if read.err != nil {
			lastErr = read.err
			continue
		}
		for _, model := range dropRetiredModels(read.models) {
			if !seen[model.Key] {
				seen[model.Key] = true
				models = append(models, model)
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(models) == 0 && lastErr != nil {
		return nil, fmt.Errorf("%s -> %w", modelListURL, lastErr)
	}
	thinking := make(map[string]qoderThinking, len(models))
	for _, model := range models {
		if len(model.thinking.efforts) > 0 || model.thinking.canDisable {
			thinking[model.Key] = model.thinking
		}
	}
	b.thinkingCatalog.Store(&thinking)
	return models, nil
}

// dropRetiredModels 摘除上游已下线的过时模型（见 retiredModelKeys）。
// 复用入参底层数组（调用方持有的是本函数专属的解析结果，无别名共享）。
func dropRetiredModels(models []QoderModel) []QoderModel {
	filtered := models[:0]
	for _, m := range models {
		current := m.Enable && (m.Key == "kmodel" && DisplayNameKey(m.DisplayName) == "kimik3.2flash" || m.Key == "mmodel" && DisplayNameKey(m.DisplayName) == "minimaxm3.1flash")
		if !retiredModelKeys[m.Key] || current {
			filtered = append(filtered, m)
		}
	}
	return filtered
}

func decodeModelCatalog(resp map[string]interface{}) ([]QoderModel, error) {
	valid := false
	for _, category := range []string{"assistant", "developer", "chat", "app"} {
		if _, ok := resp[category].([]interface{}); ok {
			valid = true
		}
	}
	if !valid {
		return nil, fmt.Errorf("invalid model list")
	}
	return parseQoderModels(resp), nil
}

func parseQoderModels(resp map[string]interface{}) []QoderModel {
	// 按优先级尝试多个分类
	categories := []string{"assistant", "developer", "chat"}
	var primary []interface{}
	for _, cat := range categories {
		rawList, _ := resp[cat].([]interface{})
		if len(rawList) > 0 {
			primary = rawList
			break
		}
	}
	merged := append([]interface{}(nil), primary...)
	seen := map[string]bool{}
	for _, raw := range primary {
		m, _ := raw.(map[string]interface{})
		seen[systemCatalogKey(m)] = true
	}
	app, _ := resp["app"].([]interface{})
	for _, raw := range app {
		m, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		key := systemCatalogKey(m)
		enabled, _ := m["enable"].(bool)
		if key == "" || key == "auto" || key == "default" || seen[key] || !enabled {
			continue
		}
		merged = append(merged, raw)
		seen[key] = true
	}
	return extractModels(merged)
}

func systemCatalogKey(m map[string]any) string {
	if source := m["source"]; source != nil && source != "" && source != "system" {
		return ""
	}
	key, _ := m["key"].(string)
	return strings.TrimSpace(key)
}

func extractModels(rawList []interface{}) []QoderModel {
	out := make([]QoderModel, 0, len(rawList))
	for _, it := range rawList {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		enable := true
		if v, present := m["enable"]; present {
			enable, _ = v.(bool)
		}
		key := systemCatalogKey(m)
		if !enable || key == "" {
			continue
		}
		model := QoderModel{
			thinking:       readThinkingConfig(m),
			Key:            key,
			DisplayName:    StrVal(m, "display_name"),
			Enable:         enable,
			IsDefault:      func() bool { v, _ := m["is_default"].(bool); return v }(),
			IsReasoning:    func() bool { v, _ := m["is_reasoning"].(bool); return v }(),
			IsVL:           func() bool { v, _ := m["is_vl"].(bool); return v }(),
			MaxInputTokens: int(cosy.FloatVal(m, "max_input_tokens")),
		}
		if value, ok := m["price_factor"].(float64); ok && value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0) {
			model.PriceFactor = &value
		}
		if cc, ok := m["context_config"].(map[string]interface{}); ok {
			for name, value := range cc {
				cfg, _ := value.(map[string]interface{})
				if cfg == nil {
					continue
				}
				n := cosy.FloatVal(cfg, "token_count")
				if n <= 0 || n > 1<<30 || math.IsNaN(n) || math.IsInf(n, 0) {
					continue
				}
				def, _ := cfg["is_default"].(bool)
				model.ContextTiers = append(model.ContextTiers, ContextTier{Name: name, Tokens: int(n), Default: def})
			}
			sort.Slice(model.ContextTiers, func(i, j int) bool {
				a, b := model.ContextTiers[i], model.ContextTiers[j]
				if a.Tokens != b.Tokens {
					return a.Tokens < b.Tokens
				}
				return a.Name < b.Name
			})
			for _, tier := range model.ContextTiers {
				if tier.Default {
					model.ContextWindow = tier.Tokens
					break
				}
			}
			if model.ContextWindow == 0 && len(model.ContextTiers) > 0 {
				model.ContextWindow = model.ContextTiers[len(model.ContextTiers)-1].Tokens
			}
		}
		if model.ContextWindow == 0 {
			model.ContextWindow = model.MaxInputTokens
		}
		if model.IsReasoning {
			model.MaxOutputTokens = 32768
		} else {
			model.MaxOutputTokens = 16384
		}
		out = append(out, model)
	}
	return out
}

// DeepCopyMap does a JSON round-trip deep copy.
func DeepCopyMap(m map[string]interface{}) map[string]interface{} {
	data, _ := json.Marshal(m)
	var out map[string]interface{}
	jsonutil.UnmarshalPayload(data, &out)
	return out
}

// CallOpts 控制单次 CallQoder 的可选行为。
type CallOpts struct {
	format          responseFormat
	Stream          bool
	ReasoningSet    bool
	ReasoningEffort string
	IsReasoning     bool // 是否启用推理模式（对应上游 model_config.is_reasoning）
	MaxTokens       int  // 客户端请求的 max_tokens，0 表示使用模板默认值
}

func requestCallOpts(req map[string]interface{}) CallOpts {
	enabled, specified := protocol.ReasoningEnabled(req)
	stream, _ := req["stream"].(bool)
	opts := CallOpts{Stream: stream, IsReasoning: enabled, ReasoningSet: specified, ReasoningEffort: protocol.ExplicitReasoningEffort(req), format: requestFormat(req)}
	for _, key := range []string{"max_output_tokens", "max_completion_tokens", "max_tokens"} {
		switch n := req[key].(type) {
		case int:
			opts.MaxTokens = n
			return opts
		case float64:
			opts.MaxTokens = int(n)
			return opts
		}
	}
	return opts
}

func (b *Bridge) CallQoder(ctx context.Context, agent string, messages []interface{}, model string, tools interface{}, onDelta func(Delta)) error {
	return b.CallQoderWithOpts(ctx, agent, messages, model, tools, CallOpts{}, onDelta)
}

// deltaDispatcher 把上游 SSE 行分发为 Delta 回调，返回值供 openStreamLines
// 的 onLine 使用：false 表示停止读取上游流。
// 约束（review P1）：一旦捕获到流内业务错误（*upstreamErr 非 nil），
// 立即停止向 onDelta 分发任何后续 delta，且从置位错误的那一行起返回 false，
// 让 openStreamLines 及时退出——上游发出错误帧后若不关流，否则重开闸门
// 永不触发、请求挂起；错误由 CallQoder 在流结束后统一返回。
func deltaDispatcher(onDelta func(Delta), upstreamErr *error) func(string) bool {
	var toolIndexes protocol.ToolCallIndexes
	var argumentsGuard protocol.ToolArgumentGuard
	var textTools protocol.TextToolParser
	var kept streamwatch.ReplyBudget
	normalize := func(calls []any) bool {
		toolIndexes.NormalizeTools(0, calls)
		if err := toolIndexes.Err(); err != nil {
			*upstreamErr = err
			return false
		}
		for _, raw := range calls {
			call, _ := raw.(map[string]any)
			fn, _ := call["function"].(map[string]any)
			args, _ := fn["arguments"].(string)
			name, _ := fn["name"].(string)
			if err := kept.Keep(len(args), len(name), 0); err != nil {
				*upstreamErr = err
				return false
			}
		}
		return true
	}
	emitParts := func(text string, final bool) bool {
		parts, err := textTools.Feed(text, final)
		if err != nil {
			*upstreamErr = err
			return false
		}
		for _, part := range parts {
			d := Delta{Content: part.Text, ToolCalls: part.Calls}
			if len(d.ToolCalls) > 0 && !normalize(d.ToolCalls) {
				return false
			}
			onDelta(d)
		}
		return true
	}
	return func(line string) bool {
		if *upstreamErr != nil {
			return false
		}
		if !strings.HasPrefix(line, "data:") {
			return true
		}
		dataPayload := strings.TrimSpace(line[5:])
		if dataPayload == "[DONE]" {
			return emitParts("", true)
		}
		delta := ExtractDelta(dataPayload)
		if delta.Err != nil {
			*upstreamErr = delta.Err
			return false
		}
		if !delta.isEmpty() {
			content, finish := delta.Content, delta.FinishReason
			delta.Content, delta.FinishReason = "", ""
			if !delta.isEmpty() {
				if len(delta.ToolCalls) > 0 && !normalize(delta.ToolCalls) {
					if delta.Usage != nil {
						onDelta(Delta{Usage: delta.Usage})
					}
					return false
				}
				if argumentsGuard.Calls(0, delta.ToolCalls) {
					*upstreamErr = protocol.ErrToolArgumentsLoop
					return false
				}
				onDelta(delta)
			}
			if !emitParts(content, finish != "") {
				return false
			}
			if finish != "" {
				if textTools.Seen && finish == "stop" {
					finish = "tool_calls"
				}
				onDelta(Delta{FinishReason: finish})
			}
		}
		return true
	}
}

func (b *Bridge) CallQoderWithOpts(ctx context.Context, agent string, messages []interface{}, model string, tools interface{}, opts CallOpts, onDelta func(Delta)) error {
	physical, _ := ctx.Value(resolvedModelKey{}).(string)
	if physical == "" {
		physical = MapModel(agent, model)
	}
	current := b
	began := time.Now()
	if provider.CurrentInvocation(ctx).RouteFallback {
		remaining := time.Minute
		ctx = context.WithValue(ctx, queueBudgetKey{}, &remaining)
	}
	tools, instruction, internalTool := opts.format.prepare(tools)
	if instruction != "" {
		messages = appendFormatInstruction(messages, instruction)
	}
	for {
		emitted := false
		answer := formatAnswer{limit: streamwatch.ResponseLimit(ctx)}
		if answer.limit == 0 {
			answer.limit = streamwatch.DefaultResponseBytes
		}
		err := current.callQoderWithOpts(ctx, messages, model, physical, tools, opts, began, func(d Delta) {
			if d.Content != "" || d.Reasoning != "" || streamwatch.HasToolArguments(d.ToolCalls) {
				streamwatch.Generation(ctx, strings.TrimSpace(d.Content) != "")
			}
			if !d.isEmpty() {
				emitted = true
			}
			if internalTool {
				answer.feed(d, onDelta)
			} else {
				onDelta(d)
			}
		})
		if internalTool {
			if answer.tooLarge {
				return streamwatch.ErrResponseTooLarge
			}
			if ctx.Err() == nil {
				answer.flush(onDelta)
			}
		}
		next, _ := ctx.Value(accountFallbackKey{}).(AccountFallback)
		if err == nil || emitted || ctx.Err() != nil || next == nil || errors.Is(err, streamwatch.ErrResponseTooLarge) {
			return err
		}
		other, nextErr := next(ctx, physical, err)
		if nextErr != nil {
			return nextErr
		}
		if other == nil {
			return err
		}
		current = other
	}
}

// AccountFallback is request-local; cached bridges never retain routing state.
type AccountFallback func(context.Context, string, error) (*Bridge, error)
type accountFallbackKey struct{}
type resolvedModelKey struct{}
type continueWithCreditsKey struct{}

func WithContinueWithCredits(ctx context.Context, enabled func() bool) context.Context {
	return context.WithValue(ctx, continueWithCreditsKey{}, enabled)
}

func WithResolvedModel(ctx context.Context, model string) context.Context {
	return context.WithValue(ctx, resolvedModelKey{}, model)
}

func WithAccountFallback(ctx context.Context, next AccountFallback) context.Context {
	return context.WithValue(ctx, accountFallbackKey{}, next)
}

func (b *Bridge) callQoderWithOpts(ctx context.Context, messages []interface{}, originalModel, model string, tools interface{}, opts CallOpts, began time.Time, onDelta func(Delta)) error {
	budget := 4 * time.Minute
	if opts.Stream {
		budget = time.Hour
	}
	// 将客户端模型名（claude-sonnet-4-6 等）映射成 Qoder 上游内部 model.key（auto/qmodel_38max/gmodel/dmodel 等）。
	// 上游对未知 key 会走兜底返回内容，但不会把这次调用计入 quota，这是「请求成功但 dashboard 无用量」的根因。
	if strings.HasPrefix(strings.ToLower(model), "kmodel") || strings.Contains(strings.ToLower(model+" "+originalModel), "kimi") {
		messages = kimiToolCallText(messages)
	}
	body := DeepCopyMap(b.templateBase)

	nid := cosy.NewUUID()
	body["request_id"] = nid
	body["chat_record_id"] = nid
	body["request_set_id"] = cosy.NewUUID()
	body["session_id"] = cosy.NewUUID()
	body["stream"] = true
	body["aliyun_user_type"] = b.sess.Identity.UserType
	if b.client.fingerprint != nil {
		body["chat_task"], body["is_reply"], body["is_retry"], body["source"], body["version"], body["aliyun_user_type"] = "FREE_INPUT", true, false, 1, "3", ""
		business, _ := body["business"].(map[string]any)
		if business == nil {
			business = map[string]any{}
			body["business"] = business
		}
		business["product"], business["version"], business["model_key"] = "app", cosy.AppVersion, model
	}

	mc, _ := body["model_config"].(map[string]interface{})
	if mc == nil {
		mc = map[string]any{}
		body["model_config"] = mc
	}
	mc["key"] = model
	if opts.ReasoningSet || opts.IsReasoning {
		mc["is_reasoning"] = opts.IsReasoning
	}

	if catalog := b.thinkingCatalog.Load(); catalog != nil && opts.ReasoningSet {
		thinking := (*catalog)[model]
		enableNative := opts.IsReasoning && slices.Contains(thinking.efforts, opts.ReasoningEffort)
		disableNative := !opts.IsReasoning && thinking.canDisable
		if enableNative || disableNative {
			params, _ := body["parameters"].(map[string]any)
			if params == nil {
				params = map[string]any{}
				body["parameters"] = params
			}
			params["enable_thinking"] = enableNative
			if enableNative {
				params["reasoning_effort"] = opts.ReasoningEffort
			} else {
				delete(params, "reasoning_effort")
			}
		}
	}

	if opts.MaxTokens > 0 {
		if params, ok := body["parameters"].(map[string]interface{}); ok {
			params["max_tokens"] = opts.MaxTokens
		}
	}

	// Extract summary prompt from last user message for chat_context and business.name
	prompt := ""
	for i := len(messages) - 1; i >= 0; i-- {
		if mm, ok := messages[i].(map[string]interface{}); ok && mm["role"] == "user" {
			prompt = NormalizeMessageContent(mm)
			if prompt == "" {
				if contents, ok := mm["contents"].([]interface{}); ok {
					for _, block := range contents {
						if b, ok := block.(map[string]interface{}); ok {
							if t, ok := b["text"].(string); ok {
								prompt = t
								break
							}
						}
					}
				}
			}
			break
		}
	}

	if biz, ok := body["business"].(map[string]interface{}); ok {
		biz["id"] = cosy.NewUUID()
		biz["begin_at"] = cosy.UnixMs()
		if len(prompt) > 30 {
			biz["name"] = prompt[:30]
		} else {
			biz["name"] = prompt
		}
	}

	if cc, ok := body["chat_context"].(map[string]interface{}); ok {
		if txt, ok := cc["text"].(map[string]interface{}); ok {
			txt["text"] = prompt
		}
		if extra, ok := cc["extra"].(map[string]interface{}); ok {
			if oc, ok := extra["originalContent"].(map[string]interface{}); ok {
				oc["text"] = prompt
			}
		}
	}

	body["messages"] = messages
	var refMode, learned toolschema.RefRepair
	if tools != nil {
		body["tools"] = toolschema.Tools(tools)
		if mode, ok := b.refModes.Load(model); ok {
			refMode = mode.(toolschema.RefRepair)
			learned = refMode
			body["tools"] = refMode.Apply(body["tools"])
		}
	}

	mcSource := "system"
	if mc, ok := body["model_config"].(map[string]interface{}); ok {
		if s, ok := mc["source"].(string); ok {
			mcSource = s
		}
	}

	qurl := qoderChatStreamURL(b.region)
	if b.chatStreamURL != "" {
		qurl = b.chatStreamURL
	}
	extra := map[string]string{
		"x-model-key":    model,
		"x-model-source": mcSource,
	}

	toolCount := 0
	if list, ok := body["tools"].([]any); ok {
		toolCount = len(list)
	}
	logger.Debug("callQoder model=%s messages=%d tools=%d", model, len(messages), toolCount)

	// ---- SSE 信封重试闸门（第 3 步，参照 hub should_retry_envelope /
	// aggregate_with_envelope_retry）------------------------------------------
	// 关键形态：上游 HTTP200 建流后才在信封里投 418/5xx，连接层重试覆盖不到。
	// 闸门规则：只要「尚未向 onDelta 发出任何非空 delta」且错误属瞬时类
	// （信封 418/5xx/provider_error、传输层 TLS EOF 等），就重开上游重试，
	// 对调用方无感；已发出内容则直接上抛，避免客户端收到重复内容。
	// 客户端参数错 / 内容审核 / 401/429 经 IsTransientUpstream 判定为
	// 不可重试，快速失败。闸门做在此处，chat/claude/codex 三协议的
	// 流式与非流式路径全部自动覆盖。
	// 说明：连接阶段错误已在 openStreamLines 内部重试过；此处重开是
	// 已耗尽的连接重试不会再次进入外层；外层仅覆盖建流后的信封/读取错误。
	var lastErr error
	leased := false
	defer func() {
		if leased {
			go b.finishQueue(qurl, model, StrVal(body, "request_set_id"), began)
		}
	}()
	resume, paid := false, false
	streamHeaders := extra
	for attempt := 0; attempt <= TransientMaxRetries; attempt++ {
		if attempt > 0 && !resume {
			if serr := sleepCtx(ctx, RetryBackoff(attempt)); serr != nil {
				return lastErr
			}
			logger.Info("reopen upstream after in-stream error (try %d/%d): %v",
				attempt+1, TransientMaxRetries+1, lastErr)
		}
		resume = false
		if check, _ := ctx.Value(queueCheckKey{}).(func(context.Context) error); check != nil {
			if err := check(ctx); err != nil {
				return err
			}
		}
		emitted := false
		var upstreamErr error
		onDeltaWrapped := func(d Delta) {
			if !d.isEmpty() {
				emitted = true
			}
			onDelta(d)
		}
		dispatch := deltaDispatcher(onDeltaWrapped, &upstreamErr)
		streamErr := b.client.openStreamLines(ctx, qurl, body, streamHeaders, dispatch)
		if streamErr == nil && upstreamErr == nil {
			dispatch("data: [DONE]")
		}
		if upstreamErr != nil {
			streamwatch.AttemptResult(ctx, ErrorStatus(upstreamErr))
		}
		if upstreamErr == nil && streamErr == nil {
			// 上游正常关流但未发出任何有效 delta/usage 帧：对齐 hub
			// "empty upstream stream" 显式报错（不纳入重开闸门——
			// isRetryableStreamError 对哨兵错误自然返回 false，不重试）
			if !emitted {
				return ErrEmptyStream
			}
			if refMode != learned && model != "" {
				b.refModes.Store(model, refMode)
			}
			return nil
		}
		if upstreamErr != nil {
			lastErr = upstreamErr
		} else {
			lastErr = streamErr
		}
		var rejection *UpstreamError
		if errors.As(lastErr, &rejection) && rejection.allowanceCode != "" {
			if upstreamErr == nil {
				streamwatch.AttemptResult(ctx, 429)
			}
			enabled, _ := ctx.Value(continueWithCreditsKey{}).(func() bool)
			if !emitted && !paid && attempt < TransientMaxRetries && ctx.Err() == nil {
				if enabled != nil && !provider.CurrentInvocation(ctx).Diagnostic && enabled() {
					streamHeaders = maps.Clone(extra)
					streamHeaders["Cosy-Paid-Confirmed"] = "true"
					paid, resume = true, true
					continue
				}
				rejection.Message += "。如需消耗 Credits 继续，请由管理员开启对应设置"
			}
			return lastErr
		}
		if !emitted && !paid && !leased && attempt < TransientMaxRetries && ctx.Err() == nil &&
			!provider.CurrentInvocation(ctx).Diagnostic && rejection.rejectsToolRef() {
			if next, mode := refMode.Next(body["tools"]); mode != refMode {
				body["tools"], refMode, resume = next, mode, true
				continue
			}
		}
		if _, queued := queuedFailure(lastErr); queued {
			leased = true
		}
		if !emitted && attempt < TransientMaxRetries && ctx.Err() == nil {
			if state, ok := queuedFailure(lastErr); ok {
				ready, err := b.waitWithBudget(ctx, began.Add(budget), qurl, body, extra, state)
				if errors.Is(err, errQueueBudget) && ctx.Err() == nil {
					return queueWaitError(lastErr, err, false)
				}
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return ctx.Err()
					}
					return queueWaitError(lastErr, ctx.Err(), true)
				}
				if errors.Is(err, errQueueStalled) || errors.Is(err, context.DeadlineExceeded) {
					return queueWaitError(lastErr, err, ctx.Err() != nil)
				}
				if err != nil {
					return err
				}
				if ready {
					resume = true
					continue
				}
			}
		}
		var exhausted *streamOpenError
		if emitted || errors.As(lastErr, &exhausted) || attempt >= TransientMaxRetries || !isRetryableStreamError(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

// isRetryableStreamError 判定流内/连接错误是否值得重开上游：
// 结构化上游错误按瞬时分类判定；裸传输错误（TLS EOF 等）按传输层判定；
// ctx 取消、业务错误、内容审核等一律不可重试。
func isRetryableStreamError(err error) bool {
	if err == nil {
		return false
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return IsTransientUpstream(ue.Status, ue.Detail)
	}
	return IsTransientTransport(err)
}

// RedactRequestBodyJSON 接收原始请求 JSON 字节，深拷贝后把可能含敏感对话内容的字段
// （messages[*].content / system / input / tools[*].description 等）的字符串值替换为
// `<redacted len=N>`，保留 JSON 结构和长度信息便于排查问题，但不泄露用户对话原文。
//
// 设计：
//  1. 只对 string 类型脱敏，结构和数字保留
//  2. 长度阈值：>32 才脱敏（避免把短角色名 "user" 也替换掉）
//  3. 按字段名递归：content/text/system/input/instructions/prompt/description
//  4. 失败时退回原始内容（脱敏只是日志辅助，不能影响主流程）
func RedactRequestBodyJSON(raw []byte) string {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	redactValue(v, "")
	out, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(out)
}

// sensitiveFieldNames 命中后其字符串子值会被脱敏（递归进数组/对象继续处理）
var sensitiveFieldNames = map[string]bool{
	"content":      true,
	"text":         true,
	"system":       true,
	"input":        true,
	"instructions": true,
	"prompt":       true,
	"description":  true,
}

func redactValue(v interface{}, parentField string) {
	switch x := v.(type) {
	case map[string]interface{}:
		for k, child := range x {
			if s, ok := child.(string); ok {
				if (sensitiveFieldNames[k] || sensitiveFieldNames[parentField]) && len(s) > 32 {
					x[k] = fmt.Sprintf("<redacted len=%d>", len(s))
				}
				continue
			}
			redactValue(child, k)
		}
	case []interface{}:
		for i, item := range x {
			if s, ok := item.(string); ok {
				if sensitiveFieldNames[parentField] && len(s) > 32 {
					x[i] = fmt.Sprintf("<redacted len=%d>", len(s))
				}
				continue
			}
			redactValue(item, parentField)
		}
	}
}

func StrVal(m map[string]interface{}, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func StrValDefault(m map[string]interface{}, key, def string) string {
	if v, ok := m[key].(string); ok && v != "" {
		return v
	}
	return def
}

// InferAgent 根据模型名启发式推断 agent 类型，用于 chat/completions 这种多 agent 共用 endpoint
// 时选择正确的映射桶。模型名命中关键字按 gemini > claude > 默认 codex。
func InferAgent(model string) string {
	low := strings.ToLower(model)
	switch {
	case strings.Contains(low, "gemini"):
		return "gemini"
	case strings.Contains(low, "claude"), strings.Contains(low, "sonnet"), strings.Contains(low, "opus"), strings.Contains(low, "haiku"):
		return "claude"
	default:
		return "codex"
	}
}

// defaultModelMapping 是当用户未在 Settings.ModelMappings 中配置时，bridge 的内置兜底映射。
// 采用「家族关键字 → Qoder model.key」形式，依赖下面 mapModel 的双向 substring 模糊匹配，
// 一条 "sonnet" 即可覆盖 claude-sonnet-4-6 / claude-sonnet-4-20250514 等所有变体。
//
// 设计原则：默认表只负责让请求落到合法 SKU 不出错，差异化由用户在 UI 自行覆盖。
// Qoder 上游合法 key 见 /v1/models 返回，随上游变化动态调整。
// GPT / Gemini 没有专属 SKU，统一映射到主力档 performance —— 既不浪费 ultimate 高 price_factor，
// 也不被 lite 限频；想分档（如 gpt-5→ultimate / gpt-5-mini→efficient）请在 UI 配置。
var defaultModelMapping = map[string]string{
	// Claude 三档
	"opus":   "qmodel_38max",
	"sonnet": "gmodel",
	"haiku":  "qfmodel",
	// 非 Claude 家族兜底
	"gpt":    "dmodel",
	"gemini": "gmodel",
}

var displaySeparators = strings.NewReplacer("-", "", "_", "", " ", "")

func DisplayNameKey(name string) string {
	return displaySeparators.Replace(strings.ToLower(strings.TrimSpace(name)))
}

// Directory display aliases from qoder2api c8e0aea, indexed by DisplayNameKey.
var upstreamDisplayAliases = map[string]string{
	"qwen4maxpreview": "qmodel_latest", "qwen4max": "qmodel_latest",
	"qwen3.8max": "qmodel_38max", "qwen3.8maxpreview": "qmodel_38max", "qwen3.8flash": "qfmodel",
	"step5preview": "jmodel", "step5": "jmodel", "hungerg": "jmodel",
	"deepseekv4pro": "dmodel", "deepseekflash": "dfmodel",
	"glm5.4": "gmodel_latest", "glm5.3": "gmodel", "glm5.3flash": "gfmodel",
	"kimik3.2flash": "kmodel", "mimov2.6pro": "xmodel",
	"kimik3.1pro": "kmodel_latest", "kimik2.8preview": "kmodel", "minimaxm3.1flash": "mmodel",
	"ultimate": "ultimate", "efficient": "efficient",
}

func BuiltinModelAlias(model string) string {
	if model == "" {
		return ""
	}
	if mapped := upstreamDisplayAliases[DisplayNameKey(model)]; mapped != "" {
		return mapped
	}
	return lookupMapping(model, defaultModelMapping)
}

func MapModel(agent, model string) string {
	if model == "" {
		return model
	}

	if mapped := ConfiguredModel(agent, model); mapped != "" {
		return mapped
	}
	if mapped := BuiltinModelAlias(model); mapped != "" {
		return mapped
	}
	return strings.ToLower(strings.TrimSpace(model))
}

func ConfiguredModel(agent, model string) string {
	settings, _ := account.LoadSettings()

	// 1. agent 维度的用户配置优先（信任用户配置值，UI 已限制为上游合法 key）
	if settings != nil && agent != "" {
		if table, ok := settings.ModelMappings[agent]; ok && len(table) > 0 {
			if mapped := lookupMapping(model, table); mapped != "" {
				return mapped
			}
		}
	}

	// 2. 兼容旧的扁平 ModelMapping（仅当未配置 agent 桶时生效）
	if settings != nil && len(settings.ModelMapping) > 0 {
		if mapped := lookupMapping(model, settings.ModelMapping); mapped != "" {
			return mapped
		}
	}

	return ""
}

// lookupMapping 在单张映射表内执行：精确匹配 → 长度倒序 + 双向 substring 模糊匹配。
// 未命中返回空串。
func lookupMapping(model string, table map[string]string) string {
	if len(table) == 0 {
		return ""
	}
	// 1. 精确命中
	if v, ok := table[model]; ok && v != "" {
		return v
	}
	// 2. 长度倒序，确保 "claude-sonnet-4-6" 优先于 "sonnet" 命中
	type kv struct{ src, dst string }
	pairs := make([]kv, 0, len(table))
	for k, v := range table {
		if k == "" || v == "" {
			continue
		}
		pairs = append(pairs, kv{k, v})
	}
	sort.Slice(pairs, func(i, j int) bool { return len(pairs[i].src) > len(pairs[j].src) })
	mLow := strings.ToLower(model)
	for _, p := range pairs {
		sLow := strings.ToLower(p.src)
		if strings.Contains(mLow, sLow) || strings.Contains(sLow, mLow) {
			return p.dst
		}
	}
	return ""
}
