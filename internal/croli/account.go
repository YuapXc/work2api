// Package croli 把 Croli（croli.net）接入为 work2api 的命名空间渠道。
//
// Croli 的公开入口是 Clerk 认证的网页 OAuth，推理入口是 new-api 兼容的
// ds.croli.net/v1。两者不能直接打通：登录拿到的 Clerk 令牌只能查询账号，
// 推理必须先用它换取免费池 Key（csk_），并对每个请求做设备签名。本包按
// croli-bridge 的作者公开实现复刻这条链路，不复用任何 Magpie 组件。
package croli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// clerkIssuer / oauthAuthorizeURL / oauthTokenURL 为 Croli 公开的 Clerk
	// OAuth 端点；oauthClientID 是 Croli 网页客户端自己的公开客户端，
	// 与 croli-bridge 保持一致，便于共用同一套令牌语义。
	oauthAuthorizeURL = "https://clerk.croli.net/oauth/authorize"
	oauthTokenURL     = "https://clerk.croli.net/oauth/token"
	oauthClientID     = "znV4SkcUsY1AektQ"

	// clerkTokenRefreshLead 是提前续期的余量：Clerk 的访问令牌寿命约 24h，
	// 提前 5 分钟换掉可以避免临界点请求 401。
	clerkTokenRefreshLead = 5 * time.Minute
)

// Auth 是一个 Croli 账号的本地凭据。刷新令牌会随每次续期轮换，必须原子写回。
type Auth struct {
	Version          int    `json:"version"`
	UID              string `json:"uid"`
	Email            string `json:"email,omitempty"`
	Name             string `json:"name,omitempty"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	ExpiresAt        int64  `json:"expires_at,omitempty"` // Unix 秒
	DeviceRegistered bool   `json:"device_registered,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
}

func (a Auth) valid() bool { return a.UID != "" && a.AccessToken != "" }

func (a Auth) expiresAt() time.Time { return time.Unix(a.ExpiresAt, 0) }

// accountsDir 是所有 Croli 账号与设备身份的落盘目录。
func accountsDir(dataDir string) string { return filepath.Join(dataDir, "croli") }

func authPath(dir, uid string) string {
	return filepath.Join(dir, "accounts", fmt.Sprintf("%x.json", sha256.Sum256([]byte(uid))))
}

