package croli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/streamwatch"
)

const (
	relaySearchURL = "https://api.croli.net/relay/api/relay/search"
	cloudBase      = "https://ds.croli.net/v1"
	creditsBase    = "https://ds.croli.net/credits/v1"

	// userAgent 复刻 Croli 桌面端的 Electron 标识。云端对非客户端 UA 会返回
	// “请升级到 0.0.18”这类与真实原因无关的拒绝。
	userAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Croli/0.0.22 Chrome/152.0.7977.54 Electron/44.0.0 Safari/537.36"

	poolTTL = 10 * time.Minute
)

// relayPool 是一个账号当前可用的免费池连接：BaseURL 与 csk_ 形式的 Key。
type relayPool struct {
	BaseURL string
	APIKey  string
	Models  []string
	Fetched time.Time
}

type relayResponse struct {
	Resources []struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		URL    string   `json:"url"`
		Models []string `json:"models"`
		Status string   `json:"status"`
		SK     string   `json:"sk"`
	} `json:"resources"`
}

// cloudError 是 Croli 云端返回的结构化错误，保留状态码与业务码供上层判断。
type cloudError struct {
	Status  int
	Code    string
	Message string
}

func (e *cloudError) Error() string { return e.Message }

var dnsLabel = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
var basePath = regexp.MustCompile("^(/[a-zA-Z0-9._~-]+)+$")
var errUntrustedPool = errors.New("Croli 未返回可信推理节点，请管理员核实 CROLI_TRUSTED_BASE_URLS")

func canonicalBase(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") ||
		strings.ContainsAny(raw, "?#%") || !basePath.MatchString(u.Path) || path.Clean(u.Path) != u.Path {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return "", false
		}
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return "https://" + host + u.Path, true
}

func parseTrustedBases(value string) (map[string]bool, error) {
	bases := map[string]bool{}
	for _, raw := range strings.Split(value, ",") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		base, ok := canonicalBase(raw)
		if !ok {
			return nil, errors.New("CROLI_TRUSTED_BASE_URLS 必须为逗号分隔的 HTTPS 完整基址")
		}
		bases[base] = true
	}
	return bases, nil
}

func (rt *Runtime) trustedPool(raw string) (string, bool) {
	if raw == "" || raw == rt.cloudBaseURL {
		return rt.cloudBaseURL, true
	}
	base, ok := canonicalBase(raw)
	if !ok {
		return "", false
	}
	u, _ := url.Parse(base)
	return base, (strings.HasSuffix(u.Host, ".croli.net") && u.Path == "/v1") || rt.trustedBases[base]
}

func doRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return nil, req.Context().Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, context.DeadlineExceeded
	}
	return nil, errors.New("Croli 网络请求失败，请检查上游连接")
}

func (e *cloudError) retryable() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

func decodeCloudError(status int, raw []byte) *cloudError {
	var document struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &document)
	code := firstText(document.Error.Code, document.Code, document.Error.Type)
	switch code {
	case "access_denied", "model_not_found", "model_denied", "rate_limit_exceeded", "insufficient_quota", "invalid_request_error", "context_length_exceeded", "invalid_api_key":
	default:
		code = ""
	}
	message := fmt.Sprintf("Croli 上游返回 HTTP %d", status)
	if status >= 300 && status < 400 {
		message = "Croli 上游要求跳转，已停止发送，请管理员核实服务地址"
	}
	return &cloudError{Status: status, Code: code, Message: message}
}

// connection 返回账号当前的免费池连接，必要时换取新的 csk_。
func (rt *Runtime) connection(ctx context.Context, acct *account, force bool) (*relayPool, error) {
	acct.mu.Lock()
	pool := acct.pool
	if pool != nil && !force && time.Since(acct.poolAt) < poolTTL {
		snapshot := *pool
		acct.mu.Unlock()
		return &snapshot, nil
	}
	acct.mu.Unlock()

	if err := rt.registerDevice(ctx, acct); err != nil {
		return nil, err
	}
	token, err := rt.accessToken(ctx, acct)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.relayURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("authorization", "Bearer "+token)
	request.Header.Set("accept", "application/json")
	request.Header.Set("user-agent", userAgent)
	response, err := doRequest(rt.client, request)
	if err != nil {
		return nil, fmt.Errorf("Croli 免费池查询失败: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return nil, &authError{message: "Croli 登录已失效，请重新授权"}
		}
		return nil, decodeCloudError(response.StatusCode, raw)
	}
	var decoded relayResponse
	if err = json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("Croli 免费池返回非 JSON（HTTP %d）", response.StatusCode)
	}
	var rejected error
	for _, resource := range decoded.Resources {
		if strings.TrimSpace(resource.SK) == "" {
			continue
		}
		base, ok := rt.trustedPool(resource.URL)
		if !ok {
			rejected = errUntrustedPool
			if candidate, valid := canonicalBase(resource.URL); valid {
				u, _ := url.Parse(candidate)
				rejected = fmt.Errorf("%w（候选主机 %s）", errUntrustedPool, u.Host)
			}
			continue
		}
		pool = &relayPool{
			BaseURL: base,
			APIKey:  resource.SK,
			Models:  resource.Models,
			Fetched: time.Now(),
		}
		acct.mu.Lock()
		acct.pool = pool
		acct.poolAt = time.Now()
		acct.mu.Unlock()
		snapshot := *pool
		return &snapshot, nil
	}
	if rejected != nil {
		return nil, rejected
	}
	return nil, errors.New("这个 Croli 账号没有可用的免费池 Key")
}

