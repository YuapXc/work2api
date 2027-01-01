// Package trae integrates domestic IDE and SOLO accounts with the common gateway.
package trae

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/statebackup"
	"work2api/internal/store"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

type accountState struct {
	catalogRefresh           map[string]*provider.RefreshGate
	task                     taskRoute
	checkID                  string
	ModelCooldowns           map[*auth.Auth]map[string]time.Time
	channelDenials           map[channelKey]time.Time
	Auth                     *auth.Auth
	Identities               map[string]*auth.Auth
	Catalogs                 map[string][]upstream.ModelInfo
	CatalogTimes             map[string]time.Time
	CatalogErrors            map[string]bool
	consoleV3                map[string]taskRoute
	PreferredProduct         string
	Enabled                  bool
	Alias                    string
	Priority                 int
	Models                   []upstream.ModelInfo
	CatalogAt                time.Time
	Cooldown                 time.Time
	CooldownKind             upstream.ErrKind
	AskedAt, RateSince       time.Time
	RateIdle                 time.Duration
	Failures                 int
	LastUsed                 float64
	Remaining, Total, Expiry *float64
	QuotaUnit                string
	QuotaReset               *float64
	QuotaUnlimited           bool
	QuotaAt                  time.Time
	QuotaFailed              bool
	QuotaProbeAt             time.Time
	QuotaProbeDone           chan struct{}
	CreditPackages           []map[string]any
	CheckinDate              string
	CheckinPending           string
}

type Runtime struct {
	billingURL        string
	settlements       map[string]settlementEntry
	settlementFlights map[string]*settlementFlight
	settlementClock   uint64
	directRefusals    map[string][32]byte
	maintenanceGuard  *provider.MaintenanceGuard
	mu                sync.Mutex
	writeMu           sync.Mutex
	credentialFlights map[*auth.Auth]*credentialFlight
	credentialDirty   map[*auth.Auth]bool
	accounts          map[string]*accountState
	dir               string
	db                *store.DB
	transport         *http.Transport
	affinities        map[string]string
	affinityUsed      map[string]time.Time
	affinityOrder     map[string]uint64
	affinityClock     uint64
	logins            map[string]*loginState
	lastMaintenance   time.Time
	checkinPermit     chan struct{}
	stopPermit        chan struct{}
	v5Sessions        map[v5SessionKey]*v5Session
}

// One upstream UID is one ownership/quota/concurrency resource. Product
// credentials remain separate and may only serve their own verified catalog.
func (a *accountState) mergeModels() {
	byID := map[string]upstream.ModelInfo{}
	for _, product := range []string{"cn", "solo"} {
		for _, model := range a.Catalogs[product] {
			key := strings.ToLower(model.ID)
			if previous, exists := byID[key]; exists {
				model = mergeModelInfo(previous, model)
			}
			byID[key] = model
		}
	}
	a.Models = nil
	for _, model := range byID {
		a.Models = append(a.Models, model)
	}
	sort.Slice(a.Models, func(i, j int) bool { return a.Models[i].ID < a.Models[j].ID })
}
func (a *accountState) modelIdentity(model string) (*auth.Auth, string) {
	return a.modelIdentityFor(model, false)
}
func (a *accountState) modelIdentityFor(model string, image bool, available ...func(*auth.Auth) bool) (*auth.Auth, string) {
	products := []string{a.Auth.Variant}
	for _, p := range []string{"cn", "solo"} {
		if p != a.Auth.Variant {
			products = append(products, p)
		}
	}
	var fallback *auth.Auth
	var fallbackModel string
	for _, product := range products {
		identity := a.Identities[product]
		if identity == nil {
			continue
		}
		for _, m := range a.Catalogs[product] {
			if m.MatchesID(model) {
				if image && m.Multimodal != nil && !*m.Multimodal {
					continue
				}
				if len(available) > 0 && !available[0](identity) {
					continue
				}
				if !image || m.Multimodal != nil {
					return a.Identities[product], m.ID
				}
				if fallback == nil {
					fallback, fallbackModel = a.Identities[product], m.ID
				}
			}
		}
	}
	return fallback, fallbackModel
}

