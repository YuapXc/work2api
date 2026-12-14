package croli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/provider"
)

const (
	oauthScope      = "profile email offline_access"
	oauthFlowTTL    = 30 * time.Minute
	oauthCallbackOK = "<!doctype html><meta charset=\"utf-8\"><title>Croli 授权完成</title>" +
		"<body style=\"font-family:system-ui;padding:48px\"><h2>已收到授权回调，请在管理台确认结果</h2>" +
		"<p>可以关闭此页面，回到 work2api 管理台继续。</p></body>"
	oauthCallbackBad = "<!doctype html><meta charset=\"utf-8\"><title>Croli 授权失败</title>" +
		"<body style=\"font-family:system-ui;padding:48px\"><h2>授权没有完成</h2>" +
		"<p>回调缺少授权码或状态不匹配，请重新发起登录。</p></body>"
)

// oauthFlow 是一次进行中的网页授权。回调监听只绑定回环地址，端口随机。
type oauthFlow struct {
	id          string
	verifier    string
	state       string
	redirectURL string
	server      *http.Server
	listener    net.Listener

	mu         sync.Mutex
	status     string // pending | ready | error
	message    string
	account    map[string]any
	created    time.Time
	exchanging bool
}

var _ provider.OAuthRuntime = (*Runtime)(nil)
var _ provider.OAuthCallbackRuntime = (*Runtime)(nil)

// OAuthOptions 没有可选项：Croli 只有一种网页授权。
func (rt *Runtime) OAuthOptions() []map[string]any { return []map[string]any{} }

// OAuthBegin 生成 PKCE 授权链接，并在回环地址上等待回调。
func (rt *Runtime) OAuthBegin(opts map[string]any) (map[string]any, error) {
	rt.expireFlows()
	verifier := randomToken(48)
	state := randomToken(16)
	challenge := base64.RawURLEncoding.EncodeToString(hashSHA256(verifier))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("无法启动本地回调监听: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	flow := &oauthFlow{
		id:          randomHex(12),
		verifier:    verifier,
		state:       state,
		redirectURL: fmt.Sprintf("http://127.0.0.1:%d/callback", port),
		listener:    listener,
		status:      "pending",
		created:     time.Now(),
	}
	flow.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		code := r.URL.Query().Get("code")
		gotState := r.URL.Query().Get("state")
		if code == "" || gotState != flow.state || !flow.claim() {
			w.Header().Set("content-type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(oauthCallbackBad))
			return
		}
		w.Header().Set("content-type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(oauthCallbackOK))
		go func() { _ = rt.completeFlow(flow, code) }()
	})}
	go func() { _ = flow.server.Serve(listener) }()

	rt.loginMu.Lock()
	rt.flows[flow.id] = flow
	rt.loginMu.Unlock()
	time.AfterFunc(oauthFlowTTL, rt.expireFlows)

	authorize, err := url.Parse(rt.authorizeURL)
	if err != nil {
		rt.failFlow(flow, err)
		return nil, err
	}
	query := url.Values{
		"client_id":             {oauthClientID},
		"response_type":         {"code"},
		"redirect_uri":          {flow.redirectURL},
		"scope":                 {oauthScope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}
	authorize.RawQuery = query.Encode()
	return map[string]any{
		"login_id":        flow.id,
		"login_url":       authorize.String(),
		"manual_callback": true,
		"expires_in":      int(oauthFlowTTL / time.Second),
	}, nil
}

// OAuthPoll 返回授权进度。成功后附带账号摘要，供管理台直接展示。
func (rt *Runtime) OAuthPoll(loginID string) (map[string]any, error) {
	rt.expireFlows()
	rt.loginMu.Lock()
	flow := rt.flows[loginID]
	rt.loginMu.Unlock()
	if flow == nil {
		return nil, errors.New("授权会话不存在或已过期，请重新发起")
	}
	flow.mu.Lock()
	defer flow.mu.Unlock()
	result := map[string]any{"status": flow.status}
	if flow.message != "" {
		result["message"] = flow.message
	}
	if flow.account != nil {
		result["account"] = flow.account
	}
	return result, nil
}