// wireURL 把签名路径映射为真实请求地址：签名覆盖 /v1/...，但上游的 base
// 已经带 /v1，直接拼接会变成 /v1/v1/...。
func wireURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasPrefix(path, "/v1/") {
		return base + strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

func (rt *Runtime) signedDo(ctx context.Context, acct *account, method, path string, body []byte, model string) (*http.Response, error) {
	pool, err := rt.connection(ctx, acct, false)
	if err != nil {
		return nil, err
	}
	response, err := rt.send(ctx, acct, pool, method, path, body, model)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
		return response, nil
	}
	// 401/403 有两类原因：池 Key 过期（换一次即可），或本机设备还没被该账号
	// 认可（补一次登记）。两种情况都只重试一次，避免放大失败。
	raw, readErr := streamwatch.ReadAndCloseErrorBody(ctx, response.Body)
	if readErr != nil {
		return nil, readErr
	}
	failure := decodeCloudError(response.StatusCode, raw)
	if response.StatusCode == http.StatusForbidden && failure.Code != "" && failure.Code != "access_denied" {
		return nil, failure
	}
	if response.StatusCode == http.StatusUnauthorized {
		pool, err = rt.connection(ctx, acct, true)
		if err != nil {
			return nil, err
		}
	} else {
		acct.mu.Lock()
		acct.auth.DeviceRegistered = false
		acct.mu.Unlock()
		_ = rt.saveCurrent(acct)
		if err = rt.registerDevice(ctx, acct); err != nil {
			return nil, err
		}
		if pool, err = rt.connection(ctx, acct, true); err != nil {
			return nil, err
		}
	}
	return rt.send(ctx, acct, pool, method, path, body, model)
}

func (rt *Runtime) send(ctx context.Context, acct *account, pool *relayPool, method, path string, body []byte, model string) (*http.Response, error) {
	base, ok := rt.trustedPool(pool.BaseURL)
	if !ok {
		return nil, errUntrustedPool
	}
	headers, err := rt.device.signedHeaders(pool.APIKey, method, path, body)
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, wireURL(base, path), reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("authorization", "Bearer "+pool.APIKey)
	request.Header.Set("accept", "application/json")
	request.Header.Set("user-agent", userAgent)
	request.Header.Set("x-croli-device-id", headers["x-croli-device-id"])
	request.Header.Set("x-croli-timestamp", headers["x-croli-timestamp"])
	request.Header.Set("x-croli-nonce", headers["x-croli-nonce"])
	request.Header.Set("x-croli-signature", headers["x-croli-signature"])
	if len(body) > 0 {
		request.Header.Set("content-type", "application/json")
	}
	if model != "" {
		ref := provider.AccountRef{Provider: runtimeName, LocalID: acct.uid()}
		rt.mu.RLock()
		current := rt.accounts[ref.LocalID] == acct
		rt.mu.RUnlock()
		if !current {
			return nil, provider.NewAPIError(403, "Croli 账号已变化，请重新请求", "account_not_allowed")
		}
		if err := provider.CheckDispatch(ctx, ref, model); err != nil {
			var api *provider.APIError
			var dispatch *provider.DispatchError
			if errors.As(err, &api) || errors.As(err, &dispatch) || ctx.Err() != nil {
				return nil, err
			}
			return nil, provider.NewAPIError(403, "账号权限已变化，请重新请求", "account_not_allowed")
		}
	}
	return doRequest(rt.client, request)
}

// creditsRequest 调用账号侧的积分接口（Bearer Clerk 令牌，无需设备签名）。
func (rt *Runtime) creditsRequest(ctx context.Context, acct *account, method, path string, body []byte) ([]byte, int, error) {
	token, err := rt.accessToken(ctx, acct)
	if err != nil {
		return nil, 0, err
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, rt.creditsBaseURL+path, reader)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("authorization", "Bearer "+token)
	request.Header.Set("accept", "application/json")
	request.Header.Set("user-agent", userAgent)
	if len(body) > 0 {
		request.Header.Set("content-type", "application/json")
	}
	response, err := doRequest(rt.client, request)
	if err != nil {
		return nil, 0, fmt.Errorf("Croli 积分接口请求失败: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, response.StatusCode, err
	}
	return raw, response.StatusCode, nil
}