// jwtClaims 只解出本包需要的声明；Croli 令牌是标准的 Clerk at+jwt。
type jwtClaims struct {
	Sub   string `json:"sub"`
	Exp   int64  `json:"exp"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

func parseJWT(token string) (jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return jwtClaims{}, errors.New("令牌不是 JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtClaims{}, fmt.Errorf("令牌载荷无法解码: %w", err)
	}
	var claims jwtClaims
	if err = json.Unmarshal(raw, &claims); err != nil {
		return jwtClaims{}, fmt.Errorf("令牌载荷不是 JSON: %w", err)
	}
	if claims.Sub == "" {
		return jwtClaims{}, errors.New("令牌缺少 sub")
	}
	return claims, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

// exchangeToken 用授权码或刷新令牌换取新的访问令牌。两种授权方式共用同一端点。
func exchangeToken(ctx context.Context, client *http.Client, endpoint string, form url.Values) (Auth, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Auth{}, err
	}
	request.Header.Set("content-type", "application/x-www-form-urlencoded")
	request.Header.Set("accept", "application/json")
	request.Header.Set("user-agent", userAgent)
	response, err := doRequest(client, request)
	if err != nil {
		return Auth{}, fmt.Errorf("连接 Croli 令牌端点失败: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return Auth{}, err
	}
	var decoded tokenResponse
	if err = json.Unmarshal(body, &decoded); err != nil {
		return Auth{}, fmt.Errorf("令牌端点返回非 JSON（HTTP %d）", response.StatusCode)
	}
	if response.StatusCode/100 != 2 || decoded.AccessToken == "" {
		reason := fmt.Sprintf("HTTP %d", response.StatusCode)
		switch decoded.Error {
		case "invalid_grant", "invalid_request", "unauthorized_client", "access_denied", "invalid_client", "temporarily_unavailable":
			reason = decoded.Error
		}
		return Auth{}, &authError{code: decoded.Error, message: "Croli 授权失败（" + reason + "）"}
	}
	claims, cerr := parseJWT(decoded.AccessToken)
	if cerr != nil {
		return Auth{}, cerr
	}
	expires := claims.Exp
	if expires == 0 && decoded.ExpiresIn > 0 {
		expires = time.Now().Add(time.Duration(decoded.ExpiresIn) * time.Second).Unix()
	}
	return Auth{
		Version:      1,
		UID:          claims.Sub,
		Email:        claims.Email,
		Name:         claims.Name,
		AccessToken:  decoded.AccessToken,
		RefreshToken: decoded.RefreshToken,
		ExpiresAt:    expires,
	}, nil
}

// authError 区分“需要重新登录”与可重试的上游故障。
type authError struct {
	code    string
	message string
}

func (e *authError) Error() string { return e.message }

func (e *authError) needsLogin() bool {
	switch e.code {
	case "invalid_grant", "invalid_request", "unauthorized_client", "access_denied":
		return true
	}
	return strings.Contains(strings.ToLower(e.message), "重新登录")
}

func (rt *Runtime) refresh(ctx context.Context, acct *account) error {
	// 刷新令牌一次性轮换：并发刷新会让后到的一次拿着已作废的令牌失败，
	// 因此这里串行化，并在拿到锁后复查是否已被别的调用续期。
	acct.refreshMu.Lock()
	defer acct.refreshMu.Unlock()
	acct.mu.Lock()
	auth := acct.auth
	acct.mu.Unlock()
	if auth.ExpiresAt > 0 && time.Until(auth.expiresAt()) > clerkTokenRefreshLead {
		return nil
	}
	if auth.RefreshToken == "" {
		return &authError{message: "Croli 登录已过期且没有刷新令牌，请在渠道页重新授权"}
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {oauthClientID},
		"refresh_token": {auth.RefreshToken},
	}
	fresh, err := exchangeToken(ctx, rt.client, rt.tokenURL, form)
	if err != nil {
		return err
	}
	fresh.CreatedAt = auth.CreatedAt
	fresh.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	fresh.DeviceRegistered = auth.DeviceRegistered
	if fresh.UID != auth.UID {
		return &authError{message: "刷新得到的账号与本地记录不一致，请在渠道页重新授权"}
	}
	acct.mu.Lock()
	acct.auth = fresh
	acct.invalid = false
	acct.mu.Unlock()
	if err = rt.saveCurrent(acct); err != nil {
		rt.logger.Warn("Croli 刷新令牌保存失败", "component", "croli.auth", "error", err)
	}
	rt.logger.Info("Croli 登录已续期", "component", "croli.auth", "uid", fresh.UID)
	return nil
}

// accessToken 返回可用的访问令牌，必要时先续期。
func (rt *Runtime) accessToken(ctx context.Context, acct *account) (string, error) {
	acct.mu.Lock()
	auth := acct.auth
	acct.mu.Unlock()
	if auth.AccessToken == "" {
		return "", &authError{message: "Croli 账号缺少访问令牌，请重新授权"}
	}
	if auth.ExpiresAt == 0 || time.Until(auth.expiresAt()) > clerkTokenRefreshLead {
		return auth.AccessToken, nil
	}
	if err := rt.refresh(ctx, acct); err != nil {
		return "", err
	}
	acct.mu.Lock()
	defer acct.mu.Unlock()
	return acct.auth.AccessToken, nil
}

func writeAuth(path string, auth Auth) error {
	return writeJSONFile(path, auth)
}

func readAuth(path string) (Auth, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Auth{}, err
	}
	var auth Auth
	if err = json.Unmarshal(raw, &auth); err != nil {
		return Auth{}, err
	}
	return auth, nil
}

// writeJSONFile 以临时文件加改名的方式原子落盘，权限固定 0600。
func writeJSONFile(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".croli-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err = temp.Chmod(0o600); err == nil {
		_, err = temp.Write(append(raw, '\n'))
	}
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

// loadAccounts 读取目录内全部账号文件；损坏的文件只跳过，不影响启动。
func loadAccounts(dir string) (map[string]*account, []string, error) {
	sub := filepath.Join(dir, "accounts")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		return nil, nil, err
	}
	if info, err := os.Lstat(sub); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.New("Croli 账号目录不可用")
	}
	accounts := map[string]*account{}
	order := []string{}
	for _, root := range []string{sub, dir} {
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, nil, err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") || strings.EqualFold(entry.Name(), deviceFileName) || strings.EqualFold(entry.Name(), stateFileName) {
				continue
			}
			path := filepath.Join(root, entry.Name())
			auth, err := readAuth(path)
			if err != nil || !auth.valid() {
				continue
			}
			target := authPath(dir, auth.UID)
			if root == dir {
				if entry.Name() != strings.ReplaceAll(auth.UID, "/", "_")+".json" {
					continue
				}
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					return nil, nil, errors.New("Croli 新旧账号文件冲突，请核对备份")
				}
				if err := os.Rename(path, target); err != nil {
					return nil, nil, err
				}
				path = target
			} else if path != target {
				continue
			}
			acct := &account{auth: auth, path: path}
			accounts[auth.UID] = acct
			order = append(order, auth.UID)
		}
	}
	return accounts, order, nil
}

// account 是运行期的一个 Croli 账号：凭据、免费池连接与刷新状态都在这里。
type account struct {
	mu        sync.Mutex
	auth      Auth
	path      string
	pool      *relayPool
	poolAt    time.Time
	invalid   bool
	credits   *balanceInfo
	creditsAt time.Time
	refreshMu sync.Mutex
	checkinMu sync.Mutex
}

func (a *account) uid() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.auth.UID
}

func (a *account) identity() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.auth.AccessToken
}

func randomToken(bytes int) string {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func randomHex(bytes int) string {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}
