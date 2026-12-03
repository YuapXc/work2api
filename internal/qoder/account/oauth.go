package account

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"work2api/internal/qoder/logger"
)

// OAuth 认证流程
// 1. StartLogin: 生成 PKCE 参数，返回登录 URL
// 2. WaitLogin: 轮询 deviceToken/poll 端点，等待用户授权
// 3. 获取 device token (dt-xxx)，用于后续 API 调用

const oauthClientID = "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb"

type pendingOAuth struct {
	loginID  string
	nonce    string
	verifier string
	region   Region
	ctx      context.Context
	cancel   context.CancelFunc
	deadline time.Time
}

var (
	pendingMu sync.Mutex
	pending   = map[string]*pendingOAuth{}
)

// StartLogin 启动 OAuth 登录流程
func StartLogin(region Region) (*OAuthSession, error) {
	verifier, challenge, err := pkce()
	if err != nil {
		return nil, err
	}
	nonce := newSimpleID()
	loginID := newSimpleID()

	ep := GetEndpoints(region)
	params := url.Values{}
	params.Set("nonce", nonce)
	params.Set("challenge", challenge)
	params.Set("challenge_method", "S256")
	params.Set("client_id", oauthClientID)
	loginURL := ep.DeviceLoginBase + "?" + params.Encode()

	logger.Info("OAuth: StartLogin loginID=%s region=%s", loginID, region)

	pendingMu.Lock()
	for id, p := range pending {
		if time.Now().After(p.deadline) {
			p.cancel()
			delete(pending, id)
		}
	}
	if len(pending) >= 64 {
		pendingMu.Unlock()
		return nil, fmt.Errorf("too many pending logins")
	}
	deadline := time.Now().Add(10 * time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	pending[loginID] = &pendingOAuth{
		loginID:  loginID,
		nonce:    nonce,
		verifier: verifier,
		region:   region,
		ctx:      ctx,
		cancel:   cancel,
		deadline: deadline,
	}
	pendingMu.Unlock()

	return &OAuthSession{LoginID: loginID, LoginURL: loginURL, ExpiresAt: deadline.Unix()}, nil
}

// WaitLogin 等待用户完成 OAuth 授权
func WaitLogin(loginID string, claims ...func(string) error) (*Account, error) {
	logger.Debug("OAuth: WaitLogin called loginID=%s", loginID)

	pendingMu.Lock()
	p := pending[loginID]
	pendingMu.Unlock()

	if p == nil || p.loginID != loginID {
		logger.Error("OAuth: no pending login for id %s", loginID)
		return nil, fmt.Errorf("no pending login for id %s", loginID)
	}

	defer func() {
		p.cancel()
		pendingMu.Lock()
		if pending[loginID] == p {
			delete(pending, loginID)
		}
		pendingMu.Unlock()
	}()
	ep := GetEndpoints(p.region)

	logger.Info("OAuth: Starting poll loop")
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if time.Now().After(p.deadline) {
			logger.Error("OAuth: Timeout reached")
			return nil, fmt.Errorf("oauth login timed out")
		}
		select {
		case <-p.ctx.Done():
			logger.Info("OAuth: Cancelled")
			return nil, fmt.Errorf("oauth login cancelled")
		case <-ticker.C:
			deviceToken, refreshToken, err := pollToken(p.ctx, p.nonce, p.verifier, ep)
			if err != nil {
				continue
			}
			logger.Info("OAuth: Got token, building account")
			acct, err := buildAccountFromToken(p.ctx, deviceToken, refreshToken, p.region, ep, claims...)
			if err != nil {
				logger.Error("OAuth: Build account error: %v", err)
				return nil, err
			}
			logger.Info("OAuth: Success! Account: %s", acct.Name)
			return acct, nil
		}
	}
}

func CancelLogin(loginID string) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if p := pending[loginID]; p != nil {
		p.cancel()
		delete(pending, loginID)
	}
}

// pollToken 轮询 deviceToken/poll 端点
func pollToken(ctx context.Context, nonce, verifier string, ep Endpoints) (string, string, error) {
	reqURL := fmt.Sprintf("%s?nonce=%s&verifier=%s&challenge_method=S256",
		ep.PollEndpoint,
		url.QueryEscape(nonce),
		url.QueryEscape(verifier))

	logger.Debug("OAuth: Polling %s", ep.PollEndpoint)

	result, err := oauthJSON(ctx, reqURL, "")
	if err != nil {
		return "", "", err
	}
	deviceToken, _ := result["token"].(string)
	refreshToken, _ := result["refresh_token"].(string)

	if deviceToken == "" {
		return "", "", fmt.Errorf("no device token in response")
	}
	if refreshToken != "" {
		logger.Info("OAuth: Got device token and refresh token")
	} else {
		logger.Info("OAuth: Got device token")
	}
	return deviceToken, refreshToken, nil
}

