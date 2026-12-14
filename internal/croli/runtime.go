package croli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/provider"
)

const (
	runtimeName   = "croli"
	runtimePrefix = "croli/"
	stateFileName = "state.json"
	catalogTTL    = 10 * time.Minute
)

// Runtime 是 Croli 渠道的实现。账号、设备身份与目录缓存都由它自己持有，
// 不依赖 Magpie 或 Croli 桌面端。
type Runtime struct {
	dir    string
	logger *slog.Logger
	client *http.Client
	device *deviceIdentity

	// 端点默认指向 Croli 的公开服务；单测通过替换这些字段指向本地假上游。
	authorizeURL   string
	tokenURL       string
	relayURL       string
	cloudBaseURL   string
	trustedBases   map[string]bool
	creditsBaseURL string
	deviceURL      string

	mu       sync.RWMutex
	accounts map[string]*account
	order    []string
	active   string

	loginMu sync.Mutex
	flows   map[string]*oauthFlow

	catalog   []provider.CatalogModel
	catalogAt time.Time

	lastCheckin time.Time
}

var _ provider.Runtime = (*Runtime)(nil)

type runtimeState struct {
	Active string `json:"active,omitempty"`
}

// New 初始化 Croli 渠道。没有账号时保持惰性：Ready() 为 false，
// 管理台仍可通过 OAuthBegin 添加账号。
func New(dataDir string, logger *slog.Logger) (*Runtime, error) {
	if logger == nil {
		logger = slog.Default()
	}
	dir := accountsDir(dataDir)
	trusted, err := parseTrustedBases(os.Getenv("CROLI_TRUSTED_BASE_URLS"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建 Croli 数据目录失败: %w", err)
	}
	device, err := loadOrCreateDevice(dir)
	if err != nil {
		return nil, err
	}
	accounts, order, err := loadAccounts(dir)
	if err != nil {
		return nil, err
	}
	rt := &Runtime{
		dir:            dir,
		logger:         logger,
		device:         device,
		accounts:       accounts,
		order:          order,
		flows:          map[string]*oauthFlow{},
		authorizeURL:   oauthAuthorizeURL,
		tokenURL:       oauthTokenURL,
		relayURL:       relaySearchURL,
		cloudBaseURL:   cloudBase,
		trustedBases:   trusted,
		creditsBaseURL: creditsBase,
		deviceURL:      deviceAPIBase,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          32,
				MaxIdleConnsPerHost:   8,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: 120 * time.Second,
			},
		},
	}
	if raw, err := os.ReadFile(filepath.Join(dir, stateFileName)); err == nil {
		var state runtimeState
		if json.Unmarshal(raw, &state) == nil && state.Active != "" && accounts[state.Active] != nil {
			rt.active = state.Active
		}
	}
	if rt.active == "" && len(order) > 0 {
		rt.active = order[0]
	}
	return rt, nil
}

func (rt *Runtime) Name() string   { return runtimeName }
func (rt *Runtime) Prefix() string { return runtimePrefix }

// Ready 只反映本地是否有可尝试的账号，不探测上游。
func (rt *Runtime) Ready() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	for _, acct := range rt.accounts {
		acct.mu.Lock()
		ok := acct.auth.valid() && !acct.invalid
		acct.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// Models 返回最近一次成功发现的目录快照；首次调用会触发一次发现。
func (rt *Runtime) Models(ctx context.Context) []provider.CatalogModel {
	rt.mu.RLock()
	fresh := time.Since(rt.catalogAt) < catalogTTL && rt.catalog != nil
	snapshot := rt.catalog
	rt.mu.RUnlock()
	if fresh {
		return snapshot
	}
	_ = rt.RefreshModels(ctx)
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.catalog
}

// RefreshModels 向云端拉取模型目录。失败时保留上一次可用快照。
func (rt *Runtime) RefreshModels(ctx context.Context) error {
	acct, err := rt.pickAccount("")
	if err != nil {
		return err
	}
	response, err := rt.signedDo(ctx, acct, http.MethodGet, "/v1/models", nil, "")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	uid := acct.uid()
	models, err := readModels(response, uid)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	if rt.active != uid || rt.accounts[uid] != acct {
		rt.mu.Unlock()
		return errors.New("Croli 账号已切换，请重新刷新目录")
	}
	rt.catalog, rt.catalogAt = models, time.Now()
	rt.mu.Unlock()
	rt.logger.Info("Croli 模型目录已更新", "component", "croli.catalog", "models", len(models))
	return nil
}
func readModels(response *http.Response, uid string) ([]provider.CatalogModel, error) {
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		return nil, decodeCloudError(response.StatusCode, raw)
	}
	return parseCatalog(raw, uid)
}