// OAuthComplete 供远程部署使用：浏览器被重定向到回环地址后无法访问时，
// 管理员把整条回调地址贴回来，这里完成同一套校验与换取。
func (rt *Runtime) OAuthComplete(loginID, callback string) error {
	rt.expireFlows()
	rt.loginMu.Lock()
	flow := rt.flows[loginID]
	rt.loginMu.Unlock()
	if flow == nil {
		return errors.New("授权会话不存在或已过期，请重新发起")
	}
	parsed, err := url.Parse(strings.TrimSpace(callback))
	if err != nil {
		return errors.New("回调地址无法解析")
	}
	code := parsed.Query().Get("code")
	state := parsed.Query().Get("state")
	if code == "" || state != flow.state || parsed.User != nil || parsed.Scheme+"://"+parsed.Host+parsed.EscapedPath() != flow.redirectURL {
		return errors.New("回调地址缺少授权码，或 state 不匹配")
	}
	if !flow.claim() {
		return errors.New("授权回调已处理或已过期")
	}
	go func() { _ = rt.completeFlow(flow, code) }()
	return nil
}

func (flow *oauthFlow) claim() bool {
	flow.mu.Lock()
	defer flow.mu.Unlock()
	if flow.status != "pending" || flow.exchanging || time.Since(flow.created) >= oauthFlowTTL {
		return false
	}
	flow.exchanging = true
	return true
}

func (rt *Runtime) completeFlow(flow *oauthFlow, code string) error {
	ctx, cancel := context.WithTimeout(context.Background(), min(30*time.Second, time.Until(flow.created.Add(oauthFlowTTL))))
	defer cancel()
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {oauthClientID},
		"code":          {code},
		"code_verifier": {flow.verifier},
		"redirect_uri":  {flow.redirectURL},
	}
	auth, err := exchangeToken(ctx, rt.client, rt.tokenURL, form)
	if err != nil {
		rt.failFlow(flow, err)
		return err
	}
	auth.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	auth.UpdatedAt = auth.CreatedAt
	if err = rt.addAccount(auth); err != nil {
		rt.failFlow(flow, err)
		return err
	}
	flow.mu.Lock()
	flow.status = "ready"
	flow.account = map[string]any{
		"id":    auth.UID,
		"uid":   auth.UID,
		"label": accountLabel(auth),
		"email": auth.Email,
	}
	flow.mu.Unlock()
	rt.closeFlowListener(flow)
	rt.logger.Info("Croli 账号已授权", "component", "croli.oauth", "uid", auth.UID)
	return nil
}

func (rt *Runtime) failFlow(flow *oauthFlow, err error) {
	flow.mu.Lock()
	flow.status = "error"
	flow.message = err.Error()
	flow.mu.Unlock()
	rt.closeFlowListener(flow)
}

func (rt *Runtime) closeFlowListener(flow *oauthFlow) {
	if flow.server != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = flow.server.Shutdown(shutdownCtx)
	}
	if flow.listener != nil {
		_ = flow.listener.Close()
	}
}

func (rt *Runtime) expireFlows() {
	var expired []*oauthFlow
	rt.loginMu.Lock()
	for id, flow := range rt.flows {
		if time.Since(flow.created) >= oauthFlowTTL {
			expired = append(expired, flow)
			delete(rt.flows, id)
		}
	}
	rt.loginMu.Unlock()
	for _, flow := range expired {
		rt.closeFlowListener(flow)
	}
}

func accountLabel(auth Auth) string {
	if auth.Email != "" {
		return auth.Email
	}
	if auth.Name != "" {
		return auth.Name
	}
	if len(auth.UID) > 16 {
		return auth.UID[:16] + "…"
	}
	return auth.UID
}

func hashSHA256(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}