// buildAccountFromToken 使用 device token 构建账号信息
func buildAccountFromToken(ctx context.Context, deviceToken, refreshToken string, region Region, ep Endpoints, claims ...func(string) error) (*Account, error) {
	info, err := oauthJSON(ctx, ep.UserinfoBase, deviceToken)
	if err != nil {
		return nil, fmt.Errorf("fetch user info: %w", err)
	}
	plan := fetchPlan(ctx, deviceToken, ep)

	id := SanitizeID(strGet(info, "userId") + strGet(info, "email"))
	if id == "" {
		id = newSimpleID()
	}
	now := time.Now()
	acct := &Account{
		ID:         id,
		UpstreamID: strGet(info, "userId"),
		Name:       strGet(info, "name"),
		Email:      strings.ToLower(strGet(info, "email")),
		UserType:   strGet(info, "userType"),
		Plan:       plan,
		Region:     region,
		AuthMode:   "oauth",
		APIMode:    "openai",
		Tags:       []string{},
		CreatedAt:  now,
	}
	personal := len(claims) > 0 && claims[0] != nil
	if personal && acct.UpstreamID == "" && acct.Email == "" {
		return nil, fmt.Errorf("missing verified account identity")
	}
	if err := CanonicalIdentity(acct, personal); err != nil {
		return nil, err
	}
	id = acct.ID
	previous, readErr := List()
	if readErr != nil {
		return nil, readErr
	}
	for _, old := range previous {
		if old.ID != acct.ID {
			continue
		}
		if NormalizeRegion(string(old.Region)) != NormalizeRegion(string(acct.Region)) || old.UpstreamID != "" && acct.UpstreamID != "" && old.UpstreamID != acct.UpstreamID {
			return nil, fmt.Errorf("account identity collision")
		}
		acct.CheckinFingerprint, acct.CreatedAt = old.CheckinFingerprint, old.CreatedAt
		acct.APIMode, acct.Tags, acct.SortOrder, acct.Active, acct.LastUsed = old.APIMode, old.Tags, old.SortOrder, old.Active, old.LastUsed
		if old.Name != "" {
			acct.Name = old.Name
		}
	}
	secretPayload, err := json.Marshal(map[string]string{
		"device_token":  deviceToken,
		"refresh_token": refreshToken,
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, claim := range claims {
		if claim != nil {
			if err := claim(id); err != nil {
				return nil, err
			}
		}
	}
	if err := SaveSecret(id, string(secretPayload)); err != nil {
		return nil, err
	}
	return acct, nil
}

var oauthClient = &http.Client{Timeout: 20 * time.Second}

// OAuth metadata is small. Bound time and bytes, and never interpret error pages as credentials.
func oauthJSON(ctx context.Context, endpoint, token string) (map[string]interface{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := oauthClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream HTTP %d", resp.StatusCode)
	}
	const maxBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("upstream metadata exceeds size limit")
	}
	var result map[string]interface{}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("invalid upstream JSON: %w", err)
	}
	if result == nil {
		return nil, fmt.Errorf("empty upstream metadata")
	}
	return result, nil
}

func fetchPlan(ctx context.Context, token string, ep Endpoints) string {
	result, err := oauthJSON(ctx, ep.PlanEndpoint, token)
	if err != nil {
		return ""
	} // Optional metadata must not invalidate a valid account.
	plan := strGet(result, "plan_tier_name")
	if plan == "personal_standard" || plan == "" && strGet(result, "userType") == "personal_standard" {
		return "Free"
	}
	return plan
}

func FetchPlanContext(ctx context.Context, token string, region Region) string {
	return fetchPlan(ctx, token, GetEndpoints(region))
}

func pkce() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(h[:])
	return
}

func newSimpleID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("%x", b)
}

