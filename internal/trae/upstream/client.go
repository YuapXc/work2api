// Adapted from mmqz/cpa-multi-plugins, MIT; see NOTICE.md.
package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/trae/auth"
)

type ErrKind int

const (
	ErrNone          ErrKind = iota // 成功
	ErrPlanLimit                    // 1005 + plan → 权益不足（硬冷却 12h）
	ErrSoftRate                     // 429 → 短冷却 60s
	ErrSessionDead                  // 401 + Cloud-IDE-JWT 失效 → 禁用
	ErrNotFound                     // 404 → 短冷却 60s 不累计 errCount
	ErrServer                       // 5xx
	ErrClient                       // 其他 4xx
	ErrInputTooLarge                // v0.12.50: 413/过大文案 → 请求级问题，不冷却账号
	ErrModelUnavailable
	ErrModelPlan
	ErrContextWindow
	ErrChannelRejected
)

func (k ErrKind) String() string {
	switch k {
	case ErrPlanLimit:
		return "plan_limit"
	case ErrChannelRejected:
		return "channel_rejected"
	case ErrSoftRate:
		return "soft_rate"
	case ErrSessionDead:
		return "session_dead"
	case ErrNotFound:
		return "not_found"
	case ErrServer:
		return "server"
	case ErrClient:
		return "client"
	case ErrInputTooLarge:
		return "input_too_large"
	case ErrModelPlan:
		return "model_plan_unavailable"
	case ErrContextWindow:
		return "account_context_window"
	case ErrModelUnavailable:
		return "model_unavailable"
	default:
		return "none"
	}
}

type Error struct {
	Kind             ErrKind
	Status           int
	Msg              string
	BizCode          int32
	permanentRefresh bool
}

func (e *Error) Error() string {
	if e.BizCode != 0 {
		return fmt.Sprintf("upstream biz_code=%d: %s", e.BizCode, e.Msg)
	}
	return fmt.Sprintf("upstream %s (http %d): %s", e.Kind, e.Status, e.Msg)
}
func bizError(code int32, prefix, upstreamMsg string) *Error {
	detail := strings.TrimSpace(upstreamMsg)
	if detail == "" {
		if code == 9074 || code == 4011 {
			detail = "当前参与用户太多，请稍后再试"
		} else {
			detail = "Token 已过期，请重新登录"
		}
	}
	msg := fmt.Sprintf("%s (code=%d): %s", prefix, code, detail)
	kind := ErrSessionDead
	if code == 9074 || code == 4011 {
		kind = ErrSoftRate
	}
	return &Error{Kind: kind, Msg: msg, BizCode: code}
}

// Require explicit input/context size language, not token-rate or queue limits.
var inputTooLargeMarkers = []string{
	"context length", "context_length_exceeded", "prompt is too long", "maximum context", "context window", "request entity too large",
	"input too large", "input too long", "prompt too long", "message too long",
	"messages too long", "history too long", "request payload too large", "request body too large",
	"输入过长", "内容过长", "上下文过长", "上下文长度", "超出模型上限",
}

func MsgIndicatesInputTooLarge(s string) bool {
	lower := strings.ToLower(s)
	for _, m := range inputTooLargeMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}
func Classify(status int, body string) ErrKind {
	code := BusinessCode([]byte(body))
	if status == http.StatusRequestEntityTooLarge {
		return ErrInputTooLarge
	}
	// Explicit transport status wins over incidental words in an error message.
	if status == http.StatusUnauthorized {
		return ErrSessionDead
	}
	if status < 400 && (code == 401 || code == 1001) {
		return ErrSessionDead
	}
	if code == 4011 {
		var detail struct {
			Message, Msg string
			Error        struct{ Message, Msg string }
		}
		if json.Unmarshal([]byte(body), &detail) == nil && (channelRefusal(detail.Message) || channelRefusal(detail.Msg) || channelRefusal(detail.Error.Message) || channelRefusal(detail.Error.Msg)) {
			return ErrChannelRejected
		}
	}
	if code == 4026 {
		return ErrContextWindow
	}
	if status == http.StatusTooManyRequests || code == 4011 {
		return ErrSoftRate
	}
	if code == 1005 {
		if HasPlan([]byte(body)) {
			return ErrModelPlan
		}
		return ErrPlanLimit
	}
	if code == 4008 || status == http.StatusPaymentRequired {
		return ErrPlanLimit
	}
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	if status >= 400 && MsgIndicatesInputTooLarge(body) {
		return ErrInputTooLarge
	}
	if status >= 500 {
		return ErrServer
	}
	if status >= 400 && status < 500 && code == 4001 {
		return ErrModelUnavailable
	}
	if status >= 400 {
		return ErrClient
	}
	return ErrNone
}

func HasPlan(body []byte) bool {
	var node map[string]json.RawMessage
	if json.Unmarshal(body, &node) != nil {
		return false
	}
	raw := node["extra"]
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = []byte(text)
	}
	var extra map[string]json.RawMessage
	if json.Unmarshal(raw, &extra) != nil {
		return false
	}
	plan := bytes.TrimSpace(extra["plan"])
	return len(plan) > 0 && string(plan) != "null"
}