// pickAccount 选择本次请求使用的账号：显式 uid 优先，其次当前激活账号，
// 最后按加载顺序取第一个可用账号。
func (rt *Runtime) pickAccount(uid string) (*account, error) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if uid != "" {
		if acct := rt.accounts[uid]; acct != nil {
			return acct, nil
		}
		return nil, errors.New("指定的 Croli 账号不存在")
	}
	if rt.active != "" {
		if acct := rt.accounts[rt.active]; acct != nil {
			return acct, nil
		}
	}
	for _, id := range rt.order {
		if acct := rt.accounts[id]; acct != nil {
			return acct, nil
		}
	}
	return nil, errors.New("尚未添加 Croli 账号，请先在渠道页授权登录")
}

func (rt *Runtime) addAccount(auth Auth) error {
	path := authPath(rt.dir, auth.UID)
	rt.mu.Lock()
	if err := writeAuth(path, auth); err != nil {
		rt.mu.Unlock()
		return err
	}
	if rt.accounts[auth.UID] == nil {
		rt.order = append(rt.order, auth.UID)
	}
	rt.accounts[auth.UID] = &account{path: path, auth: auth}
	if rt.active == "" {
		rt.active = auth.UID
	}
	if rt.active == auth.UID {
		rt.catalog = nil
	}
	rt.mu.Unlock()
	rt.persistState()
	return nil
}

func (rt *Runtime) saveCurrent(acct *account) error {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	acct.mu.Lock()
	defer acct.mu.Unlock()
	if rt.accounts[acct.auth.UID] != acct {
		return errors.New("Croli 账号已删除或重新授权")
	}
	return writeAuth(acct.path, acct.auth)
}

func (rt *Runtime) persistState() {
	rt.mu.RLock()
	state := runtimeState{Active: rt.active}
	rt.mu.RUnlock()
	if err := writeJSONFile(filepath.Join(rt.dir, stateFileName), state); err != nil {
		rt.logger.Warn("Croli 状态保存失败", "component", "croli.state", "error", err)
	}
}

// Accounts 返回账号快照，供管理台与账号检查复用。
func (rt *Runtime) accountsSnapshot() []map[string]any {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	rows := make([]map[string]any, 0, len(rt.accounts))
	for _, uid := range rt.order {
		acct := rt.accounts[uid]
		if acct == nil {
			continue
		}
		acct.mu.Lock()
		auth := acct.auth
		invalid := acct.invalid
		acct.mu.Unlock()
		rows = append(rows, map[string]any{
			"id":           auth.UID,
			"uid":          auth.UID,
			"label":        accountLabel(auth),
			"email":        auth.Email,
			"active":       uid == rt.active,
			"enabled":      !invalid,
			"auth_invalid": invalid,
			"has_secret":   auth.RefreshToken != "",
			"expires_at":   auth.ExpiresAt,
		})
	}
	return rows
}

// ActivateAccount 把指定账号设为默认请求账号。
func (rt *Runtime) ActivateAccount(id string) error {
	rt.mu.Lock()
	if rt.accounts[id] == nil {
		rt.mu.Unlock()
		return errors.New("Croli 账号不存在")
	}
	rt.active = id
	rt.catalog = nil
	rt.mu.Unlock()
	rt.persistState()
	return nil
}

// RenameAccount 用本地别名覆盖展示名；邮箱与 uid 作为静态信息保留。
func (rt *Runtime) RenameAccount(id, name string) error {
	rt.mu.RLock()
	acct := rt.accounts[id]
	rt.mu.RUnlock()
	if acct == nil {
		return errors.New("Croli 账号不存在")
	}
	acct.mu.Lock()
	acct.auth.Name = strings.TrimSpace(name)
	acct.mu.Unlock()
	return rt.saveCurrent(acct)
}

// DeleteAccount 删除本地凭据。Croli 侧的设备绑定不会自动解除，需要时
// 在 Croli 设置中移除。
func (rt *Runtime) DeleteAccount(id string) error {
	rt.mu.Lock()
	acct := rt.accounts[id]
	if acct == nil {
		rt.mu.Unlock()
		return errors.New("Croli 账号不存在")
	}
	if err := os.Remove(acct.path); err != nil && !os.IsNotExist(err) {
		rt.mu.Unlock()
		return err
	}
	delete(rt.accounts, id)
	order := rt.order[:0]
	for _, item := range rt.order {
		if item != id {
			order = append(order, item)
		}
	}
	rt.order = order
	if rt.active == id {
		rt.catalog = nil
		rt.active = ""
		if len(order) > 0 {
			rt.active = order[0]
		}
	}
	rt.mu.Unlock()
	rt.persistState()
	return nil
}

func decodeJSON(reader io.Reader, value any) error {
	decoder := json.NewDecoder(io.LimitReader(reader, 4<<20))
	return decoder.Decode(value)
}

func sortedModels(models []provider.CatalogModel) []provider.CatalogModel {
	sort.SliceStable(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models
}