func New(dataDir string, db *store.DB) (*Runtime, error) {
	dir := filepath.Join(dataDir, "trae")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	r := &Runtime{dir: dir, db: db, stopPermit: make(chan struct{}, 16), accounts: map[string]*accountState{}, affinities: map[string]string{}, affinityUsed: map[string]time.Time{}, logins: map[string]*loginState{}}
	r.transport = &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 64, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 120 * time.Second}
	if _, err := os.Stat(filepath.Join(dir, ".maintenance.json")); err == nil {
		r.authGuard()
	}
	accounts, err := auth.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, a := range accounts {
		if validateAuth(a) != nil {
			continue
		}
		id := accountID(a.UID)
		if a.UID == "" {
			continue
		}
		if existing := r.accounts[id]; existing != nil {
			if current := existing.Identities[a.Variant]; current != nil && current.FilePath == filepath.Join(dir, id+"-"+a.Variant+".json") {
				continue
			}
			existing.Identities[a.Variant] = a
			if existing.Auth.Variant == a.Variant {
				existing.Auth = a
			}
			continue
		}
		state := &accountState{Auth: a, Enabled: true, Identities: map[string]*auth.Auth{a.Variant: a}, Catalogs: map[string][]upstream.ModelInfo{}, CatalogTimes: map[string]time.Time{}, CatalogErrors: map[string]bool{}}
		if row, e := db.GetAccount(id); e != nil {
			return nil, e
		} else if row != nil {
			if row["provider"] != "trae" {
				return nil, errors.New("Trae 账号标识冲突")
			}
			state.Enabled = number(row["enabled"]) != 0
			state.Alias = text(row["alias"])
			state.Priority = int(number(row["priority"]))
			state.CheckinDate = text(row["last_checkin_date"])
			state.PreferredProduct = text(row["profile"])
		}
		if sent, e := r.checkinSent(id, time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02")); e == nil && sent {
			state.CheckinPending = time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02")
		}
		r.accounts[id] = state
	}
	for id, a := range r.accounts {
		if preferred := a.Identities[a.PreferredProduct]; preferred != nil {
			a.Auth = preferred
		}
		for product := range a.Identities {
			r.loadCatalog(id, product, a)
		}
		a.mergeModels()
	}
	return r, nil
}

func accountID(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return "trae-" + hex.EncodeToString(sum[:])
}
func validateAuth(a *auth.Auth) error {
	if a == nil || a.JWT() == "" {
		return errors.New("缺少 Trae accessToken")
	}
	if a.Variant != "cn" && a.Variant != "solo" {
		return errors.New("请选择国内 IDE 或 SOLO 授权身份")
	}
	if a.Domain != "" && a.Domain != "trae.cn" && a.Domain != "www.trae.cn" {
		return errors.New("暂不支持该 Trae 区域")
	}
	// Never allow imported metadata or OAuth callbacks to choose network targets.
	a.Domain = "trae.cn"
	a.APIHost = upstream.OAuthHost
	return nil
}
func text(v any) string { s, _ := v.(string); return s }
func number(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case int:
		return float64(n)
	}
	return 0
}
func nowSec() float64                   { return float64(time.Now().UnixNano()) / 1e9 }
func (r *Runtime) Name() string         { return "trae" }
func (r *Runtime) Prefix() string       { return "trae/" }
func (r *Runtime) SupportsPortal() bool { return true }

func (r *Runtime) PortalModels(_ context.Context, models map[string]bool, _ bool, _ func(string) bool) []provider.PortalModel {
	r.mu.Lock()
	catalog := r.modelsLocked(models)
	r.mu.Unlock()
	var out []provider.PortalModel
	for _, m := range catalog {
		uids, _ := m.Extra["account_uids"].([]string)
		out = append(out, provider.NewPortalModel(m.ID, uids, false))
	}
	return out
}
func (r *Runtime) Close() error {
	r.mu.Lock()
	for id, login := range r.logins {
		if login.Cancel != nil {
			login.Cancel()
		}
		login.Listener.Close()
		delete(r.logins, id)
	}
	r.mu.Unlock()
	r.transport.CloseIdleConnections()
	return nil
}
func (r *Runtime) StateSources() []provider.StateSource {
	return []provider.StateSource{{Path: r.dir, Required: true}}
}
func (r *Runtime) Ready() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.accounts {
		if a.Enabled {
			return true
		}
	}
	return false
}

type contextTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t contextTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Done() == nil {
		return t.base.RoundTrip(req.WithContext(t.ctx))
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	if err := t.ctx.Err(); err != nil {
		cancel()
	}
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		stop()
		cancel()
		return resp, err
	}
	resp.Body = &contextResponseBody{ReadCloser: resp.Body, cancel: cancel, stop: stop}
	return resp, nil
}

type contextResponseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	stop   func() bool
}

func (b *contextResponseBody) Close() error {
	defer b.cancel()
	defer b.stop()
	return b.ReadCloser.Close()
}
func (r *Runtime) client(ctx context.Context) *upstream.Client {
	c := upstream.New()
	c.FallbackConsole = r.switchToConsumer
	t := contextTransport{ctx: ctx, base: r.transport}
	noRedirect := func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTP = &http.Client{Transport: t, Timeout: 30 * time.Second, CheckRedirect: noRedirect}
	c.StreamHTTP = &http.Client{Transport: t, CheckRedirect: noRedirect}
	return c
}
func (r *Runtime) ensure(ctx context.Context, a *auth.Auth) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	before, captured := a.TryMaintenanceIdentity()
	r.mu.Lock()
	available := r.identityAvailableLocked(a)
	r.mu.Unlock()
	if !available {
		return provider.ErrMaintenanceLogin
	}
	err := r.refreshCredentials(ctx, a, false)
	if err != nil && captured {
		r.observeMaintenance(a, "auth", before, err)
	}
	return err
}