func BusinessCode(body []byte) int64 {
	var doc struct {
		Code    json.Number     `json:"code"`
		BizCode json.Number     `json:"biz_code"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return 0
	}
	if doc.Code != "" && doc.Code != "0" {
		n, _ := doc.Code.Int64()
		return n
	}
	if doc.BizCode != "" && doc.BizCode != "0" {
		n, _ := doc.BizCode.Int64()
		return n
	}
	if len(doc.Error) > 0 && doc.Error[0] == '{' {
		var inner struct {
			Code json.Number `json:"code"`
		}
		if json.Unmarshal(doc.Error, &inner) == nil && inner.Code != "" {
			n, _ := inner.Code.Int64()
			return n
		}
	}
	return 0
}

type Client struct {
	FallbackConsole func(*auth.Auth) bool
	EnterpriseHost  string
	HTTP            *http.Client
	StreamHTTP      *http.Client

	AgentHost string // https://trae-api-cn.mchost.guru
	UgHost    string // https://api.trae.cn
	OAuthHost string // https://api.trae.com.cn
	ClientID  string // en1oxy7wnw8j9n
}

func New() *Client {
	tr := &http.Transport{
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second, // 首字节兜底（长推理预留），不限制整流时长
	}
	return &Client{
		EnterpriseHost: "https://console.enterprise.trae.cn", HTTP: &http.Client{Timeout: 120 * time.Second, Transport: tr},
		StreamHTTP: &http.Client{Transport: tr}, // 无总超时
		AgentHost:  AgentHost,
		UgHost:     UgHost,
		OAuthHost:  OAuthHost,
		ClientID:   ClientID,
	}
}

func (c *Client) agentBase() string { return c.AgentHost }
func (c *Client) agentBaseFor(console bool) string {
	if console {
		return c.EnterpriseHost
	}
	return c.AgentHost
}
func (c *Client) ugBase() string    { return c.UgHost }
func (c *Client) oauthBase() string { return c.OAuthHost }
func (c *Client) doJSON(req *http.Request) (json.RawMessage, error) {
	return c.readJSONLimit(req, 1<<20)
}
func (c *Client) readJSONLimit(req *http.Request, limit int64) (json.RawMessage, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("Trae response exceeds size limit")
	}
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200), BizCode: int32(BusinessCode(raw))}
	}
	return raw, nil
}
func (c *Client) RefreshToken(a *auth.Auth) error {
	a.Lock()
	defer a.Unlock()
	if a.RefreshRefused {
		return expiredRefresh()
	}
	return c.refreshLocked(a)
}
func (c *Client) RefreshTokenIfNeeded(a *auth.Auth, skew time.Duration) (bool, error) {
	a.Lock()
	defer a.Unlock()
	if !a.NeedsRefreshLocked(skew) && !auth.IssuedTooLongLocked(a.AccessToken) && !a.RefreshExpiryDueLocked() {
		return false, nil
	}
	if a.RefreshRefused {
		return false, expiredRefresh()
	}
	if err := c.refreshLocked(a); err != nil {
		return false, err
	}
	return true, nil
}
func (c *Client) refreshLocked(a *auth.Auth) error {
	if strings.TrimSpace(a.RefreshToken) == "" {
		return fmt.Errorf("no refreshToken")
	}
	if err := c.boundExchangeLocked(a); err != nil {
		var fault *Error
		if errors.As(err, &fault) && (fault.Kind == ErrSoftRate || fault.permanentRefresh) {
			return err
		}
		log.Printf("Trae device-bound refresh unavailable; trying legacy exchange for the same product")
	} else {
		return nil
	}
	lineageClient := ClientIDFor(strings.ToLower(strings.TrimSpace(a.Variant)))
	hosts := exchangeHosts(a.APIHost, c.OAuthHost)
	body := map[string]any{
		"ClientID":     lineageClient,
		"RefreshToken": a.RefreshToken, // 已持 a 写锁，直接读
		"ClientSecret": "-",
		"UserID":       "",
	}
	raw, _ := json.Marshal(body)
	var data json.RawMessage
	var lastErr error
	for _, host := range hosts {
		req, err := http.NewRequest(http.MethodPost, host+EpExchange, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		OAuthHeaders(req)
		data, lastErr = c.doJSON(req)
		if lastErr == nil {
			if refreshRejected(data) {
				return expiredRefresh()
			}
			break
		}
		var fault *Error
		if errors.As(lastErr, &fault) {
			if fault.BizCode == 10101 || fault.Status < 500 && refreshRejected([]byte(fault.Msg)) {
				return expiredRefresh()
			}
			if fault.Status == http.StatusTooManyRequests {
				return lastErr
			}
		}
	}
	if lastErr != nil {
		return lastErr
	}
	var resp struct {
		Result struct {
			Token               string `json:"Token"`
			TokenExpireAt       int64  `json:"TokenExpireAt"`
			TokenExpireDuration int64  `json:"TokenExpireDuration"`
			RefreshToken        string `json:"RefreshToken"`
			RefreshExpireAt     int64  `json:"RefreshExpireAt"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("exchange parse: %w", err)
	}
	if resp.Result.Token == "" {
		return fmt.Errorf("refresh_failed: no token in response — re-login required")
	}
	log.Printf("exchange refresh: uid=%s variant=%q client=%s", a.UID, a.Variant, lineageClient)
	a.AccessToken = resp.Result.Token
	a.ApplyRefreshExpiryLocked(resp.Result.RefreshToken, resp.Result.RefreshExpireAt)
	if resp.Result.TokenExpireAt > 0 {
		a.ExpiresAt = normalizeExpiresAt(resp.Result.TokenExpireAt)
	} else if resp.Result.TokenExpireDuration > 0 {
		a.ExpiresAt = time.Now().Add(time.Duration(resp.Result.TokenExpireDuration) * time.Second).Unix()
	}
	return nil
}
func normalizeExpiresAt(v int64) int64 {
	if v > 1e12 {
		return v / 1000
	}
	return v
}
func (c *Client) ChatStream(a *auth.Auth, body []byte, resolvedModel string) (rc io.ReadCloser, status int, respBody []byte, err error) {
	rc, status, respBody, _, err = c.ChatStreamWithHeaders(a, body, resolvedModel)
	return
}
func (c *Client) ChatStreamWithHeaders(a *auth.Auth, body []byte, resolvedModel string) (rc io.ReadCloser, status int, respBody []byte, headers http.Header, err error) {
	prepared := PrepareBodyResolved(body, a.Variant, resolvedModel)
	return c.ChatPreparedStreamWithHeaders(a, prepared, a.UsesEnterpriseConsole())
}

// prepared is request-local and already normalized for this identity/model.
func (c *Client) ChatPreparedStreamWithHeaders(a *auth.Auth, prepared []byte, console bool, desktop ...bool) (rc io.ReadCloser, status int, respBody []byte, headers http.Header, err error) {
	req, err := http.NewRequest(http.MethodPost, c.agentBaseFor(console)+EpChat, bytes.NewReader(prepared))
	if err != nil {
		return nil, 0, nil, nil, err
	}
	SOLOHeaders(req, a, true)
	if !console && len(desktop) > 0 && desktop[0] {
		desktopVersionHeaders(req)
	}
	hc := c.HTTP
	if c.StreamHTTP != nil {
		hc = c.StreamHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("chat_stream uid=%s: transport error: %v", a.UID, err)
		return nil, 0, nil, nil, err
	}
	if resp.StatusCode >= 400 || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		readCtx := req.Context()
		if resp.Request != nil {
			readCtx = resp.Request.Context()
		}
		raw, readErr := streamwatch.ReadAndCloseErrorBody(readCtx, resp.Body)
		if readErr != nil {
			return nil, resp.StatusCode, nil, resp.Header.Clone(), readErr
		}
		kind := Classify(resp.StatusCode, string(raw))
		log.Printf("Trae upstream status=%d kind=%s", resp.StatusCode, kind)
		return nil, resp.StatusCode, raw, resp.Header.Clone(), nil
	}
	return resp.Body, resp.StatusCode, nil, resp.Header.Clone(), nil
}

type ModelInfo struct {
	Desktop                bool             `json:"desktop,omitempty"`
	Function               string           `json:"function,omitempty"`
	SoloAgent              bool             `json:"solo_agent,omitempty"`
	NativeModel            string           `json:"native_model,omitempty"`
	MaxFunction            string           `json:"max_function,omitempty"`
	MaxNativeModel         string           `json:"max_native_model,omitempty"`
	MaxNativeTokens        int64            `json:"max_native_tokens,omitempty"`
	AccountPlan            *int             `json:"-"`
	ConfigName             string           `json:"config_name,omitempty"`
	SupportsMaxMode        bool             `json:"supports_max_mode,omitempty"`
	MaxContextWindow       int64            `json:"max_context_window,omitempty"`
	UseMaxMode             bool             `json:"-"`
	ConsoleRoute           bool             `json:"-"`
	Enterprise             *EnterpriseModel `json:"enterprise,omitempty"`
	ReasoningOptions       []string         `json:"reasoning_options,omitempty"`
	DefaultReasoning       string           `json:"default_reasoning,omitempty"`
	ID                     string
	Name                   string
	ContextWindow          int64 // = context_window_tokens.dev（目录未给则 0）
	MaxTokens              int64
	Multimodal             *bool        `json:"multimodal,omitempty"`
	Capability             string       `json:"capability,omitempty"`
	ThinkingControl        *bool        `json:"thinking_control,omitempty"`
	ToolResponseMultimodal *bool        `json:"tool_response_multimodal,omitempty"`
	EntitlementCosts       []float64    `json:"entitlement_usage_cost,omitempty"`
	Pricing                []ModelPrice `json:"pricing,omitempty"`
}

type DirectConfig struct{ URL, Key string }
type EnterpriseModel struct {
	Direct    *DirectConfig `json:"-"`
	ModelName string        `json:"model_name,omitempty"`
	Provider  string        `json:"provider,omitempty"`
	PromptMax int64         `json:"prompt_max_tokens,omitempty"`
}

var soloAgentOnlyDeadNames = map[string]struct{}{
	"agnes-2.0-flash":   {},
	"agnes-agent-x":     {},
	"deepseek-v4-flash": {},
	"deepseek-v4-pro":   {},
}

func configIsSoloAgentOnly(configName string) bool {
	_, dead := soloAgentOnlyDeadNames[strings.ToLower(configName)]
	return dead
}

