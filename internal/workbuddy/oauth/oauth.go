// Package oauth implements the WorkBuddy/CodeBuddy browser device-authorization
// login, ported from workbuddy_one/oauth.py. The server exposes the non-blocking
// Begin/Poll primitives so the WebUI can render the auth URL (as a QR code) and
// poll for completion; on success the caller persists {auth, account} as an auth
// file. All three flow steps share one path shape and differ only by host and
// platform param — direct evidence that international support lives in the host
// and identity headers, not the protocol.
package oauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"work2api/internal/workbuddy/httpclient"
)

// Error is a recoverable-vs-not login error. IsFatal marks unrecoverable states
// (bad/expired state, 401/403) so pollers abort instead of spinning to timeout.
type Error struct {
	Msg        string
	Fatal      bool
	status     int
	code       int
	unanswered bool
}

func (e *Error) Error() string { return e.Msg }

// siteHosts maps a site key to its login-entry host (mirrors auth.domain).
var siteHosts = map[string]string{
	"cn":             "https://www.codebuddy.cn", // 国内 CodeBuddy
	"intl":           "https://www.workbuddy.ai", // 国际 WorkBuddy
	"intl-codebuddy": "https://www.codebuddy.ai", // 国际 CodeBuddy
}

// sitePlatforms is the platform query param per site (official CLI uses "CLI";
// the WorkBuddy entry uses "workbuddy").
var sitePlatforms = map[string]string{
	"cn":             "CLI",
	"intl":           "workbuddy",
	"intl-codebuddy": "CLI",
}

const defaultSite = "cn"

// noAuthHeaders mimic the official plugin's unauthenticated markers.
var noAuthHeaders = map[string]string{
	"X-No-Authorization":   "true",
	"X-No-User-Id":         "true",
	"X-No-Enterprise-Id":   "true",
	"X-No-Department-Info": "true",
}

func siteKey(site string) string {
	k := strings.ToLower(strings.TrimSpace(site))
	if k == "" {
		return defaultSite
	}
	return k
}

// SiteHost returns the login host for a site, or an error for unknown sites (no
// silent fallback — logging into the wrong site is worse than failing).
func SiteHost(site string) (string, error) {
	k := siteKey(site)
	h, ok := siteHosts[k]
	if !ok {
		return "", &Error{Msg: "未知站点（仅支持 cn / intl / intl-codebuddy）", Fatal: true}
	}
	return h, nil
}

func sitePlatform(site string) (string, error) {
	k := siteKey(site)
	p, ok := sitePlatforms[k]
	if !ok {
		return "", &Error{Msg: "未知站点（仅支持 cn / intl / intl-codebuddy）", Fatal: true}
	}
	return p, nil
}

// Sites lists the supported site keys (for the WebUI dropdown).
func Sites() []string { return []string{"cn", "intl", "intl-codebuddy"} }

var httpClient = httpclient.New(15 * time.Second) // no proxy (mirrors trust_env=False)

const loginLifetime = 10 * time.Minute

type loginKey struct{ site, state string }

type loginPoll struct {
	sync.Mutex
	expires  time.Time
	stage    string
	missed   int
	finished bool
}

var logins = struct {
	sync.Mutex
	polls map[loginKey]*loginPoll
}{polls: make(map[loginKey]*loginPoll)}

// request performs one API call and unwraps the Tencent backend envelope
// {code,msg,data} (code=0 = success). fatal is set for HTTP 4xx / backend 4xx.
func request(method, site, path string, headers map[string]string, body map[string]any) (map[string]any, error) {
	host, err := SiteHost(site)
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body == nil {
		body = map[string]any{}
	}
	buf, _ := json.Marshal(body)
	reader = bytes.NewReader(buf)

	req, err := http.NewRequest(method, host+path, reader)
	if err != nil {
		return nil, &Error{Msg: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &Error{Msg: err.Error(), unanswered: true}
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		fatal := resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429
		return nil, &Error{Msg: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, snippet(raw)), Fatal: fatal, status: resp.StatusCode}
	}
	if readErr != nil {
		return nil, &Error{Msg: readErr.Error(), unanswered: true}
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, &Error{Msg: fmt.Sprintf("非 JSON 响应 %d: %s", resp.StatusCode, snippet(raw))}
	}
	if code, ok := data["code"]; ok {
		if n, _ := strconv.Atoi(str(code)); n != 0 {
			return nil, &Error{Msg: fmt.Sprintf("后端错误 %v: %v", code, data["msg"]), Fatal: n >= 400 && n < 500, code: n}
		}
		return asMap(data["data"]), nil
	}
	return data, nil
}

// unwrap peels one optional {data:{...}} nesting layer.
func unwrap(m map[string]any) map[string]any {
	if inner, ok := m["data"].(map[string]any); ok {
		return inner
	}
	return m
}

func enterpriseHeaders(token map[string]any) map[string]string {
	h := map[string]string{}
	if d := str(token["domain"]); d != "" {
		h["X-Domain"] = d
	}
	if e := str(token["enterpriseId"]); e != "" {
		h["X-Enterprise-Id"] = e
		h["X-Tenant-Id"] = e
	}
	return h
}