func (r *Runtime) Models(context.Context) []provider.CatalogModel {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.modelsLocked(nil)
}

func (r *Runtime) ResolveCatalogName(_ provider.Protocol, model string, visible func(string, string) bool) (string, bool, error) {
	if model != "trae/step-5" {
		return model, false, nil
	}
	const legacy = "trae/step-5-preview"
	r.mu.Lock()
	defer r.mu.Unlock()
	found := false
	for id, account := range r.accounts {
		if !account.Enabled {
			continue
		}
		if identity, _ := account.modelIdentity("step-5"); identity != nil && (visible == nil || visible(model, id)) {
			return model, true, nil
		}
		if identity, _ := account.modelIdentityFor("step-5-preview", false, func(a *auth.Auth) bool {
			return !a.EnterpriseConsole && !upstream.IsIntlVariant(a.Variant)
		}); identity != nil && (visible == nil || visible(legacy, id)) {
			found = true
		}
	}
	if found {
		return legacy, true, nil
	}
	return model, false, nil
}

func (r *Runtime) SelectedModels(_ context.Context, requested map[string]bool) []provider.CatalogModel {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.modelsLocked(requested)
}
func (r *Runtime) modelsLocked(requested map[string]bool) []provider.CatalogModel {
	maxMode := r.maxModeEnabled()
	merged := map[string]provider.CatalogModel{}
	for id, a := range r.accounts {
		if !a.Enabled {
			continue
		}
		now := time.Now()
		for _, m := range a.Models {
			name := "trae/" + strings.ToLower(m.ID)
			if requested != nil && !requested[name] {
				continue
			}
			if len(a.ModelCooldowns) > 0 {
				key := strings.ToLower(m.ID)
				identity, _ := a.modelIdentityFor(m.ID, false, func(identity *auth.Auth) bool {
					return identity.EnterpriseConsole || upstream.IsIntlVariant(identity.Variant) ||
						!now.Before(a.ModelCooldowns[identity][key])
				})
				if identity == nil {
					continue
				}
			}
			m = m.WithMaxMode(maxMode)
			m.ContextWindow = m.EffectiveContextWindow()
			m = displayPricing(a, m)
			entry := merged[name]
			if entry.ID == "" {
				entry = provider.CatalogModel{ID: name, Name: m.Name, Context: int(m.ContextWindow), MaxOutput: int(m.MaxTokens), Extra: map[string]any{"account_uids": []string{}}}
				applyModelCapabilities(&entry, m)
			} else {
				mergeCatalogCapabilities(&entry, m)
			}
			entry.Extra["account_uids"] = append(entry.Extra["account_uids"].([]string), id)
			entry.Extra["catalog_stale"] = entry.Extra["catalog_stale"] == true || catalogStale(a)
			merged[name] = entry
		}
	}
	keys := make([]string, 0, len(merged))
	for id := range merged {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	out := make([]provider.CatalogModel, 0, len(keys))
	for _, id := range keys {
		out = append(out, merged[id])
	}
	return out
}

func (r *Runtime) RefreshAccount(ctx context.Context, id string) error {
	r.mu.Lock()
	a := r.accounts[id]
	if a == nil {
		r.mu.Unlock()
		return errors.New("账号不存在")
	}
	// Catalog refreshes can originate from the periodic job and the account
	// page at once. Serialize publication per product and authorization.
	if a.catalogRefresh == nil {
		a.catalogRefresh = make(map[string]*provider.RefreshGate)
	}
	type target struct {
		product  string
		identity *auth.Auth
		gate     *provider.RefreshGate
	}
	targets := make([]target, 0, len(a.Identities))
	for product, identity := range a.Identities {
		if a.catalogRefresh[product] == nil {
			a.catalogRefresh[product] = &provider.RefreshGate{}
		}
		targets = append(targets, target{product, identity, a.catalogRefresh[product]})
	}
	r.mu.Unlock()
	var failures []error
	for _, t := range targets {
		identity, product := t.identity, t.product
		err := t.gate.Do(ctx, identity.MaintenanceIdentity(), func(ctx context.Context) error {
			return r.refreshCatalogProduct(ctx, id, product, a, identity)
		})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (r *Runtime) refreshCatalogProduct(ctx context.Context, id, product string, a *accountState, identity *auth.Auth) error {
	if err := r.ensureMaintenance(ctx, identity); err != nil {
		r.markCatalogFailure(id, product, a)
		return err
	}
	fetch := func(ctx context.Context) error {
		fingerprint := identity.MaintenanceIdentity()
		models, err := r.client(ctx).FetchModels(identity)
		r.observeMaintenance(identity, "catalog", fingerprint, err)
		if err != nil {
			return err
		}
		if identity.MaintenanceIdentity() != fingerprint {
			return provider.ErrMaintenancePaused
		}
		return r.commitCatalog(id, product, identity, models)
	}
	ran, err := r.authGuard().Recover(ctx, id+":"+product+":catalog", identity.MaintenanceIdentity(), fetch)
	if err == nil && !ran {
		err = fetch(ctx)
	}
	if err != nil {
		r.markCatalogFailure(id, product, a)
		return errors.New("Trae 模型目录刷新失败；保留上次成功目录")
	}
	return nil
}

func (r *Runtime) RefreshModels(ctx context.Context) error {
	r.mu.Lock()
	ids := []string{}
	for id := range r.accounts {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	var errs []error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.RefreshAccount(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Import validates identity and catalog before persisting. The authorization
// wrapper can serialize this operation with contribution ownership changes.
func (r *Runtime) AddAccountByToken(ctx context.Context, token string, opts map[string]any) (map[string]any, error) {
	return r.importAccount(ctx, token, opts, 0)
}
func (r *Runtime) AddOwnedAccount(ctx context.Context, token string, opts map[string]any, userID int64) (map[string]any, error) {
	if userID <= 0 {
		return nil, errors.New("缺少账号归属")
	}
	return r.importAccount(ctx, token, opts, userID)
}
func (r *Runtime) importAccount(ctx context.Context, token string, opts map[string]any, ownerID int64) (map[string]any, error) {
	a, err := auth.Parse([]byte(token))
	if err != nil {
		return nil, errors.New("请输入 Trae 导出的 JSON 凭据")
	}
	if variant := text(opts["product"]); variant != "" {
		if a.Variant != "" && a.Variant != variant {
			return nil, errors.New("所选产品与凭据授权身份不同，请选择凭据对应的产品")
		}
		a.Variant = variant
	}
	if err := validateAuth(a); err != nil {
		return nil, err
	}
	uid, nickname, enterprise, err := r.client(ctx).GetUserInfo(a)
	if err != nil || uid == "" {
		return nil, errors.New("Trae 凭据验证失败")
	}
	a.UID = uid
	a.Nickname = nickname
	a.EnterpriseID = enterprise
	models, err := r.client(ctx).FetchModels(a)
	if err != nil || len(models) == 0 {
		return nil, errors.New("Trae 账号暂无可验证的模型目录")
	}
	id := accountID(uid)
	// Admin import cannot overwrite a user contribution, even if its old token
	// was withdrawn or revoked. Only the owner flow explicitly opts into restore.
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	leave := statebackup.Enter()
	defer leave()
	owner, err := r.db.ContributionByAccount(id)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if owner != nil && ownerID != owner.UserID {
		return nil, errors.New("账号已有用户归属，不能覆盖")
	}
	if ownerID > 0 {
		if owner != nil && owner.Status != "active" && owner.Status != "private" && owner.Status != "verifying" {
			changed, e := r.db.SetContributionStatus(owner.ID, ownerID, owner.Status, "verifying", "本人重新授权")
			if e != nil {
				return nil, e
			}
			if !changed {
				return nil, store.ErrConflict
			}
			owner.Status = "verifying"
		}
		if owner == nil {
			// A platform credential cannot be claimed by user import.
			if existing, e := r.db.GetAccount(id); e != nil {
				return nil, e
			} else if existing != nil {
				return nil, errors.New("该账号已由平台管理，不能认领")
			}
			contribution, e := r.db.CreateContribution(ownerID, id, "trae", "domestic", "verifying")
			if e != nil {
				return nil, e
			}
			owner = &store.Contribution{ID: contribution, UserID: ownerID, AccountUID: id, Provider: "trae", Status: "verifying"}
		}
	}
	a.FilePath = filepath.Join(r.dir, id+"-"+a.Variant+".json")
	r.mu.Lock()
	previous := r.accounts[id]
	r.mu.Unlock()
	if _, err = r.db.UpsertProviderAccount(store.ProviderAccount{UID: id, Provider: "trae", Nickname: nickname, EnterpriseID: enterprise, Domain: "trae.cn", Profile: a.Variant, Auth: map[string]any{}}); err != nil {
		return nil, err
	}
	if err = a.SaveAtomic(); err != nil {
		return nil, err
	}
	if previous != nil {
		if old := previous.Identities[a.Variant]; old != nil && old.FilePath != a.FilePath && filepath.Dir(old.FilePath) == r.dir {
			if err = os.Remove(old.FilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	r.mu.Lock()
	state := &accountState{Auth: a, PreferredProduct: a.Variant, Enabled: true, Models: models, CatalogAt: time.Now(), Identities: map[string]*auth.Auth{}, Catalogs: map[string][]upstream.ModelInfo{}, CatalogTimes: map[string]time.Time{}, CatalogErrors: map[string]bool{}}
	if previous != nil {
		for product, identity := range previous.Identities {
			state.Identities[product] = identity
			// Preserve in-flight ownership for products whose login did not change.
			if gate := previous.catalogRefresh[product]; product != a.Variant && gate != nil {
				if state.catalogRefresh == nil {
					state.catalogRefresh = make(map[string]*provider.RefreshGate)
				}
				state.catalogRefresh[product] = gate
			}
		}
		for product, catalog := range previous.Catalogs {
			state.Catalogs[product] = catalog
		}
		state.CheckinDate, state.CheckinPending = previous.CheckinDate, previous.CheckinPending
		state.Enabled = previous.Enabled
		state.Alias = previous.Alias
		state.Priority = previous.Priority
		for product, at := range previous.CatalogTimes {
			state.CatalogTimes[product] = at
		}
		for product, failed := range previous.CatalogErrors {
			state.CatalogErrors[product] = failed
		}
		state.Remaining, state.Total, state.Expiry = previous.Remaining, previous.Total, previous.Expiry
		state.QuotaUnit, state.QuotaReset, state.QuotaUnlimited = previous.QuotaUnit, previous.QuotaReset, previous.QuotaUnlimited
		state.QuotaAt, state.QuotaFailed, state.CreditPackages = previous.QuotaAt, previous.QuotaFailed, previous.CreditPackages
	}
	if previous != nil && previous.Auth != nil && isEnterpriseQuotaUnit(previous.QuotaUnit) != a.UsesEnterpriseConsole() {
		state.Remaining, state.Total, state.Expiry = nil, nil, nil
		state.QuotaUnit, state.QuotaReset, state.QuotaUnlimited = "", nil, false
		state.QuotaAt, state.QuotaFailed, state.CreditPackages = time.Time{}, false, nil
	}
	state.Identities[a.Variant] = a
	state.Catalogs[a.Variant] = models
	state.CatalogTimes[a.Variant] = state.CatalogAt
	state.mergeModels()
	r.accounts[id] = state
	r.mu.Unlock()
	if err := r.writeCatalog(id, a.Variant, models, state.CatalogAt, a.UsesEnterpriseConsole()); err != nil {
		r.mu.Lock()
		state.CatalogErrors[a.Variant] = true
		r.mu.Unlock()
		return nil, err
	}
	if ownerID > 0 && owner.Status == "verifying" {
		if err = r.db.ActivateContribution(owner.ID, ownerID); err != nil {
			return nil, err
		}
		if previous != nil && !previous.Enabled {
			if err = r.db.SetAccountState(id, map[string]any{"enabled": false}); err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{"id": id, "uid": id, "label": nickname, "product": a.Variant, "provider": "trae"}, nil
}

func (r *Runtime) change(id string, fields map[string]any, apply func(*accountState)) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	leave := statebackup.Enter()
	defer leave()
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.accounts[id]
	if a == nil {
		return errors.New("账号不存在")
	}
	if err := r.db.SetAccountState(id, fields); err != nil {
		return err
	}
	apply(a)
	return nil
}
func (r *Runtime) SetAccountEnabled(id string, enabled bool) error {
	return r.change(id, map[string]any{"enabled": enabled}, func(a *accountState) {
		if a.Enabled != enabled {
			a.Enabled, a.checkID = enabled, ""
		}
	})
}
func (r *Runtime) RenameAccount(id, name string) error {
	if len([]rune(name)) > 64 {
		return errors.New("别名过长")
	}
	return r.change(id, map[string]any{"alias": strings.TrimSpace(name)}, func(a *accountState) { a.Alias = strings.TrimSpace(name) })
}
func (r *Runtime) SetAccountPriority(id string, n int) error {
	if n < 0 || n > 1000 {
		return errors.New("优先级需为 0–1000")
	}
	return r.change(id, map[string]any{"priority": n}, func(a *accountState) { a.Priority = n })
}
func (r *Runtime) DeleteAccount(id string) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	leave := statebackup.Enter()
	defer leave()
	owner, err := r.db.ContributionByAccount(id)
	if err != nil {
		return err
	}
	if owner != nil {
		return errors.New("用户账号请通过贡献管理撤权；不能删除归属")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.accounts[id]
	if a == nil {
		return errors.New("账号不存在")
	}
	if err := r.db.SetAccountState(id, map[string]any{"enabled": false}); err != nil {
		return err
	}
	a.Enabled = false
	for _, identity := range a.Identities {
		if err := os.Remove(identity.FilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(r.catalogPath(id, identity.Variant)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(r.checkinMarker(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	if _, err := r.db.DeleteAccount(id); err != nil {
		return err
	}
	delete(r.accounts, id)
	return nil
}

func (r *Runtime) AdminData(context.Context) provider.AdminData {
	guard := r.authGuard()
	r.mu.Lock()
	defer r.mu.Unlock()
	data := provider.AdminData{DisplayName: "Trae", Capabilities: []string{"accounts", "models", "credits", "checkin", "add_account", "oauth", "local_import"}, Accounts: []map[string]any{}, Resources: []provider.ResourceSummary{}, Notes: "添加国内 IDE 或 Work/SOLO 账号；产品身份保留，模型调用自动选择符合条件的账号。"}
	data.Maintenance = []provider.MaintenanceOption{{Key: "trae_settled_usage", Label: "回填已结算用量", Description: "默认关闭；国内个人网关额外查询已结算账单，最多等待3秒，结算完成立即返回；企业额度与直连不参与"}, {Key: "trae_max_mode", Label: "Trae Max 大窗口", Description: "实时目录明确支持且窗口更大时启用；关闭后使用默认窗口，更多输入可能增加消费"}, {Key: "trae_auto_quota", Label: "自动刷新 Trae 额度", Description: "启动自动读取一次；开启后每 30 分钟刷新，未知额度保持未知"}, {Key: "trae_auto_checkin", Label: "自动 Trae 签到", Description: "仅使用已授权设备身份，不轮换设备"}, {Key: "trae_long_rate_cooldown", Label: "持续 4011 延长冷却", Description: "默认关闭；国内账号持续限流或闲置后的首个请求被限流时，冷却至少 30 分钟，避免反复尝试"}}
	now := time.Now()
	accountRows := make(map[string]map[string]any, len(r.accounts))
	denied := make(map[string]map[string]time.Time)
	for id, a := range r.accounts {
		label := a.Alias
		if label == "" {
			label = a.Auth.Nickname
		}
		healthy := a.Enabled && !time.Now().Before(a.Cooldown)
		row := map[string]any{"checkin_pending": a.CheckinPending == time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02") && a.CheckinDate != a.CheckinPending, "id": id, "uid": id, "provider": "trae", "label": label, "nickname": a.Auth.Nickname, "alias": a.Alias, "source": "import", "product": a.Auth.Variant, "site": "domestic", "enabled": a.Enabled, "healthy": healthy, "priority": a.Priority, "credits_remaining": a.Remaining, "credits_total": a.Total, "credits_expire_at": a.Expiry, "quota_stale": time.Since(a.QuotaAt) > 30*time.Minute, "quota_refresh_failed": a.QuotaFailed, "last_checkin_date": a.CheckinDate, "quota_unit": "credits", "credit_packages": a.CreditPackages, "catalog_stale": catalogStale(a)}
		pending := []map[string]any{}
		for _, product := range []string{"cn", "solo", "intl"} {
			identity := a.Identities[product]
			if identity == nil {
				continue
			}
			fingerprint, ready := identity.TryMaintenanceIdentity()
			if !ready {
				continue
			}
			for _, scope := range []string{"auth", "catalog", "quota", "checkin"} {
				state := guard.State(id+":"+product+":"+scope, fingerprint)
				if state.Kind != "" {
					pending = append(pending, state.Public(product+" · "+map[string]string{"auth": "授权", "catalog": "模型目录", "quota": "额度", "checkin": "签到"}[scope]))
				}
			}
		}
		if len(pending) > 0 {
			row["maintenance"] = pending
		}
		active, invalid := 0, 0
		for _, identity := range a.Identities {
			active++
			if !r.identityAvailableLocked(identity) {
				invalid++
			}
		}
		if invalid > 0 {
			row["auth_invalid"] = invalid == active
			row["auth_partial"] = invalid < active
			row["healthy"] = healthy && invalid < active
		}
		row["failure_count"] = a.Failures
		if time.Now().Before(a.Cooldown) {
			row["cooldown_until"] = float64(a.Cooldown.UnixMilli()) / 1000
			row["cooldown_kind"] = a.CooldownKind.String()
		}
		accountRows[id] = row
		for key, until := range a.channelDenials {
			if !a.Enabled || !now.Before(until) || a.Identities[key.identity.Variant] != key.identity {
				continue
			}
			access := a.modelAccess(key.model, false, now, r.identityAvailableLocked)
			if access.channelUntil.After(now) && access.channelUntil.After(a.Cooldown) {
				if denied[key.model] == nil {
					denied[key.model] = make(map[string]time.Time)
				}
				denied[key.model][id] = access.channelUntil
			}
		}
		if !a.QuotaAt.IsZero() {
			row["quota_updated_at"] = float64(a.QuotaAt.Unix())
		}
		catalogStatus := map[string]any{}
		for product := range a.Identities {
			at := a.CatalogTimes[product]
			status := map[string]any{"model_count": len(a.Catalogs[product]), "refresh_failed": a.CatalogErrors[product], "stale": time.Since(at) > 30*time.Minute || a.CatalogErrors[product]}
			if !at.IsZero() {
				status["updated_at"] = float64(at.Unix())
			}
			catalogStatus[product] = status
		}
		row["catalog_status"] = catalogStatus
		products := []string{}
		for _, p := range []string{"cn", "solo"} {
			if a.Identities[p] != nil {
				products = append(products, p)
			}
		}
		row["products"] = products
		if a.QuotaUnit != "" {
			row["quota_unit"] = a.QuotaUnit
		}
		row["quota_reset_at"], row["quota_unlimited"] = a.QuotaReset, a.QuotaUnlimited
		data.Accounts = append(data.Accounts, row)
		domain, unitLabel := a.quotaDomain()
		budget := provider.CreditBudget(row, domain, label, unitLabel, float64(time.Now().Unix()))
		budget.EstimateUnavailable = "缺少逐次调用消费依据"
		data.Budgets = append(data.Budgets, budget)
		actions := map[string]provider.ResourceAction{"rename": {Label: "别名", Enabled: true}, "enabled": {Label: "启用", Enabled: true}, "priority": {Label: "优先级", Enabled: true}, "delete": {Label: "删除", Enabled: true, Confirmation: "删除网关导入的账号凭据？"}}
		data.Resources = append(data.Resources, provider.ResourceMetadata(row, "account", actions))
		data.Ready = data.Ready || a.Enabled
	}
	sort.Slice(data.Accounts, func(i, j int) bool { return text(data.Accounts[i]["id"]) < text(data.Accounts[j]["id"]) })
	data.Models = []map[string]any{}
	for _, model := range r.modelsLocked(nil) {
		item := map[string]any{"id": model.ID, "name": model.Name, "provider": "trae", "context_length": model.Context, "max_output_tokens": model.MaxOutput, "vision": model.Vision}
		for key, value := range model.Extra {
			if key != "account_uids" {
				item[key] = value
			}
		}
		if blocked := denied[strings.TrimPrefix(model.ID, "trae/")]; len(blocked) > 0 {
			ids, _ := model.Extra["account_uids"].([]string)
			sort.Strings(ids)
			rows := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				account := accountRows[id]
				row := map[string]any{"uid": id, "label": account["label"], "healthy": account["healthy"]}
				if until, ok := blocked[id]; ok {
					row["healthy"], row["model_cooldown"] = false, true
					row["model_cooldown_reason"] = "Trae 拒绝当前模型入口（U002），网关暂缓重试"
					row["model_cooldown_until"] = float64(until.UnixMilli()) / 1000
				} else if until := account["cooldown_until"]; until != nil {
					row["cooldown_until"] = until
				}
				rows = append(rows, row)
			}
			item["accounts"] = rows
		}
		data.Models = append(data.Models, item)
	}
	healthyCount := 0
	for _, account := range data.Accounts {
		if account["healthy"] == true {
			healthyCount++
		}
	}
	data.Status = map[string]any{"account_count": len(data.Accounts), "healthy_count": healthyCount, "model_count": len(data.Models)}
	return data
}

func (r *Runtime) Warm(ctx context.Context) {
	// Balances are memory-only. Hydrate once on startup independently of the
	// optional periodic refresh, without querying disabled accounts.
	r.mu.Lock()
	ids := []string{}
	for id, a := range r.accounts {
		if a.Enabled {
			ids = append(ids, id)
		}
	}
	r.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_ = r.refreshQuota(probeCtx, id, false)
		cancel()
	}
	_ = r.RefreshModels(ctx)
}
func (r *Runtime) Maintain(ctx context.Context, settings map[string]string, now time.Time) {
	r.mu.Lock()
	due := now.Sub(r.lastMaintenance) >= 30*time.Minute
	if due {
		r.lastMaintenance = now
	}
	r.mu.Unlock()
	if !due {
		return
	}
	_ = r.RefreshModels(ctx)
	if settings["trae_auto_quota"] == "1" {
		_, _ = r.AdminRefreshCredits(ctx)
	}
	if settings["trae_auto_checkin"] == "1" {
		_, _ = r.AdminCheckin(ctx)
	}
}

func (r *Runtime) selectAccount(req provider.ServeRequest, model, session string, tried, busy map[string]bool) (string, error) {
	return r.selectAccountFor(req, model, session, tried, busy, false)
}
func (a *accountState) creditBudget(now float64) provider.BudgetPool {
	domain, unit := a.quotaDomain()
	return provider.CreditBudget(map[string]any{"credits_remaining": a.Remaining, "credits_expire_at": a.Expiry, "credit_packages": a.CreditPackages}, domain, "", unit, now)
}

func isEnterpriseQuotaUnit(unit string) bool { return unit == "CNY" || unit == "tokens" }

func (a *accountState) quotaDomain() (string, string) {
	switch a.QuotaUnit {
	case "tokens":
		return "tokens", "Tokens"
	case "CNY":
		return "CNY", "元"
	default:
		return "credits", "积分"
	}
}

func accountInScope(caller provider.Caller, id string, excluded map[string]bool) bool {
	if caller.TestAccount != "" {
		return id == caller.TestAccount && caller.AccountScope[id]
	}
	if caller.UserID > 0 {
		return caller.AccountScope[id]
	}
	return !excluded[id]
}

func (r *Runtime) selectAccountFor(req provider.ServeRequest, model, session string, tried, busy map[string]bool, image bool) (string, error) {
	var excluded map[string]bool
	if req.Caller.UserID <= 0 && req.Caller.TestAccount == "" {
		var err error
		excluded, err = r.db.PrivatePoolExcludedUIDs()
		if err != nil {
			return "", err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	choices := []provider.Candidate{}
	waiting := false
	var coolingUntil, channelUntil time.Time
	modelBlocked := false
	now := time.Now()
	nowFloat := float64(now.UnixNano()) / 1e9
	for id, a := range r.accounts {
		if !a.Enabled || tried[id] || !accountInScope(req.Caller, id, excluded) {
			continue
		}
		access := a.modelAccess(model, image, now, r.identityAvailableLocked)
		if !access.ready {
			modelBlocked = modelBlocked || access.plan
			if access.channelUntil.IsZero() {
				continue
			}
			if access.channelUntil.After(a.Cooldown) {
				if channelUntil.IsZero() || access.channelUntil.Before(channelUntil) {
					channelUntil = access.channelUntil
				}
				continue
			}
		}
		if now.Before(a.Cooldown) {
			if coolingUntil.IsZero() || a.Cooldown.Before(coolingUntil) {
				coolingUntil = a.Cooldown
			}
			continue
		}
		budget := a.creditBudget(nowFloat)
		if budget.Remaining != nil && *budget.Remaining <= 0 {
			continue
		}
		if busy[id] {
			waiting = true
			continue
		}
		days, amount := math.Inf(1), 0.0
		if budget.ExpiresAt != nil {
			days = (*budget.ExpiresAt - nowFloat) / 86400
			amount = budget.Expiring
		}
		choices = append(choices, provider.Candidate{ID: id, Domestic: true, Remaining: budget.Remaining, Total: a.Total, ExpiryDays: days, ExpiringAmount: amount, Priority: a.Priority, Failures: a.Failures, LastUsed: a.LastUsed})
	}
	if session != "" {
		sticky := r.affinities[session]
		if time.Since(r.affinityUsed[session]) > 24*time.Hour {
			delete(r.affinities, session)
			delete(r.affinityUsed, session)
			delete(r.affinityOrder, session)
			sticky = ""
		}
		for _, c := range choices {
			if c.ID == sticky {
				return sticky, nil
			}
		}
	}
	id := provider.SelectCandidate(choices, false, 7, nowSec())
	if id == "" {
		if waiting {
			return "", nil
		}
		if !channelUntil.IsZero() && (coolingUntil.IsZero() || channelUntil.Before(coolingUntil)) {
			e := provider.NewAPIError(429, "Trae 刚刚拒绝了该模型的调用入口（U002），网关暂缓重复请求，本次未发送到上游", "model_cooldown")
			e.Body["error"].(map[string]any)["source"] = "gateway_selection"
			e.RetryAfter = int(math.Ceil(channelUntil.Sub(now).Seconds()))
			return "", e
		}
		if !coolingUntil.IsZero() {
			status := 503
			if req.AppName == "model-test" || req.Caller.TestAccount != "" {
				status = 429
			}
			e := provider.NewAPIError(status, "可调用该模型的账号正在网关冷却，本次未发送到 Trae", "account_cooldown")
			e.RetryAfter = int(math.Ceil(coolingUntil.Sub(now).Seconds()))
			return "", e
		}
		var refusal *provider.APIError
		if modelBlocked {
			refusal = provider.NewAPIError(403, "当前账号套餐暂不支持该 Trae 模型，请选择其他模型或有权账号", "model_unavailable")
		} else {
			refusal = provider.NewAPIError(503, "当前没有可用且有权调用该模型的 Trae 账号", "account_unavailable")
		}
		if req.AppName == "model-test" || req.Caller.TestAccount != "" {
			refusal.Body["error"].(map[string]any)["source"] = "gateway_selection"
		}
		return "", refusal
	}
	r.accounts[id].LastUsed = nowSec()
	return id, nil
}

var _ provider.Runtime = (*Runtime)(nil)

func (r *Runtime) maxModeEnabled() bool {
	if r.db == nil {
		return true
	}
	settings, err := r.db.GetSettings()
	return err != nil || settings["trae_max_mode"] != "0"
}