type modelConfig struct {
	ConfigName          string          `json:"config_name"`
	ConfigSource        json.RawMessage `json:"config_source"`
	Status              *bool           `json:"status"`
	Custom              bool            `json:"is_custom_model"`
	Usage               string          `json:"usage"`
	Provider            string          `json:"provider"`
	DisplayName         string          `json:"display_name"`
	DisplayModelName    string          `json:"display_model_name"`
	Multimodal          *bool           `json:"multimodal"`
	ConfigSwitch        *bool           `json:"config_switch"`
	IsInvisibleToUser   *bool           `json:"is_invisible_to_user"`
	ContextWindowTokens struct {
		Dev int64 `json:"dev"`
		Max int64 `json:"max"`
	} `json:"context_window_tokens"`
	DisplayConfig         modelDisplay    `json:"display_config"`
	Contact               json.RawMessage `json:"display_contact_config"`
	ReasoningEffortConfig struct {
		SupportThinking *bool             `json:"support_thinking"`
		Options         []json.RawMessage `json:"options"`
		DefaultLevel    string            `json:"default_level"`
	} `json:"reasoning_effort_config"`
	Details []struct {
		ModelName       string          `json:"model_name"`
		CustomConfig    json.RawMessage `json:"custom_config"`
		Provider        string          `json:"provider"`
		PromptMax       int64           `json:"prompt_max_tokens"`
		MaxTokens       int64           `json:"max_tokens"`
		EntitlementCost json.RawMessage `json:"model_entitlement_usage_cost"`
	} `json:"model_detail_list"`
}