// Begin starts a login and returns {state, authUrl, site} without polling. The
// WebUI renders authUrl (QR) and then calls Poll(state, site).
func Begin(site string) (map[string]any, error) {
	platform, err := sitePlatform(site)
	if err != nil {
		return nil, err
	}
	data, err := request("POST", site, "/v2/plugin/auth/state?platform="+url.QueryEscape(platform), noAuthHeaders, map[string]any{})
	if err != nil {
		return nil, err
	}
	sp := unwrap(data)
	authURL := str(sp["authUrl"])
	state := str(sp["state"])
	if authURL == "" || state == "" {
		return nil, &Error{Msg: "登录状态响应缺少 authUrl/state"}
	}
	site = siteKey(site)
	now := time.Now()
	expires := now.Add(loginLifetime)
	logins.Lock()
	for key, poll := range logins.polls {
		if !now.Before(poll.expires) {
			delete(logins.polls, key)
		}
	}
	logins.polls[loginKey{site, state}] = &loginPoll{expires: expires}
	logins.Unlock()
	return map[string]any{"state": state, "authUrl": authURL, "site": site, "expires_at": expires.Unix()}, nil
}

// Poll checks a login once. Returns {status:"pending"} until both token and
// account are ready, then {status:"ready", auth, account}. A fatal upstream
// error (bad state / 401 / 403) is returned as error so the caller can stop.
func Poll(state, site string) (map[string]any, error) {
	logins.Lock()
	poll := logins.polls[loginKey{siteKey(site), state}]
	logins.Unlock()
	if poll != nil {
		if !poll.TryLock() {
			return pending(""), nil
		}
		defer poll.Unlock()
		if poll.finished || !time.Now().Before(poll.expires) {
			return map[string]any{"status": "expired"}, nil
		}
	}
	result, stage, err := pollOnce(state, site)
	if err == nil {
		if poll != nil {
			poll.missed = 0
		}
		return result, nil
	}
	var fault *Error
	if !errors.As(err, &fault) {
		return nil, err
	}
	if fault.unanswered {
		if poll != nil {
			if poll.stage != stage {
				poll.stage, poll.missed = stage, 0
			}
			poll.missed++
			if poll.missed >= 3 {
				poll.finished = true
				return nil, &Error{Msg: "WorkBuddy 登录服务连续 3 次无应答，请检查网络后重新发起登录", Fatal: true}
			}
		}
		return pending("WorkBuddy 登录服务暂未应答，正在重试…"), nil
	}
	if poll != nil {
		poll.missed = 0
	}
	switch {
	case fault.status == 429 || fault.code == 429:
		return pending("WorkBuddy 登录查询暂时限流，正在重试…"), nil
	case fault.status == 408 || fault.code == 408:
		return pending("WorkBuddy 登录查询暂时超时，正在重试…"), nil
	case stage == "token" && fault.code == 11217:
		return pending("等待浏览器完成 WorkBuddy 授权…"), nil
	case stage == "account" && fault.code == 12151:
		return pending("WorkBuddy 正在确认账号信息…"), nil
	default:
		if poll != nil {
			poll.finished = true
		}
		message := "WorkBuddy 登录服务返回错误，请重新发起登录"
		if fault.status == 401 || fault.status == 403 || fault.code == 401 || fault.code == 403 {
			message = "WorkBuddy 拒绝了本次授权，请重新发起登录"
		}
		return nil, &Error{Msg: message, Fatal: true}
	}
}

func pending(message string) map[string]any {
	result := map[string]any{"status": "pending"}
	if message != "" {
		result["message"] = message
	}
	return result
}

func pollOnce(state, site string) (map[string]any, string, error) {
	stateQ := url.QueryEscape(state)
	// 1) token
	t, err := request("GET", site, "/v2/plugin/auth/token?state="+stateQ, noAuthHeaders, nil)
	if err != nil {
		return nil, "token", err
	}
	token := unwrap(t)
	if str(token["accessToken"]) == "" {
		return pending("等待浏览器完成 WorkBuddy 授权…"), "token", nil
	}
	// 2) account (may be prepared asynchronously)
	accHeaders := map[string]string{
		"Authorization":        "Bearer " + str(token["accessToken"]),
		"X-No-User-Id":         "true",
		"X-No-Enterprise-Id":   "true",
		"X-No-Department-Info": "true",
	}
	for k, v := range enterpriseHeaders(token) {
		accHeaders[k] = v
	}
	a, err := request("GET", site, "/v2/plugin/login/account?state="+stateQ, accHeaders, nil)
	if err != nil {
		return nil, "account", err
	}
	account := unwrap(a)
	if str(account["uid"]) == "" {
		return pending("WorkBuddy 正在确认账号信息…"), "account", nil
	}
	return map[string]any{"status": "ready", "auth": token, "account": account}, "account", nil
}

func snippet(b []byte) string {
	s := string(b)
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return fmt.Sprintf("%v", x)
	case json.Number:
		return x.String()
	}
	return ""
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