func strGet(m map[string]interface{}, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func FetchQuota(token string, region Region) (*QuotaInfo, error) {
	return FetchQuotaContext(context.Background(), token, region)
}

func FetchQuotaContext(ctx context.Context, token string, region Region) (*QuotaInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ep := GetEndpoints(region)
	result, err := oauthJSON(ctx, ep.QuotaEndpoint, token)
	if err != nil {
		return nil, err
	}
	info := &QuotaInfo{
		Plan:            fetchPlan(ctx, token, ep),
		IsQuotaExceeded: result["isQuotaExceeded"] == true,
		ExpiresAt:       int64(toFloat(result, "expiresAt")),
	}

	if uq := extractBucket(result, "userQuota"); uq != nil {
		info.UserQuota = uq
		logger.Debug("FetchQuota userQuota: %+v", uq)
	} else {
		logger.Debug("FetchQuota userQuota missing")
	}

	if aq := extractBucket(result, "addOnQuota"); aq != nil {
		info.AddonQuota = aq
		logger.Debug("FetchQuota addonQuota: %+v", aq)
	} else {
		logger.Debug("FetchQuota addonQuota missing")
	}

	info.DedicatedPackages = extractDedicatedPackages(result)
	return info, nil
}

// pkgInactiveHints 是专属资源包 status 枚举里明确表示「不占额度」的片段。活跃态
// 实测是 QUOTA_DETAIL_STATUS_ACTIVE，失效态没有真样本，按「含这些词就算失效」
// 匹配；未知状态放行——宁可多显示一行，也不要把活跃包误杀（漏显额度正是这条
// 链路修过的老 bug）。
var pkgInactiveHints = []string{"EXPIRED", "INVALID", "INACTIVE", "DISABLED", "USED_UP", "DEPLETED"}

// extractDedicatedPackages 读 dedicatedResourcePackages：available + status 双
// 保险判活（失效时上游翻哪个字段没有真样本，只查一个会把过期包算进总额度）。
// 展示名从 displayLabels（dimension=title）取多语言，zh-CN → en-US → value 回退，
// 兜底 name，最后是通用名——name 常是 act-20260901-170 这类活动代号不适合人看。
func extractDedicatedPackages(result map[string]interface{}) []QuotaPackage {
	raw, ok := result["dedicatedResourcePackages"].([]interface{})
	if !ok {
		return nil
	}
	var out []QuotaPackage
	for _, item := range raw {
		pkg, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if avail, has := pkg["available"].(bool); has && !avail {
			continue
		}
		status := strings.ToUpper(strGet(pkg, "status"))
		inactive := false
		for _, hint := range pkgInactiveHints {
			if strings.Contains(status, hint) {
				inactive = true
				break
			}
		}
		if inactive {
			continue
		}
		used := toFloat(pkg, "used")
		total := toFloat(pkg, "total")
		remaining := toFloat(pkg, "remaining")
		if total == 0 && used == 0 && remaining == 0 {
			continue
		}
		out = append(out, QuotaPackage{
			Label:       pkgLabel(pkg),
			Description: pkgDisplayValue(pkg, "description", ""),
			Unit:        strings.TrimSpace(strGet(pkg, "unit")),
			Used:        used,
			Total:       total,
			Remaining:   remaining,
			ExpireAt:    int64(toFloat(pkg, "expiresAt")),
		})
	}
	return out
}

// pkgLabel 按上游 displayLabels 的 zh-CN → en-US → value → name 回退取展示名。
func pkgLabel(pkg map[string]interface{}) string {
	return pkgDisplayValue(pkg, "title", "专属积分")
}

func pkgDisplayValue(pkg map[string]interface{}, dimension, fallback string) string {
	if labels, ok := pkg["displayLabels"].([]interface{}); ok {
		for _, li := range labels {
			entry, ok := li.(map[string]interface{})
			if !ok || strGet(entry, "dimension") != dimension {
				continue
			}
			i18n, _ := entry["valueI18n"].(map[string]interface{})
			if i18n != nil {
				for _, key := range []string{"zh-CN", "en-US"} {
					if t := strings.TrimSpace(strGet(i18n, key)); t != "" {
						return t
					}
				}
			}
			if t := strings.TrimSpace(strGet(entry, "value")); t != "" {
				return t
			}
		}
	}
	key := dimension
	if dimension == "title" {
		key = "name"
	}
	if t := strings.TrimSpace(strGet(pkg, key)); t != "" {
		return t
	}
	return fallback
}

func extractBucket(data map[string]interface{}, key string) *QuotaBucket {
	obj, ok := data[key].(map[string]interface{})
	if !ok {
		return nil
	}
	used := toFloat(obj, "used")
	total := toFloat(obj, "total")
	remaining := toFloat(obj, "remaining")
	if total == 0 && used == 0 && remaining == 0 {
		return nil
	}
	resetTime := ""
	if v, ok := obj["resetTime"].(string); ok {
		resetTime = v
	} else if v, ok := obj["reset_time"].(string); ok {
		resetTime = v
	}
	return &QuotaBucket{Used: used, Total: total, Remaining: remaining, ResetTime: resetTime, Unit: strGet(obj, "unit")}
}

func toFloat(m map[string]interface{}, key string) float64 {
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return 0
}