func (c *Client) FetchModels(a *auth.Auth) ([]ModelInfo, error) {
	enterpriseRoute := a.UsesEnterpriseConsole()
	if !a.EnterpriseConsole {
		groups, err := c.personalModelGroups(a)
		if err != nil {
			return nil, err
		}
		return c.parseModelConfigs(a, false, groups)
	}
	body := map[string]any{
		"function":            FunctionFor(a.Variant),
		"config_names":        nil,
		"need_prompt":         false,
		"current_config_info": nil,
		"poly_prompt":         true,
		"mode_type":           nil,
		"agent_type":          nil,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.agentBaseFor(enterpriseRoute)+EpModels, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	SOLOHeaders(req, a, false)
	data, err := c.doJSON(req)
	if enterpriseRoute && !a.UsesEnterpriseConsole() {
		return c.FetchModels(a)
	}
	var fault *Error
	if a.UsesEnterpriseConsole() && (BusinessCode(data) == 4245 || errors.As(err, &fault) && fault.BizCode == 4245) {
		changed := false
		if c.FallbackConsole != nil {
			changed = c.FallbackConsole(a)
		} else {
			var saveErr error
			changed, saveErr = a.FallbackToConsumer()
			if saveErr != nil {
				log.Printf("trae console fallback persistence failed: %T", saveErr)
			}
		}
		if changed {
			return c.FetchModels(a)
		}
	}
	if err != nil {
		return nil, err
	}
	list, err := decodeModelConfigList(data)
	if err != nil {
		return nil, err
	}
	return c.parseModelConfigs(a, enterpriseRoute, []modelConfigGroup{{Configs: list}})
}

func (c *Client) parseModelConfigs(a *auth.Auth, enterpriseRoute bool, groups []modelConfigGroup) ([]ModelInfo, error) {
	out := []ModelInfo{}
	rawEntries := 0
	var plan *int
	planRead := false
	for _, group := range groups {
		for _, cfg := range group.Configs {
			if cfg.ConfigName == "" {
				continue
			}
			rawEntries++
			if cfg.ConfigSwitch != nil && !*cfg.ConfigSwitch {
				continue // 已下线开关
			}
			if cfg.IsInvisibleToUser != nil && *cfg.IsInvisibleToUser {
				continue // 内部配置，非用户可选模型
			}
			source := strings.Trim(strings.TrimSpace(string(cfg.ConfigSource)), `"`)
			enterprise := source == "2" && enterpriseRoute
			if cfg.DisplayConfig.Invisible || cfg.Usage != "" && cfg.Usage != "chat_completion" {
				continue
			}
			name := cfg.DisplayConfig.DisplayName
			if enterprise {
				if cfg.Status != nil && !*cfg.Status {
					continue
				}
				if name == "" {
					name = cfg.DisplayName
				}
				if name == "" {
					name = cfg.DisplayModelName
				}
				if name == "" {
					name = cfg.ConfigName
				}
			} else if source == "2" || source == "3" || name == "" || cfg.Custom || strings.HasPrefix(strings.ToLower(cfg.ConfigName), "custom_model") || cfg.DisplayConfig.Custom || builderPresent(cfg.DisplayConfig.Builder) {
				continue
			}
			if group.Function == "" && configIsSoloAgentOnly(cfg.ConfigName) {
				continue
			}
			if !a.EnterpriseConsole && !IsIntlVariant(a.Variant) {
				if identities := modelPlanIDs(cfg.Contact); len(identities) > 0 {
					if !planRead {
						planRead = true
						if usage, err := c.UserEntUsage(a); err == nil {
							plan = usage.cnPlan()
						}
					}
					if plan != nil && !slices.Contains(identities, *plan) {
						continue
					}
				}
			}
			maxTokens := int64(0)
			selected := -1
			costs := []float64{}
			for i, detail := range cfg.Details {
				if detail.ModelName != "" && (selected < 0 || strings.HasSuffix(detail.ModelName, "__dev") && !strings.HasSuffix(cfg.Details[selected].ModelName, "__dev")) {
					selected = i
				}
				var cost *float64
				if json.Unmarshal(detail.EntitlementCost, &cost) == nil && cost != nil && *cost >= 0 {
					costs = append(costs, *cost)
				}
				if detail.MaxTokens > 0 && (maxTokens == 0 || detail.MaxTokens < maxTokens) {
					maxTokens = detail.MaxTokens
				}
			}
			var enterpriseInfo *EnterpriseModel
			multimodal := cfg.DisplayConfig.Multimodal
			if cfg.Multimodal != nil {
				multimodal = cfg.Multimodal
			}
			if enterprise {
				enterpriseInfo = &EnterpriseModel{Provider: cfg.Provider}
				maxTokens = 0
				if selected >= 0 {
					d := cfg.Details[selected]
					enterpriseInfo.ModelName, enterpriseInfo.PromptMax = d.ModelName, d.PromptMax
					if enterpriseInfo.Provider == "" {
						enterpriseInfo.Provider = d.Provider
					}
					maxTokens = max(d.MaxTokens, 0)
					enterpriseInfo.Direct = directConfig(enterpriseInfo.Provider, d.CustomConfig)
				}
			}
			options := []string{}
			for _, raw := range cfg.ReasoningEffortConfig.Options {
				var option string
				if json.Unmarshal(raw, &option) == nil && NativeEffortName(option) != "" && !slices.Contains(options, option) {
					options = append(options, option)
				}
			}
			nativeModel := ""
			maxNativeModel := ""
			var maxNativeTokens int64
			if group.Function != "" {
				for _, detail := range cfg.Details {
					if strings.HasSuffix(detail.ModelName, "__max") {
						maxNativeModel, maxNativeTokens = detail.ModelName, detail.MaxTokens
						break
					}
				}
			}
			if group.Function != "" && selected >= 0 && strings.HasSuffix(cfg.Details[selected].ModelName, "__dev") {
				nativeModel = cfg.Details[selected].ModelName
				if n := cfg.Details[selected].MaxTokens; n > 0 {
					maxTokens = n
				}
			}
			out = append(out, ModelInfo{
				Function: group.Function, NativeModel: nativeModel, Desktop: group.Desktop,
				MaxNativeModel: maxNativeModel, MaxNativeTokens: maxNativeTokens,
				ConfigName:      cfg.ConfigName,
				Enterprise:      enterpriseInfo,
				SupportsMaxMode: cfg.DisplayConfig.MaxMode, MaxContextWindow: cfg.ContextWindowTokens.Max,
				ConsoleRoute:           enterpriseRoute,
				ReasoningOptions:       options,
				DefaultReasoning:       cfg.ReasoningEffortConfig.DefaultLevel,
				ID:                     cfg.ConfigName,
				Name:                   name,
				ContextWindow:          cfg.ContextWindowTokens.Dev,
				MaxTokens:              maxTokens,
				Multimodal:             multimodal,
				Capability:             cfg.DisplayConfig.Capability,
				ThinkingControl:        cfg.ReasoningEffortConfig.SupportThinking,
				ToolResponseMultimodal: cfg.DisplayConfig.ToolResponseMultimodal,
				EntitlementCosts:       costs,
				Pricing:                []ModelPrice{parseModelPrice(cfg.Contact, a.Variant)},
			})
		}
	}
	if rawEntries == 0 && !a.EnterpriseConsole {
		return nil, errors.New("Trae returned no model entries")
	}
	presets := map[string]bool{}
	for _, m := range out {
		if m.Enterprise == nil {
			presets[strings.ToLower(m.ID)] = true
		}
	}
	for i := range out {
		out[i].AccountPlan = plan
		if out[i].Enterprise != nil && presets[strings.ToLower(out[i].ID)] {
			out[i].ID = out[i].EnterpriseID()
		}
	}
	return mergeFunctionModels(out), nil
}

func (m ModelInfo) EnterpriseID() string {
	if m.Enterprise == nil {
		return ""
	}
	name := m.ConfigName
	if name == "" {
		name = m.ID
	}
	provider := strings.TrimSpace(m.Enterprise.Provider)
	if provider == "" {
		provider = "enterprise"
	}
	return provider + "//" + name
}

func (m ModelInfo) MatchesID(id string) bool {
	return strings.EqualFold(m.ID, id) || m.Enterprise != nil && strings.EqualFold(m.EnterpriseID(), id)
}

type CheckinStatusResult struct {
	RewardCredits *int64 `json:"-"`
	CheckedIn     bool   `json:"checked_in"`
	DidCheckedIn  bool   `json:"did_checked_in"`
	Credits       int64  `json:"credits"`
	ExtraCredits  int64  `json:"extra_credits"`
	Enable        bool   `json:"enable"`
	Code          int32  `json:"code"` // 业务码：0=成功，9074=活动校验拒绝，其他=会话类失败
	Message       string `json:"message"`
	SchemeUsed    string `json:"-"`
	ReqSourceUsed string `json:"-"`
}

const (
	UgSchemeCloudIDEJWT = "Cloud-IDE-JWT"
	UgSchemeBearer      = "Bearer"
)

func ugCheckinReqSourcesFor(variant string) []string {
	if strings.ToLower(strings.TrimSpace(variant)) == "solo" {
		return []string{
			`{"req_source":2}`,
			`{"req_source":1}`,
			`{}`,
		}
	}
	return []string{
		`{"req_source":1}`,
		`{}`,
		`{"req_source":2}`,
	}
}
func ugBodyLabel(body string) string {
	switch body {
	case `{"req_source":1}`:
		return "req_source=1"
	case `{"req_source":2}`:
		return "req_source=2"
	case `{}`:
		return "empty"
	}
	return body
}
func ugProbeDetail(a *auth.Auth, attempted []string) string {
	if len(attempted) == 0 {
		return fmt.Sprintf("[无已尝试组合; variant=%s device_id_set=%v]",
			strings.TrimSpace(a.Variant), strings.TrimSpace(a.DeviceID) != "")
	}
	return fmt.Sprintf("[已尝试 %d 组合 %s 全部被拒; variant=%s device_id_set=%v]",
		len(attempted), strings.Join(attempted, ","),
		strings.TrimSpace(a.Variant), strings.TrimSpace(a.DeviceID) != "")
}
func ugCheckinSchemes() []string {
	return []string{UgSchemeCloudIDEJWT, UgSchemeBearer}
}

const checkinDeviceDigits = 16

func NewCheckinDeviceID() string {
	max := new(big.Int).Exp(big.NewInt(10), big.NewInt(checkinDeviceDigits), nil)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return fmt.Sprintf("%0*d", checkinDeviceDigits, time.Now().UnixMilli())
	}
	return fmt.Sprintf("%0*d", checkinDeviceDigits, n.Int64())
}
func checkinDeviceArg(a *auth.Auth, deviceID []string) string {
	if len(deviceID) > 0 && deviceID[0] != "" {
		return deviceID[0]
	}
	return CheckinDeviceFor(a)
}
func isNumericIDShape(s string) bool {
	if len(s) < 8 || len(s) > 24 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
func CheckinDeviceFor(a *auth.Auth) string {
	if a != nil {
		if d := strings.TrimSpace(a.DeviceID); isNumericIDShape(d) {
			return d
		}
	}
	return NewCheckinDeviceID()
}
func RotateCheckinDevice(a *auth.Auth) bool {
	if a == nil {
		return false
	}
	a.Lock()
	defer a.Unlock()
	a.DeviceID = NewCheckinDeviceID()
	return true
}
func ugCheckinRequest(a *auth.Auth, method, url, body, scheme, deviceID string) (*http.Request, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		return nil, err
	}
	ugBaseHeaders(req, a)
	if deviceID != "" {
		req.Header.Set("X-Device-Id", deviceID)
	}
	if scheme == UgSchemeBearer {
		req.Header.Set("Authorization", "Bearer "+a.JWT()) // 读锁快照
	} else {
		req.Header.Set("Authorization", UgSchemeCloudIDEJWT+" "+a.JWT()) // 读锁快照
	}
	return req, nil
}
func (c *Client) ugCheckinOnce(a *auth.Auth, method, url, body, scheme, deviceID string) (int32, string, []byte, error) {
	req, err := ugCheckinRequest(a, method, url, body, scheme, deviceID)
	if err != nil {
		return 0, "", nil, err
	}
	data, err := c.doJSON(req)
	if err != nil {
		return 0, "", nil, err
	}
	var reply struct {
		Code    int32  `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return 0, "", nil, fmt.Errorf("checkin %s parse: %w", strings.ToLower(method), err)
	}
	return reply.Code, reply.Message, data, nil
}

func (c *Client) CheckinStatus(a *auth.Auth, deviceID ...string) (*CheckinStatusResult, error) {
	did := checkinDeviceArg(a, deviceID)
	bodies := ugCheckinReqSourcesFor(a.Variant)
	attempted := make([]string, 0, len(bodies)*2) // v0.12.45: 实际尝试的 body×scheme
	var lastBiz *Error
	for _, body := range bodies {
		for _, scheme := range ugCheckinSchemes() {
			code, msg, data, err := c.ugCheckinOnce(a, http.MethodPost, c.ugBase()+EpCheckinStatus, body, scheme, did)
			if err != nil {
				return nil, err
			}
			attempted = append(attempted, ugBodyLabel(body)+"×"+scheme)
			if code == 0 {
				var resp CheckinStatusResult
				if err := json.Unmarshal(data, &resp); err != nil {
					return nil, fmt.Errorf("checkin status parse: %w", err)
				}
				resp.RewardCredits = checkinReward(data)
				resp.SchemeUsed = scheme
				resp.ReqSourceUsed = body
				return &resp, nil
			}
			log.Printf("checkin status: %s scheme %s -> biz_code=%d msg=%q", ugBodyLabel(body), scheme, code, msg)
			lastBiz = bizError(code, "获取签到状态失败", msg)
			if code == 401 || code == 1001 || code == 4011 {
				return nil, lastBiz
			}
			if code == 9074 {
				break // 活动校验拒绝：换 req_source 再试（v0.12.41），同源换鉴权方案无意义
			}
		}
	}
	if lastBiz != nil {
		lastBiz.Msg += " " + ugProbeDetail(a, attempted)
	}
	return nil, lastBiz
}

type CheckinClaimResult struct {
	Code          int32  `json:"code"`
	Message       string `json:"message"`
	ClaimCredits  *int64 `json:"-"`
	SchemeUsed    string `json:"-"`
	ReqSourceUsed string `json:"-"`
}

func (c *Client) CheckinClaim(a *auth.Auth, deviceID ...string) (*CheckinClaimResult, error) {
	did := checkinDeviceArg(a, deviceID)
	bodies := ugCheckinReqSourcesFor(a.Variant)
	attempted := make([]string, 0, len(bodies)*2) // v0.12.45: 实际尝试的 body×scheme
	var lastBiz *Error
	for _, body := range bodies {
		for _, scheme := range ugCheckinSchemes() {
			code, msg, data, err := c.ugCheckinOnce(a, http.MethodPost, c.ugBase()+EpCheckinClaim, body, scheme, did)
			if err != nil {
				return nil, err
			}
			attempted = append(attempted, ugBodyLabel(body)+"×"+scheme)
			if code == 0 {
				var resp CheckinClaimResult
				if err := json.Unmarshal(data, &resp); err != nil {
					return nil, fmt.Errorf("checkin claim parse: %w", err)
				}
				resp.ClaimCredits = pickCreditField(data)
				resp.SchemeUsed = scheme
				resp.ReqSourceUsed = body
				return &resp, nil
			}
			log.Printf("checkin claim: %s scheme %s -> biz_code=%d msg=%q", ugBodyLabel(body), scheme, code, msg)
			lastBiz = bizError(code, "签到领取失败", msg)
			if code == 9095 || code == 401 || code == 1001 || code == 4011 {
				return nil, lastBiz
			}
			if code == 9074 {
				break // 活动校验拒绝：换 req_source 再试（v0.12.41），同源换鉴权方案无意义
			}
		}
	}
	if lastBiz != nil {
		lastBiz.Msg += " " + ugProbeDetail(a, attempted)
	}
	return nil, lastBiz
}
func refreshRejected(raw []byte) bool {
	if BusinessCode(raw) == 10101 {
		return true
	}
	text := strings.ToLower(string(raw))
	return strings.Contains(text, "refresh token is not matched to the client") ||
		strings.Contains(text, "invalid_grant") || strings.Contains(text, "invalid refresh token")
}
func expiredRefresh() *Error {
	return &Error{Kind: ErrSessionDead, Status: 401, Msg: "Trae 刷新凭据已失效", permanentRefresh: true}
}
func pickCreditField(data []byte) *int64 {
	var probe map[string]any
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil
	}
	candidates := []string{"credits_granted", "credits", "add_credits", "reward_credits", "credited", "award_credits", "obtain_credits", "extra_credits"}
	for _, prefix := range []string{"", "data"} {
		var m map[string]any
		if prefix == "" {
			m = probe
		} else {
			inner, ok := probe[prefix].(map[string]any)
			if !ok {
				continue
			}
			m = inner
		}
		for _, k := range candidates {
			if v, ok := m[k].(float64); ok && v >= 0 && v <= 1<<53-1 && math.Trunc(v) == v {
				n := int64(v)
				return &n
			}
		}
	}
	return nil
}

type EntitlementPack struct {
	IsHide              bool `json:"is_hide"`
	Status              *int `json:"status"`
	EntitlementBaseInfo struct {
		ProductType  int       `json:"product_type"` // 0=Free, 1=Pro, 4=Pro+, 5=Pro+CN, 6=Ultra, 8=Lite, 9=Trial, 100=CNExpress
		EndTime      int64     `json:"end_time"`
		IsHide       bool      `json:"is_hide"`
		Status       *int      `json:"status"` // nil 或 1=active，3=cancelled
		Quota        PackQuota `json:"quota"`
		ProductExtra struct {
			SubscriptionExtra struct {
				Quota PackQuota `json:"quota"`
			} `json:"subscription_extra"`
			PackageExtra struct {
				Quota PackQuota `json:"quota"`
			} `json:"package_extra"`
		} `json:"product_extra"`
	} `json:"entitlement_base_info"`
	Usage       PackUsage `json:"usage"`
	DisplayDesc string    `json:"display_desc"` // 上游 identityStr 优先取 display_desc（CN 选中包）
}

// CN currently puts visibility/status on the pack; older responses used base info.
func (p *EntitlementPack) Excluded() bool {
	return p.EntitlementBaseInfo.ProductType == 3 || p.IsHide || p.EntitlementBaseInfo.IsHide ||
		p.Status != nil && *p.Status == 3 || p.EntitlementBaseInfo.Status != nil && *p.EntitlementBaseInfo.Status == 3
}

type PackQuota struct {
	BasicUsageLimit              *int64 `json:"basic_usage_limit"`
	BonusUsageLimit              *int64 `json:"bonus_usage_limit"`
	PremiumModelFastRequestLimit *int64 `json:"premium_model_fast_request_limit"` // -1=unlimited
	CreditsLimit                 *int64 `json:"credits_limit"`
}
type PackUsage struct {
	BasicUsageAmount       *int64   `json:"basic_usage_amount"`
	BonusUsageAmount       *int64   `json:"bonus_usage_amount"`
	PremiumModelFastAmount *int64   `json:"premium_model_fast_amount"`
	IsFlashConsuming       bool     `json:"is_flash_consuming"`
	CreditsAmount          *float64 `json:"credits_amount"`
}

func (p *EntitlementPack) EffectiveQuota() PackQuota {
	base := p.EntitlementBaseInfo.Quota
	if base.hasAny() {
		return base
	}
	sub := p.EntitlementBaseInfo.ProductExtra.SubscriptionExtra.Quota
	if sub.hasAny() {
		return sub
	}
	return p.EntitlementBaseInfo.ProductExtra.PackageExtra.Quota
}

func (q PackQuota) hasAny() bool {
	return q.BasicUsageLimit != nil || q.BonusUsageLimit != nil || q.PremiumModelFastRequestLimit != nil || q.CreditsLimit != nil
}
func (p *EntitlementPack) PackRemain() (remain int64, ok bool) {
	q := p.EffectiveQuota()
	if q.BasicUsageLimit == nil {
		return 0, false
	}
	used := int64(0)
	if p.Usage.BasicUsageAmount != nil {
		used = *p.Usage.BasicUsageAmount
	}
	left := *q.BasicUsageLimit - used
	if q.BonusUsageLimit != nil {
		bonusUsed := int64(0)
		if p.Usage.BonusUsageAmount != nil {
			bonusUsed = *p.Usage.BonusUsageAmount
		}
		if bonusLeft := *q.BonusUsageLimit - bonusUsed; bonusLeft > 0 {
			left += bonusLeft
		}
	}
	if left < 0 {
		left = 0
	}
	return left, true
}

type EntUsageResult struct {
	IsCreditsBilling        bool              `json:"is_credits_billing"`
	UserEntitlementPackList []EntitlementPack `json:"user_entitlement_pack_list"`
}

func modelPlanIDs(raw json.RawMessage) []int {
	var contact struct {
		Access struct {
			Data struct {
				IDs []json.RawMessage `json:"identity_list"`
			} `json:"data"`
		} `json:"access"`
	}
	if json.Unmarshal(catalogObject(raw), &contact) != nil {
		return nil
	}
	var ids []int
	for _, value := range contact.Access.Data.IDs {
		text := string(value)
		if len(value) > 0 && value[0] == '"' {
			if json.Unmarshal(value, &text) != nil {
				continue
			}
		}
		if id, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil && id >= 0 && id <= math.MaxInt32 && id == math.Trunc(id) {
			ids = append(ids, int(id))
		}
	}
	return ids
}

func (r *EntUsageResult) cnPlan() *int {
	if r.UserEntitlementPackList == nil {
		return nil
	}
	for _, plan := range [][2]int{{100, 100}, {6, 3}, {4, 2}, {1, 1}, {8, 5}} {
		for _, pack := range r.UserEntitlementPackList {
			if !pack.Excluded() && pack.EntitlementBaseInfo.ProductType == plan[0] {
				return new(plan[1])
			}
		}
	}
	return new(int)
}

func (c *Client) UserEntUsage(a *auth.Auth) (*EntUsageResult, error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpEntUsage, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	if code := BusinessCode(data); code != 0 {
		return nil, &Error{Kind: Classify(http.StatusOK, string(data)), Status: http.StatusOK, BizCode: int32(code)}
	}
	var resp EntUsageResult
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("ent usage parse: %w", err)
	}
	if resp.UserEntitlementPackList == nil {
		var wrapped struct {
			Data *EntUsageResult `json:"data"`
		}
		if json.Unmarshal(data, &wrapped) == nil && wrapped.Data != nil {
			resp = *wrapped.Data
		}
	}
	return &resp, nil
}
func FastRequestUsage(packs []EntitlementPack, dashboardPayload bool) (available, limit, used int64, hasEvidence bool) {
	var filtered []EntitlementPack
	for _, p := range packs {
		if p.Excluded() {
			continue
		}
		filtered = append(filtered, p)
	}
	if len(filtered) == 0 {
		return 0, 0, 0, false
	}
	hasEvidence = dashboardPayload
	unlimited := false
	for _, p := range filtered {
		q := p.EffectiveQuota()
		if q.PremiumModelFastRequestLimit != nil {
			hasEvidence = true
			if *q.PremiumModelFastRequestLimit == -1 {
				unlimited = true
			} else {
				limit += *q.PremiumModelFastRequestLimit
			}
		}
		if p.Usage.PremiumModelFastAmount != nil {
			hasEvidence = true
			used += *p.Usage.PremiumModelFastAmount
		}
	}
	if !hasEvidence {
		return 0, 0, 0, false
	}
	if unlimited {
		return -1, -1, used, true
	}
	available = limit - used
	if available < 0 {
		available = 0
	}
	return available, limit, used, true
}

type CreditsPoolInfo struct {
	Remain    int64
	Known     bool
	Unlimited bool
}

func CreditsPoolUsage(packs []EntitlementPack, isCreditsBilling bool) CreditsPoolInfo {
	var filtered []EntitlementPack
	for _, p := range packs {
		if p.Excluded() {
			continue
		}
		filtered = append(filtered, p)
	}
	hasField := false
	for _, p := range filtered {
		if p.EffectiveQuota().CreditsLimit != nil {
			hasField = true
			break
		}
	}
	if !isCreditsBilling && !hasField {
		return CreditsPoolInfo{}
	}
	if len(filtered) == 0 {
		return CreditsPoolInfo{Known: isCreditsBilling}
	}
	unlimited := false
	var total int64
	for _, p := range filtered {
		q := p.EffectiveQuota()
		if q.CreditsLimit == nil {
			continue // 官方 `?? 0`：无字段贡献 0
		}
		if *q.CreditsLimit == -1 {
			unlimited = true
			continue
		}
		used := float64(0)
		if p.Usage.CreditsAmount != nil {
			used = *p.Usage.CreditsAmount
		}
		left := float64(*q.CreditsLimit) - used
		if left < 0 {
			left = 0
		}
		total += int64(left + 0.5) // 官方 Math.round
	}
	if unlimited {
		return CreditsPoolInfo{Remain: -1, Known: true, Unlimited: true}
	}
	return CreditsPoolInfo{Remain: total, Known: true}
}

type PayStatusResult struct {
	Code               int    `json:"code"`
	UserPayIdentityStr string `json:"user_pay_identity_str"`

	Detail          map[string]json.RawMessage `json:"detail"`
	Quota           map[string]json.RawMessage `json:"quota"`
	EntitlementInfo *PayStatusNested           `json:"entitlementInfo"`
	OriginPayStatus *PayStatusOrigin           `json:"originPayStatusData"`
}
type PayStatusNested struct {
	Detail map[string]json.RawMessage `json:"detail"`
	Quota  map[string]json.RawMessage `json:"quota"`
}
type PayStatusOrigin struct {
	Detail map[string]json.RawMessage `json:"detail"`
}

func (p *PayStatusResult) pickInt(quota bool, keys ...string) *int64 {
	maps := make([]map[string]json.RawMessage, 0, 3)
	if quota {
		if p.Quota != nil {
			maps = append(maps, p.Quota)
		}
		if p.EntitlementInfo != nil && p.EntitlementInfo.Quota != nil {
			maps = append(maps, p.EntitlementInfo.Quota)
		}
	} else {
		if p.Detail != nil {
			maps = append(maps, p.Detail)
		}
		if p.EntitlementInfo != nil && p.EntitlementInfo.Detail != nil {
			maps = append(maps, p.EntitlementInfo.Detail)
		}
		if p.OriginPayStatus != nil && p.OriginPayStatus.Detail != nil {
			maps = append(maps, p.OriginPayStatus.Detail)
		}
	}
	for _, m := range maps {
		for _, k := range keys {
			if raw, ok := m[k]; ok {
				var v int64
				if err := json.Unmarshal(raw, &v); err == nil {
					out := v
					return &out
				}
			}
		}
	}
	return nil
}
func (p *PayStatusResult) FastRequestPer() *int64 {
	return p.pickInt(false, "fast_request_per", "fastRequestPer")
}
func (p *PayStatusResult) CanGetExpressStatus() *int64 {
	return p.pickInt(false, "can_get_express_status", "canGetExpressStatus")
}
func (p *PayStatusResult) SoloParallelLimit() *int64 {
	return p.pickInt(true, "solo_agent_parallel_limit")
}
func (p *PayStatusResult) HasSoloPackage() bool {
	if p.Quota == nil && (p.EntitlementInfo == nil || p.EntitlementInfo.Quota == nil) {
		return false
	}
	maps := []map[string]json.RawMessage{}
	if p.Quota != nil {
		maps = append(maps, p.Quota)
	}
	if p.EntitlementInfo != nil && p.EntitlementInfo.Quota != nil {
		maps = append(maps, p.EntitlementInfo.Quota)
	}
	for _, key := range []string{"enable_solo_agent", "enable_solo_builder", "enable_solo_coder", "enable_solo_lite", "enable_solo_web"} {
		for _, m := range maps {
			if raw, ok := m[key]; ok {
				var v bool
				if err := json.Unmarshal(raw, &v); err == nil && v {
					return true
				}
			}
		}
	}
	return false
}
func (p *PayStatusResult) PlanIdentity() string {
	return strings.TrimSpace(p.UserPayIdentityStr)
}
func (c *Client) PayStatus(a *auth.Auth) (*PayStatusResult, error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpPayStatus, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp PayStatusResult
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("pay status parse: %w", err)
	}
	return &resp, nil
}

type UsageSummary struct {
	UsageModel     string // "fast" | "basic" | "unknown"
	Remain         int64  // fast: 可用次数(-1 无限)；basic: 套餐剩余
	RemainKnown    bool
	FastLimit      int64
	FastUsed       int64
	Used           int64  // basic 模型的已用量（展示"已用"）
	Total          int64  // basic 模型的额度池（展示"额度池"）
	FastRequestPer *int64 // detail.fast_request_per（快请求/月）
	SoloParallel   *int64 // quota.solo_agent_parallel_limit（SOLO 并发）
	SoloPackage    bool   // quota.enable_solo_* 任一为 true
	PlanType       string // user_pay_identity_str（"free" 等，Free 判定用）
	CreditsPool    CreditsPoolInfo
}

func IsFreePlan(plan, planType string) bool {
	p := strings.ToLower(strings.TrimSpace(plan))
	t := strings.ToLower(strings.TrimSpace(planType))
	return strings.Contains(p, "free") || strings.Contains(p, "免费") ||
		strings.Contains(t, "free") || strings.Contains(t, "免费")
}
func SummarizeUsage(packs []EntitlementPack, isCN bool) UsageSummary {
	fastAvail, fastLimit, fastUsed, hasFast := FastRequestUsage(packs, false)
	if isCN && hasFast {
		return UsageSummary{
			UsageModel:  "fast",
			Remain:      fastAvail,
			RemainKnown: true,
			FastLimit:   fastLimit,
			FastUsed:    fastUsed,
		}
	}
	selected := SelectActivePack(packs, isCN)
	if selected != nil {
		if remain, ok := selected.PackRemain(); ok {
			q := selected.EffectiveQuota()
			var used, total int64
			if q.BasicUsageLimit != nil {
				total = *q.BasicUsageLimit
			}
			if selected.Usage.BasicUsageAmount != nil {
				used = *selected.Usage.BasicUsageAmount
			}
			return UsageSummary{
				UsageModel:  "basic",
				Remain:      remain,
				RemainKnown: true,
				Used:        used,
				Total:       total,
			}
		}
	}
	if !isCN && hasFast {
		return UsageSummary{UsageModel: "fast", Remain: fastAvail, RemainKnown: true, FastLimit: fastLimit, FastUsed: fastUsed}
	}
	return UsageSummary{UsageModel: "unknown"}
}
func PackListRemain(packs []EntitlementPack, isCN bool) (score int64, known bool) {
	sum := SummarizeUsage(packs, isCN)
	if !sum.RemainKnown {
		return 0, false
	}
	if sum.Remain < 0 { // unlimited fast requests
		return 1 << 30, true
	}
	return sum.Remain, true
}
func SelectActivePack(packs []EntitlementPack, isCN bool) *EntitlementPack {
	var filtered []EntitlementPack
	for _, p := range packs {
		if p.Excluded() {
			continue
		}
		filtered = append(filtered, p)
	}
	if len(filtered) == 0 {
		return nil
	}
	priorityCN := []int{100, 6, 5, 4, 1, 9, 8, 0}
	priorityIntl := []int{6, 4, 1, 9, 8, 0}
	order := priorityIntl
	if isCN {
		order = priorityCN
	}
	for _, pt := range order {
		for i := range filtered {
			if filtered[i].EntitlementBaseInfo.ProductType == pt {
				return &filtered[i]
			}
		}
	}
	return &filtered[0] // fallback: first active pack
}
func ProductTypeIdentity(productType int, isCN bool) string {
	switch productType {
	case 100:
		if isCN {
			return "CNExpress"
		}
		return "Unknown"
	case 6:
		return "Ultra"
	case 5:
		if isCN {
			return "Pro+"
		}
		return "Pro+"
	case 4:
		return "Pro+"
	case 1, 9:
		return "Pro" // Trial/SoloInvite → Pro
	case 8:
		return "Lite"
	case 0:
		return "Free"
	default:
		return "Unknown"
	}
}
func IsRateLimit9074(code int32) bool {
	return code == 9074
}
func (c *Client) GetUserInfo(a *auth.Auth) (uid, nickname, enterpriseID string, err error) {
	var raw json.RawMessage
	uid, nickname, enterpriseID, raw, err = c.GetUserInfoFull(a)
	_ = raw
	return uid, nickname, enterpriseID, err
}
func (c *Client) GetUserInfoFull(a *auth.Auth) (uid, nickname, enterpriseID string, raw json.RawMessage, err error) {
	body := map[string]any{"ReqSource": "IDE", "IDEVersion": IdeVersion}
	rawBody, _ := json.Marshal(body)
	var data json.RawMessage
	var lastErr error
	for _, host := range exchangeHosts(a.APIHost, c.OAuthHost) {
		req, rerr := http.NewRequest(http.MethodPost, host+EpUserInfo, bytes.NewReader(rawBody))
		if rerr != nil {
			return "", "", "", nil, rerr
		}
		OAuthHeaders(req)
		req.Header.Set("X-Cloudide-Token", a.JWT()) // 读锁快照
		data, lastErr = c.doJSON(req)
		if lastErr == nil {
			break
		}
	}
	if lastErr != nil {
		return "", "", "", nil, lastErr
	}
	var resp struct {
		Result struct {
			UserID       string `json:"UserID"`
			ScreenName   string `json:"ScreenName"`
			EnterpriseID string `json:"EnterpriseID"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", "", "", nil, fmt.Errorf("userinfo parse: %w", err)
	}
	return resp.Result.UserID, resp.Result.ScreenName, resp.Result.EnterpriseID, data, nil
}

type CheckLoginResult struct {
	IsLogin          bool
	BoundDeviceID    string
	DeviceBindStatus string
	Host             string
	Region           string
	AIRegion         string
	UserID           string
	ExpiredAt        int64 // ms epoch, 0 = absent
	Raw              json.RawMessage
}

func (c *Client) CheckLogin(a *auth.Auth) (*CheckLoginResult, error) {
	body := map[string]any{"IDEVersion": IdeVersion}
	rawBody, _ := json.Marshal(body)
	var data json.RawMessage
	var lastErr error
	for _, host := range exchangeHosts(a.APIHost, c.OAuthHost) {
		req, rerr := http.NewRequest(http.MethodPost, host+EpCheckLogin, bytes.NewReader(rawBody))
		if rerr != nil {
			return nil, rerr
		}
		OAuthHeaders(req)
		req.Header.Set("X-Cloudide-Token", a.JWT()) // 读锁快照
		data, lastErr = c.doJSON(req)
		if lastErr == nil {
			break
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	var resp struct {
		Result struct {
			IsLogin          bool   `json:"IsLogin"`
			BoundDeviceID    string `json:"BoundDeviceID"`
			DeviceBindStatus string `json:"DeviceBindStatus"`
			Host             string `json:"Host"`
			Region           string `json:"Region"`
			AIRegion         string `json:"AIRegion"`
			UserID           string `json:"UserID"`
			ExpiredAt        any    `json:"ExpiredAt"`
		} `json:"Result"`
		TopAIRegion string `json:"AIRegion"`
		TopRegion   string `json:"storeRegion"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("checklogin parse: %w", err)
	}
	if resp.Result.AIRegion == "" {
		resp.Result.AIRegion = resp.TopAIRegion
	}
	if resp.Result.Region == "" {
		resp.Result.Region = resp.TopRegion
	}
	out := &CheckLoginResult{
		IsLogin:          resp.Result.IsLogin,
		BoundDeviceID:    resp.Result.BoundDeviceID,
		DeviceBindStatus: resp.Result.DeviceBindStatus,
		Host:             resp.Result.Host,
		Region:           resp.Result.Region,
		AIRegion:         resp.Result.AIRegion,
		UserID:           resp.Result.UserID,
		Raw:              data,
	}
	if n, ok := numericAnyToI64(resp.Result.ExpiredAt); ok && n > 0 {
		out.ExpiredAt = n
	}
	return out, nil
}
func numericAnyToI64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

func NativeEffortName(native string) string {
	switch native {
	case "light":
		return "low"
	case "medium", "high", "max":
		return native
	case "extra_high":
		return "xhigh"
	}
	return ""
}
func (m ModelInfo) ReasoningEfforts() []string {
	out := []string{}
	for _, option := range m.ReasoningOptions {
		if name := NativeEffortName(option); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if slices.Contains(out, "xhigh") && !slices.Contains(out, "max") {
		out = append(out, "max")
	}
	return out
}
func (m ModelInfo) NativeEffort(effort string) (string, bool) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if native := NativeEffortName(effort); native != "" {
		effort = native
	}
	for _, option := range m.ReasoningOptions {
		if NativeEffortName(option) == effort {
			return option, true
		}
	}
	if effort == "max" && slices.Contains(m.ReasoningOptions, "extra_high") && !slices.Contains(m.ReasoningOptions, "max") {
		return "extra_high", true
	}
	return "", false
}

type EnterpriseQuota struct {
	PaygoLimit, PaygoUsed *float64
	Limit, Used           *float64
	Reset                 *float64
	Unit                  string
	Unlimited             bool
	Partial               bool
}

const seatPath = "/trae/gtm/tob/api/v1/config/"

// Probe only the seat's quota, not the four requests used to refresh its dashboard.
func (c *Client) SeatSignedIn(ctx context.Context, a *auth.Auth) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.EnterpriseHost+seatPath+"get_personal_quota", strings.NewReader("{}"))
	if err != nil {
		return false
	}
	SOLOHeaders(req, a, false)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	data, err := streamwatch.ReadBody(ctx, resp.Body, 1<<20)
	var result map[string]any
	if err != nil || json.Unmarshal(data, &result) != nil || len(result) == 0 || result["error"] != nil {
		return false
	}
	for _, key := range []string{"code", "Code"} {
		if value, ok := result[key]; ok {
			if code, valid := enterpriseNumber(value); !valid || code != 0 {
				return false
			}
		}
	}
	return true
}

func (c *Client) EnterpriseUsage(ctx context.Context, a *auth.Auth) (*EnterpriseQuota, error) {
	ask := func(path string) (map[string]any, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.EnterpriseHost+path, strings.NewReader("{}"))
		if err != nil {
			return nil, err
		}
		SOLOHeaders(req, a, false)
		data, err := c.doJSON(req)
		if err != nil {
			return nil, err
		}
		var v map[string]any
		if err = json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		for _, key := range []string{"code", "Code"} {
			if n, ok := enterpriseNumber(v[key]); ok && n != 0 {
				return nil, fmt.Errorf("enterprise quota business error: %.0f", n)
			}
		}
		if nested, ok := v["data"].(map[string]any); ok {
			return nested, nil
		}
		return v, nil
	}
	quota, err := ask(seatPath + "get_personal_quota")
	if err != nil {
		return nil, err
	}
	spent, spendErr := ask(seatPath + "get_user_model_usage")
	core, coreErr := ask(seatPath + "get_personal_core_data")
	user, _ := ask(EpUserInfo)
	result, err := parseEnterpriseQuota(quota, spent, core, user)
	if err == nil {
		result.Partial = !result.Unlimited && (spendErr != nil || coreErr != nil || result.Used == nil)
	}
	return result, err
}
func enterpriseNumber(v any) (float64, bool) {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		if strings.TrimSpace(x) == "" {
			return 0, false
		}
		var err error
		n, err = strconv.ParseFloat(x, 64)
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}
func parseEnterpriseQuota(quota, spent, core, user map[string]any) (*EnterpriseQuota, error) {
	q, _ := quota["user_model_quota"].(map[string]any)
	limit, ok := enterpriseNumber(q["seat_pool_currency_quota"])
	unit, field, scale := "CNY", "total_cost_currency", 1.0
	product := jsonutil.AnyAt(user, "Data", "TenantInfoBase", "ProductType")
	if product == nil {
		product = jsonutil.AnyAt(user, "TenantInfoBase", "ProductType")
	}
	switch fmt.Sprint(product) {
	case "210", "220", "230", "310":
		tokenLimit, known := enterpriseNumber(q["seat_pool_token_quota"])
		if known && tokenLimit != 0 {
			limit, ok = tokenLimit, true
			unit, field, scale = "tokens", "total_token_usage", 1e4
		}
	}
	if !ok {
		return nil, fmt.Errorf("enterprise quota missing seat pool")
	}
	result := &EnterpriseQuota{Unit: unit, Unlimited: limit < 0 || limit >= 1e9}
	if !result.Unlimited {
		limit *= scale
		result.Limit = &limit
	}
	rows, ok := spent["user_usage_list"].([]any)
	if ok {
		uid := fmt.Sprint(q["user_id"])
		if q["user_id"] == nil {
			uid = ""
		}
		ids := map[string]bool{}
		for _, raw := range rows {
			row, _ := raw.(map[string]any)
			if id := row["user_id"]; id != nil && fmt.Sprint(id) != "" {
				ids[fmt.Sprint(id)] = true
			}
		}
		if uid == "" && len(ids) == 1 {
			for id := range ids {
				uid = id
			}
		}
		if uid != "" || len(ids) == 0 && len(rows) <= 1 {
			used := 0.0
			found := len(rows) == 0
			valid := true
			for _, raw := range rows {
				row, _ := raw.(map[string]any)
				if len(ids) > 0 && fmt.Sprint(row["user_id"]) != uid {
					continue
				}
				found = true
				detail, _ := row["in_seat_detail"].(map[string]any)
				models, detailsKnown := detail["chat_usage_details"].([]any)
				if !detailsKnown {
					valid = false
					continue
				}
				for _, rawModel := range models {
					model, _ := rawModel.(map[string]any)
					n, known := enterpriseNumber(model[field])
					if !known || n < 0 {
						valid = false
						break
					}
					used += n
				}
			}
			if found && valid && !math.IsInf(used, 0) {
				result.Used = &used
			}
		}
	}
	data, _ := core["Data"].(map[string]any)
	if data == nil {
		data = core
	}
	if cap, known := enterpriseNumber(q["paygo_currency_quota"]); known && cap > 0 {
		if cap < 9999999999 {
			result.PaygoLimit = &cap
		}
		if used, ok := enterpriseNumber(data["PayAsYouGoUsed"]); ok && (used > 0 || used == 0 && result.PaygoLimit != nil) {
			result.PaygoUsed = &used
		}
	}
	if n, ok := enterpriseNumber(data["ResetTime"]); ok {
		if n > 1e12 {
			n /= 1000
		}
		if n > 0 && n < 4102444800 {
			result.Reset = &n
		}
	}
	return result, nil
}

func checkinReward(data []byte) *int64 {
	var value struct {
		Credits *int64 `json:"credits"`
	}
	if json.Unmarshal(data, &value) != nil || value.Credits == nil || *value.Credits < 0 {
		return nil
	}
	return value.Credits
}

func (m ModelInfo) WithMaxMode(enabled bool) ModelInfo {
	m.UseMaxMode = enabled && m.SupportsMaxMode && m.MaxContextWindow > m.ContextWindow
	if m.UseMaxMode && m.MaxNativeModel != "" {
		m.Function, m.NativeModel = m.MaxFunction, m.MaxNativeModel
		if m.MaxNativeTokens > 0 {
			m.MaxTokens = m.MaxNativeTokens
		}
	}
	return m
}
func (m ModelInfo) EffectiveContextWindow() int64 {
	if m.UseMaxMode {
		return m.MaxContextWindow
	}
	return m.ContextWindow
}

func directConfig(provider string, raw []byte) *DirectConfig {
	if provider != "custom_openai_compatible" {
		return nil
	}
	var cfg struct {
		Status   bool            `json:"status"`
		AuthType json.RawMessage `json:"auth_type"`
		Key      string          `json:"ak"`
		URL      string          `json:"base_url"`
	}
	if json.Unmarshal(raw, &cfg) != nil || !cfg.Status || strings.TrimSpace(cfg.Key) == "" {
		return nil
	}
	authType := strings.TrimSpace(string(cfg.AuthType))
	if authType != "0" && authType != `"0"` {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/chat/completions") {
		return nil
	}
	return &DirectConfig{URL: u.String(), Key: strings.TrimSpace(cfg.Key)}
}
