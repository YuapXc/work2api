// Package models is the dynamic model-catalog service: it pulls available
// models from upstream per account and caches them. Ported from
// workbuddy_one/models.py.
package models

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	stdurl "net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/workbuddy/httpclient"
	"work2api/internal/workbuddy/pool"
	"work2api/internal/workbuddy/siterouting"
)

const (
	defaultTTL           = 3600
	failCooldown         = 300
	OfflineModelsSetting = "workbuddy_offline_models"
)

// modalityOverride forces the true modality of models the upstream mislabels.
var modalityOverride = map[string]bool{
	"hy4-preview": false, "hy3": false, "glm-5.3": false, "glm-5.2": false,
	"glm-5.1": false, "deepseek-v4-flash": false, "deepseek-v4-pro": false,
	"glm-5.3-flash": true, "glm-5v-turbo": true, "kimi-k3": true, "kimi-k3-1": true,
	"kimi-k2.7": true, "kimi-k2.6": true, "kimi-k2.5": true, "minimax-m3": true,
	"deepseek-v4.1-flash": true,
	// space-bunny 原生多模态（buddy-proxy 实测图片输入可用；id 必须全小写，
	// Space-Bunny/SPACE-BUNNY 均被上游拒为 11102）
	"space-bunny": true,
}

// Settings is the minimal settings source (for model_ttl_min).
type Settings interface {
	GetSettings() (map[string]string, error)
}

// catalogClient is the credential-manager capability models needs.
type catalogClient interface {
	CatalogHeaders() (map[string]string, error)
}

// catalogSource enumerates the per-profile catalog endpoints, richest first.
// 0.6.3 起上游双路拉取：官方客户端 /v3/config（国际版 CLI 白名单含
// deepseek-v4.1-flash 等，插件目录会漏）+ 区域插件目录。两路共享解析与
// 禁用标志，同 ID 先到先得（/v3/config 元数据优先），插件专属模型保留。
func catalogSources(profile string) ([]string, error) {
	ep, err := siterouting.EndpointForProfile(profile)
	if err != nil {
		return nil, err
	}
	v3 := ep + "/v3/config"
	legacy, err := siterouting.LegacyCatalogURLForProfile(profile)
	if err != nil || legacy == v3 {
		return []string{v3}, nil
	}
	return []string{v3, legacy}, nil
}

// Registry is the thread-safe dynamic model catalog.
type Registry struct {
	maintenance *provider.MaintenanceGuard
	pool        *pool.Pool
	db          Settings
	client      *http.Client

	refreshMu     sync.Mutex
	mu            sync.Mutex
	models        []map[string]any
	modelIndex    map[string]map[string]any
	accountCosts  map[[2]string]map[string]float64
	mediaAccounts map[string]map[string]map[string]any
	promotions    map[[2]string]promotionSnapshot
	reasoning     map[string]map[string]any
	fetchedAt     float64
	lastFail      float64
	stale         bool
	source        string
	// catalogCache 按 (profile, uid, url) 保存各来源的成功快照：单一路失败
	// 不砍掉另一来源的专属模型（上游 0.6.3 _catalog_cache 同款）。
	catalogCache map[[3]string][]fetchedModel
	offline      map[string]map[string]int64

	routingRevision uint64
}

// New builds a Registry over an account pool.
func New(p *pool.Pool, db Settings) *Registry {
	return NewWithCatalogClient(p, db, httpclient.New(20*time.Second))
}

// NewWithCatalogClient permits a caller-owned transport for catalog retrieval.
func NewWithCatalogClient(p *pool.Pool, db Settings, client *http.Client) *Registry {
	if client == nil {
		client = httpclient.New(20 * time.Second)
	}
	r := &Registry{
		maintenance:  provider.NewMaintenanceGuard(""),
		pool:         p,
		db:           db,
		client:       client,
		reasoning:    map[string]map[string]any{},
		catalogCache: map[[3]string][]fetchedModel{},
		source:       "static",
	}
	if db != nil {
		if settings, err := db.GetSettings(); err == nil {
			raw := settings[OfflineModelsSetting]
			if len(raw) > 0 && len(raw) <= 1<<20 {
				_ = json.Unmarshal([]byte(raw), &r.offline)
			}
		}
	}
	return r
}

func (r *Registry) ttl() int {
	if r.db != nil {
		if s, err := r.db.GetSettings(); err == nil {
			if m, err := strconv.Atoi(s["model_ttl_min"]); err == nil && m >= 1 && m <= 1440 {
				return m * 60
			}
		}
	}
	return defaultTTL
}

func nowSec() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// List returns current models (OpenAI /v1/models entries), refreshing if stale.
func (r *Registry) List() []map[string]any { return r.ListContext(context.Background()) }

func (r *Registry) ListContext(ctx context.Context) []map[string]any {
	now := nowSec()
	ttl := float64(r.ttl())
	r.mu.Lock()
	if len(r.models) > 0 && (now-r.fetchedAt) < ttl {
		out := r.catalogViewLocked()
		r.mu.Unlock()
		return out
	}
	inFailCooldown := r.lastFail != 0 && (now-r.lastFail) < failCooldown
	r.mu.Unlock()
	if inFailCooldown {
		return r.ListCached()
	}
	return r.RefreshContext(ctx)
}

// ListCached returns a read-only snapshot without triggering network refresh.
func (r *Registry) ListCached() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.catalogViewLocked()
}

// SelectedCached applies the same per-site offline filtering as ListCached.
func (r *Registry) SelectedCached(requested map[string]bool) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().Unix()
	accounts := make(map[string]*pool.Account)
	out := make([]map[string]any, 0, len(requested))
	for member, enabled := range requested {
		if !enabled || !strings.HasPrefix(member, "workbuddy/") {
			continue
		}
		entry := r.modelLocked(strings.TrimPrefix(member, "workbuddy/"))
		if visible := r.visibleEntryLocked(entry, now, accounts); visible != nil {
			out = append(out, withStandardFields(visible))
		}
	}
	return out
}
func (r *Registry) AccessModels() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return withStandardAll(r.models)
}

func (r *Registry) ModelOfflineInScope(model string, scope map[string]bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	marks := r.offline[model]
	if len(marks) == 0 || r.pool == nil {
		return false
	}
	now := time.Now().Unix()
	var matches bool
	for uid := range scope {
		if !scope[uid] {
			continue
		}
		account := r.pool.RouteIdentity(uid)
		if account == nil || marks[account.Endpoint()] <= now {
			return false
		}
		matches = true
	}
	return matches
}

func (r *Registry) catalogViewLocked() []map[string]any {
	if len(r.offline) == 0 {
		return withStandardAll(r.models)
	}
	now := time.Now().Unix()
	accounts := make(map[string]*pool.Account)
	out := make([]map[string]any, 0, len(r.models))
	for _, entry := range r.models {
		if visible := r.visibleEntryLocked(entry, now, accounts); visible != nil {
			out = append(out, withStandardFields(visible))
		}
	}
	return out
}

func (r *Registry) visibleEntryLocked(entry map[string]any, now int64, accounts map[string]*pool.Account) map[string]any {
	if entry == nil {
		return nil
	}
	marks := r.offline[str(entry["id"])]
	if len(marks) == 0 {
		return cloneMap(entry)
	}
	uids, _ := entry["account_uids"].([]string)
	remaining := make([]string, 0, len(uids))
	var profiles []string
	regions := make(map[string]float64)
	removed := false
	for _, uid := range uids {
		acc, cached := accounts[uid]
		if !cached && r.pool != nil {
			acc = r.pool.RouteIdentity(uid)
			accounts[uid] = acc
		}
		if acc != nil && marks[acc.Endpoint()] > now {
			removed = true
			continue
		}
		remaining = append(remaining, uid)
		if acc == nil {
			continue
		}
		if !contains(profiles, acc.Profile) {
			profiles = append(profiles, acc.Profile)
		}
		cost, known := r.accountCosts[[2]string{acc.Profile, uid}][str(entry["id"])]
		if region := siterouting.ProfileSite(acc.Profile); known {
			if current, ok := regions[region]; !ok || cost < current {
				regions[region] = cost
			}
		}
	}
	if !removed {
		return cloneMap(entry)
	}
	if len(remaining) == 0 {
		return nil
	}
	out := cloneMap(entry)
	out["account_uids"], out["profiles"] = remaining, profiles
	delete(out, "credits")
	delete(out, "credits_by_region")
	if len(regions) > 0 {
		out["credits_by_region"] = regions
	}
	return out
}

func (r *Registry) SetModelOffline(uid, model string, offline bool) {
	if r.pool == nil || model == "" || len(model) > 200 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !offline && len(r.offline[model]) == 0 {
		return
	}
	account := r.pool.RouteIdentity(uid)
	if account == nil {
		return
	}
	site := account.Endpoint()
	if site == "" {
		return
	}
	now := time.Now()
	if offline {
		if r.offline[model][site] > now.Unix() {
			return
		}
		if r.offline == nil {
			r.offline = make(map[string]map[string]int64)
		}
		if r.offline[model] == nil {
			r.offline[model] = make(map[string]int64)
		}
		r.offline[model][site] = now.Add(7 * 24 * time.Hour).Unix()
	} else {
		if _, exists := r.offline[model][site]; !exists {
			return
		}
		delete(r.offline[model], site)
	}
	for id, sites := range r.offline {
		for origin, expiry := range sites {
			if expiry <= now.Unix() {
				delete(sites, origin)
			}
		}
		if len(sites) == 0 {
			delete(r.offline, id)
		}
	}
	if storage, ok := r.db.(interface{ SaveSettings(map[string]string) error }); ok {
		raw, _ := json.Marshal(r.offline)
		if err := storage.SaveSettings(map[string]string{OfflineModelsSetting: string(raw)}); err != nil {
			log.Print("保存 WorkBuddy 下线模型状态失败")
		}
	}
}

// CachedModel reads one catalog entry without projecting the whole directory.
// The second result distinguishes an empty catalog from an unknown model.
func (r *Registry) CachedModel(model string) (map[string]any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.modelLocked(model)
	if entry == nil {
		return nil, len(r.models) > 0
	}
	return cloneMap(entry), true
}

func (r *Registry) ResolveStep5(model string) string {
	if model != "step-5-preview" && model != "step-5" {
		return model
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.modelLocked(model) != nil {
		return model
	}
	if model == "step-5-preview" && r.modelLocked("step-5") != nil {
		return "step-5"
	}
	if model == "step-5" && r.modelLocked("step-5-preview") != nil {
		return "step-5-preview"
	}
	return model
}

func (r *Registry) modelLocked(model string) map[string]any {
	if r.modelIndex == nil {
		r.modelIndex = make(map[string]map[string]any, len(r.models))
		for _, entry := range r.models {
			id := str(entry["id"])
			if _, ok := r.modelIndex[id]; !ok {
				r.modelIndex[id] = entry
			}
		}
	}
	return r.modelIndex[model]
}

// ClearCatalogSnapshots drops every per-source success snapshot (tests and
// administrative resets only): the next refresh republishes from live sources
// alone, without any fallback history.
func (r *Registry) ClearCatalogSnapshots() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.catalogCache = map[[3]string][]fetchedModel{}
	r.promotions = nil
}

// IDs returns the current model ids.
func (r *Registry) IDs() []string {
	list := r.List()
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, str(m["id"]))
	}
	return out
}

// Source returns the current model source.
func (r *Registry) Source() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.source
}

// CreditsByRegion returns a model's per-site cost coefficients (e.g.
// {"domestic":0.03,"international":0}) from the cache; nil if unknown. A site
// absent from the map means the catalog gave no value there (not free).
func (r *Registry) CreditsByRegion(model string) map[string]float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.modelLocked(model); m != nil {
		if cbr, ok := m["credits_by_region"].(map[string]float64); ok && len(cbr) > 0 {
			out := make(map[string]float64, len(cbr))
			for k, v := range cbr {
				out[k] = v
			}
			return out
		}
		return nil
	}
	return nil
}

// AccountCosts preserves account-specific offers instead of borrowing whichever
// account supplied the merged regional catalog. It never fetches the network.
func (r *Registry) AccountCosts(profile, uid string) map[string]float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]float64{}
	for id, cost := range r.accountCosts[[2]string{profile, uid}] {
		out[id] = cost
	}
	return out
}

// ModelQuotes takes one consistent view of per-account prices, including zero.
func (r *Registry) ModelQuotes(model string, accounts []pool.RoutingAccount, allowed map[string]bool) map[string]float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	quotes := make(map[string]float64, len(allowed))
	for _, a := range accounts {
		if allowed[a.UID] {
			if price, ok := r.accountCosts[[2]string{a.Profile, a.UID}][model]; ok {
				quotes[a.UID] = price
			}
		}
	}
	return quotes
}

func (r *Registry) RoutingRevision() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.routingRevision
}

func (r *Registry) AccountCost(profile, uid, model string) *float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if value, ok := r.accountCosts[[2]string{profile, uid}][model]; ok {
		return &value
	}
	return nil
}

// Refresh force-refreshes the model cache.
func (r *Registry) Refresh() []map[string]any {
	return r.RefreshContext(context.Background())
}

var ErrRefreshFailed = errors.New("模型目录刷新失败，保留现有目录")
var ErrPartialRefresh = errors.New("部分模型目录来源刷新失败")

type catalogFailureKey struct{}

func noteCatalogFailure(ctx context.Context) {
	if failures, _ := ctx.Value(catalogFailureKey{}).(*int); failures != nil {
		(*failures)++
	}
}

func (r *Registry) Stale() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.stale }

func (r *Registry) RefreshContext(ctx context.Context) []map[string]any {
	out, _ := r.RefreshWithStatus(ctx)
	return out
}

// Return explicit failure information without losing last confirmed access.
func (r *Registry) RefreshWithStatus(ctx context.Context) ([]map[string]any, error) {
	for !r.refreshMu.TryLock() {
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return r.ListCached(), ctx.Err()
		case <-timer.C:
		}
	}
	defer r.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return r.ListCached(), err
	}
	failures := 0
	fetched := r.fetchFromUpstreamContext(context.WithValue(ctx, catalogFailureKey{}, &failures))
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		r.stale = true
		return r.catalogViewLocked(), ctx.Err()
	}
	if fetched == nil {
		r.lastFail = nowSec()
		r.stale = true
		if len(r.models) > 0 {
			r.source = "dynamic"
		} else {
			r.source = "empty"
		}
		return r.catalogViewLocked(), ErrRefreshFailed
	}
	r.models = nil
	r.routingRevision++
	r.modelIndex = nil
	r.reasoning = map[string]map[string]any{}
	for _, f := range fetched {
		r.models = append(r.models, f.entry)
		if f.reasoning != nil {
			r.reasoning[f.id] = f.reasoning
		}
	}
	r.fetchedAt = nowSec()
	r.lastFail = 0
	r.source = "dynamic"
	r.stale = failures > 0
	out := r.catalogViewLocked()
	log.Printf("模型列表已刷新: %d 个", len(fetched))
	if failures > 0 {
		return out, ErrPartialRefresh
	}
	return out, nil
}

// ReasoningEfforts returns supported effort levels for a model (nil if unknown).
func (r *Registry) ReasoningEfforts(model string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reasoningEffortsLocked(model)
}

// EffortsTable returns the dynamic per-model effort table for reasoning
// downgrade (model → supported efforts).
func (r *Registry) EffortsTable() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string][]string{}
	for id := range r.reasoning {
		if eff := r.reasoningEffortsLocked(id); eff != nil {
			out[id] = eff
		}
	}
	return out
}

func (r *Registry) reasoningEffortsLocked(model string) []string {
	cfg := r.reasoning[model]
	if cfg == nil {
		return nil
	}
	var efforts []string
	if se, ok := cfg["supportedEfforts"].([]string); ok {
		efforts = append(efforts, se...)
	}
	if boolOf(cfg["onlyReasoning"]) {
		filtered := efforts[:0]
		for _, level := range efforts {
			normalized := strings.ToLower(strings.TrimSpace(level))
			if normalized != "off" && normalized != "none" {
				filtered = append(filtered, level)
			}
		}
		efforts = filtered
	}
	// A default rung is not a supported set. Unknown thinking levels must pass
	// through; off compatibility is handled separately for each request.
	if len(efforts) == 0 {
		return nil
	}
	// onlyReasoning models cannot disable thinking: never offer off even if the
	// catalog also claims canDisableThinking — the catalog field ranks below the
	// stronger onlyReasoning semantic constraint (measured on glm-5.2: both
	// regions accept "off" yet still emit reasoning, so the catalog's
	// onlyReasoning:false is not honored by the model server).
	if canDisable, _ := cfg["canDisableThinking"].(bool); canDisable && !boolOf(cfg["onlyReasoning"]) && !contains(efforts, "off") {
		efforts = append(efforts, "off")
	}
	if len(efforts) == 0 {
		return nil
	}
	return efforts
}

// RequestEfforts separates explicit support from default-rung off compatibility.
// A known catalog with unknown support returns a non-nil empty table so callers
// do not silently substitute the cold-start support table.
func (r *Registry) RequestEfforts(model, requested string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg, known := r.reasoning[model]
	if !known {
		return nil
	}
	if levels := r.reasoningEffortsLocked(model); levels != nil {
		return levels
	}
	requested = strings.ToLower(strings.TrimSpace(requested))
	if (requested == "off" || requested == "none") && boolOf(cfg["onlyReasoning"]) {
		for _, key := range []string{"defaultEffort", "effort"} {
			if level := str(cfg[key]); level != "" {
				return []string{level}
			}
		}
	}
	return []string{}
}

// MaxOutputTokens returns a model's max output token limit (0 if unknown).
func (r *Registry) MaxOutputTokens(model string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.modelLocked(model); m != nil {
		if n, ok := toInt(m["max_output_tokens"]); ok {
			return n
		}
	}
	return 0
}

type fetchedModel struct {
	id        string
	entry     map[string]any
	reasoning map[string]any
	// fresh 标记本路是否为本次真实观测（false = 成功快照回落）：
	// 合并时真实观测优先于快照，与跨账号的「真实观测可覆盖失败回落」同口径。
	fresh bool
}

func (r *Registry) fetchFromUpstream() []fetchedModel {
	return r.fetchFromUpstreamContext(context.Background())
}

func (r *Registry) fetchFromUpstreamContext(ctx context.Context) []fetchedModel {
	var accounts []*pool.Account
	for _, a := range r.pool.Accounts() {
		// 手动停用（含共享池「贡献验证中」）的账号不参与目录拉取：
		// 对齐上游 0.6.3，停用账号不应被一次目录请求唤醒/触发风控。
		if a.Enabled {
			accounts = append(accounts, a)
		}
	}
	if len(accounts) == 0 {
		if a := r.pool.Pick(nil, nil, 0); a != nil {
			accounts = []*pool.Account{a}
		}
	}
	live := make(map[[2]string]bool, len(accounts))
	for _, a := range accounts {
		live[[2]string{a.Profile, a.UID}] = true
	}
	r.mu.Lock()
	for key := range r.promotions {
		if !live[key] {
			delete(r.promotions, key)
		}
	}
	r.mu.Unlock()
	if len(accounts) == 0 {
		return nil
	}
	merged := map[string]fetchedModel{}
	// Preserve only previously confirmed UID mappings on a failed refresh.
	// Never infer access from another account's site/profile.
	r.mu.Lock()
	previous := cloneAll(r.models)
	r.mu.Unlock()
	var order []string
	modelProfiles := map[string][]string{}
	modelAccounts := map[string][]string{}
	benchmarkNames := map[string][]string{}
	benchmarkDefaults := map[string]string{}
	benchmarkDefaultConflicts := map[string]bool{}
	// 每模型每站点的成本系数（domestic/international）。合并是先到先得、会丢掉落败
	// 站点的 credits，这里单独按站点各记一份，让界面能如实显示"同模型两站点不同价"，
	// 也供成本优先选号用。nil（该站点没给值）不记，绝不当 0。
	creditsByRegion := map[string]map[string]float64{}
	anyOK := false
	fresh := map[string]bool{}
	freshCredits := map[string]bool{}
	for _, account := range accounts {
		if ctx.Err() != nil {
			return nil
		}
		got := r.fetchOneContext(ctx, account)
		observed := got != nil
		if got == nil {
			for _, old := range previous {
				uids, _ := old["account_uids"].([]string)
				if !contains(uids, account.UID) || str(old["id"]) == "auto" {
					continue
				}
				old = cloneModelEntry(old)
				region := siterouting.ProfileSite(account.Profile)
				delete(old, "credits")
				if costs, ok := old["credits_by_region"].(map[string]float64); ok {
					if cost, exists := costs[region]; exists {
						old["credits"] = cost
					}
				}
				reasoning, _ := old["reasoning"].(map[string]any)
				got = append(got, fetchedModel{id: str(old["id"]), entry: old, reasoning: reasoning})
			}
		} else {
			anyOK = true
		}
		region := siterouting.ProfileSite(account.Profile)
		for _, fm := range got {
			// Combine capability restrictions after selecting fresh metadata.
			previous, exists := merged[fm.id]
			locked := boolOf(fm.reasoning["onlyReasoning"]) || boolOf(previous.reasoning["onlyReasoning"])
			if !exists {
				merged[fm.id] = fm
				order = append(order, fm.id)
			} else if observed && fm.fresh && !fresh[fm.id] {
				merged[fm.id] = fm
			}
			chosen := merged[fm.id]
			if locked {
				chosen.reasoning["onlyReasoning"] = true
				chosen.entry["reasoning"] = chosen.reasoning
			}
			if observed && fm.fresh {
				fresh[fm.id] = true
			}
			if c, ok := fm.entry["credits"].(float64); ok {
				if creditsByRegion[fm.id] == nil {
					creditsByRegion[fm.id] = map[string]float64{}
				}
				costKey := fm.id + "\x00" + region
				if _, seen := creditsByRegion[fm.id][region]; !seen || observed && fm.fresh && !freshCredits[costKey] {
					creditsByRegion[fm.id][region] = c
				}
				if observed && fm.fresh {
					freshCredits[costKey] = true
				}
			}
			if !contains(modelProfiles[fm.id], account.Profile) {
				modelProfiles[fm.id] = append(modelProfiles[fm.id], account.Profile)
			}
			if !contains(modelAccounts[fm.id], account.UID) {
				modelAccounts[fm.id] = append(modelAccounts[fm.id], account.UID)
			}
			names, _ := fm.entry["benchmark_names"].([]string)
			for _, name := range append(append([]string(nil), names...), str(fm.entry["name"])) {
				if name != "" && !contains(benchmarkNames[fm.id], name) {
					benchmarkNames[fm.id] = append(benchmarkNames[fm.id], name)
				}
			}
			level := str(fm.reasoning["defaultEffort"])
			if level == "" {
				level = str(fm.reasoning["effort"])
			}
			if previous, seen := benchmarkDefaults[fm.id]; seen && previous != level || fm.entry["benchmark_default_conflict"] == true {
				benchmarkDefaultConflicts[fm.id] = true
			}
			benchmarkDefaults[fm.id] = level
		}
	}
	if !anyOK {
		return nil
	}
	out := []fetchedModel{}
	for _, id := range order {
		fm := merged[id]
		fm.entry["profiles"] = modelProfiles[id]
		fm.entry["account_uids"] = modelAccounts[id]
		if len(benchmarkNames[id]) > 1 {
			fm.entry["benchmark_names"] = benchmarkNames[id]
		}
		if benchmarkDefaultConflicts[id] {
			fm.entry["benchmark_default_conflict"] = true
		}
		if cbr := creditsByRegion[id]; len(cbr) > 0 {
			fm.entry["credits_by_region"] = cbr
		}
		out = append(out, fm)
	}
	labelAlikeModels(out)
	// ensure "auto"
	wbProfiles := map[string]struct{}{}
	var wbUIDs []string
	for _, a := range accounts {
		if a.Provider == "workbuddy" {
			wbProfiles[a.Profile] = struct{}{}
			wbUIDs = append(wbUIDs, a.UID)
		}
	}
	hasAuto := false
	for _, fm := range out {
		if fm.id == "auto" {
			hasAuto = true
			fm.entry["profiles"] = sortedSet(wbProfiles)
			fm.entry["account_uids"] = wbUIDs
		}
	}
	if len(wbUIDs) > 0 && !hasAuto {
		autoEntry := entry("auto", "Auto", 0, 0)
		autoEntry["reasoning"] = map[string]any{"supportsReasoning": true, "onlyReasoning": true}
		autoEntry["modality"] = "text"
		autoEntry["profiles"] = sortedSet(wbProfiles)
		autoEntry["account_uids"] = wbUIDs
		out = append([]fetchedModel{{id: "auto", entry: autoEntry, reasoning: map[string]any{"supportsReasoning": true, "onlyReasoning": true}}}, out...)
	}
	return out
}

func labelAlikeModels(models []fetchedModel) {
	groups := map[string][]fetchedModel{}
	for _, m := range models {
		if name := str(m.entry["name"]); name != "" {
			groups[name] = append(groups[name], m)
		}
	}
	for name, group := range groups {
		if len(group) < 2 {
			continue
		}
		base := group[0].id
		for _, candidate := range group {
			if slices.ContainsFunc(group, func(other fetchedModel) bool {
				return other.id != candidate.id && !strings.HasPrefix(other.id, candidate.id+"-")
			}) {
				continue
			}
			base = candidate.id
			break
		}
		for _, m := range group {
			if m.id != base {
				suffix := m.id
				if rest, ok := strings.CutPrefix(m.id, base+"-"); ok && rest != "" {
					suffix = strings.ToUpper(rest)
				}
				m.entry["name"] = name + " (" + suffix + ")"
			}
		}
	}
}

// RefreshAccount verifies only this account and merges its confirmed model IDs.
// Do not extend the TTL of other accounts or infer permissions from a profile.
func (r *Registry) RefreshAccount(ctx context.Context, uid string) bool {
	for !r.refreshMu.TryLock() {
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	defer r.refreshMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	account := r.pool.Get(uid)
	if account == nil || !account.Enabled {
		return false
	}
	got := r.fetchOneContext(ctx, account)
	if got == nil {
		return false
	}
	if account.Provider == "workbuddy" {
		hasAuto := false
		for _, f := range got {
			if f.id == "auto" {
				hasAuto = true
			}
		}
		if !hasAuto {
			e := entry("auto", "Auto", 0, 0)
			e["reasoning"] = map[string]any{"supportsReasoning": true, "onlyReasoning": true}
			got = append(got, fetchedModel{id: "auto", entry: e, reasoning: e["reasoning"].(map[string]any)})
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	updated := []map[string]any{}
	byID := map[string]map[string]any{}
	for _, old := range cloneAll(r.models) {
		uids, _ := old["account_uids"].([]string)
		remaining := []string{}
		for _, id := range uids {
			if id != uid {
				remaining = append(remaining, id)
			}
		}
		if len(remaining) == 0 {
			delete(r.reasoning, str(old["id"]))
			continue
		}
		old["account_uids"] = remaining
		updated = append(updated, old)
		byID[str(old["id"])] = old
	}
	for _, f := range got {
		e := byID[f.id]
		if e == nil {
			e = f.entry
			e["account_uids"] = []string{}
			e["profiles"] = []string{}
			byID[f.id] = e
			updated = append(updated, e)
			if f.reasoning != nil {
				r.reasoning[f.id] = f.reasoning
			}
		}
		ids, _ := e["account_uids"].([]string)
		e["account_uids"] = append(ids, uid)
		profiles, _ := e["profiles"].([]string)
		if !contains(profiles, account.Profile) {
			e["profiles"] = append(profiles, account.Profile)
		}
		if cost, ok := f.entry["credits"].(float64); ok {
			oldCosts, _ := e["credits_by_region"].(map[string]float64)
			cbr := map[string]float64{}
			for region, value := range oldCosts {
				cbr[region] = value
			}
			if cbr == nil {
				cbr = map[string]float64{}
			}
			cbr[siterouting.ProfileSite(account.Profile)] = cost
			e["credits_by_region"] = cbr
		}
	}
	r.models = updated
	r.routingRevision++
	r.modelIndex = nil
	r.source = "dynamic"
	r.lastFail = 0
	return true
}

func (r *Registry) fetchOne(account *pool.Account) []fetchedModel {
	return r.fetchOneContext(context.Background(), account)
}

func (r *Registry) fetchOneContext(ctx context.Context, account *pool.Account) []fetchedModel {
	if account.Provider == "qoder" {
		return nil // qoder deferred
	}
	cc, ok := account.Mgr.(catalogClient)
	if !ok {
		noteCatalogFailure(ctx)
		return nil
	}
	if m, ok := account.Mgr.(credentialAuthorization); ok && m.AuthorizationInvalid() {
		noteCatalogFailure(ctx)
		return nil
	}
	var headers map[string]string
	var err error
	if m, ok := account.Mgr.(contextCatalogClient); ok {
		headers, err = m.CatalogHeadersContext(ctx)
	} else {
		headers, err = cc.CatalogHeaders()
	}
	if err != nil {
		noteCatalogFailure(ctx)
		return nil
	}
	sources, err := catalogSources(account.Profile)
	if err != nil {
		noteCatalogFailure(ctx)
		return nil
	}
	base, _ := siterouting.EndpointForProfile(account.Profile)
	for i, source := range sources {
		sources[i] = account.Endpoint() + strings.TrimPrefix(source, base)
	}
	merged := map[string]fetchedModel{}
	var order []string
	freshAny := false
	authorizationUnavailable := false
	for _, url := range sources {
		fetched := r.fetchCatalogURL(ctx, url, headers, account)
		if fetched == nil {
			noteCatalogFailure(ctx)
			if r.maintenance != nil && r.maintenance.State(catalogPrefix(account)+"cli:"+url, catalogIdentity(account)).Kind == "authorization_unverified" {
				authorizationUnavailable = true
			}
		}
		key := [3]string{account.Profile, account.UID, url}
		r.mu.Lock()
		if fetched != nil {
			r.catalogCache[key] = fetched
		}
		entries := fetched
		if entries == nil {
			// 单路失败回落成功快照。注意空目录（cli 白名单为空）是合法响应：
			// 它表示「该来源一个模型都不给」，必须覆盖旧快照（含清空），
			// 否则上游下架的模型会借快照永远留存（REVOKED 语义）。
			entries = r.catalogCache[key]
		}
		r.mu.Unlock()
		if fetched != nil {
			freshAny = true
		}
		for _, fm := range entries {
			fm.entry = cloneModelEntry(fm.entry)
			fm.reasoning, _ = fm.entry["reasoning"].(map[string]any)
			fm.fresh = fetched != nil
			previous, exists := merged[fm.id]
			if !exists {
				merged[fm.id] = fm
				order = append(order, fm.id)
			} else if fm.fresh && !previous.fresh {
				merged[fm.id] = fm
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if !freshAny { // 全部来源失败不能伪装成一次成功刷新：冷却账号、交给失败退避。
		if ctx.Err() == nil && !authorizationUnavailable {
			r.pool.OnFailure(account.UID, 60)
		}
		return nil
	}
	r.refreshPromotionMetadata(ctx, account, sources[0], headers)
	out := make([]fetchedModel, 0, len(order))
	for _, id := range order {
		out = append(out, merged[id])
	}
	if capable, ok := account.Mgr.(interface{ SupportsTranscription() bool }); ok && capable.SupportsTranscription() {
		builtin := entry("wb-asr", "音频转写", 0, 0)
		builtin["model_type"] = "audio"
		builtin["media_tags"] = []any{"audio-to-text"}
		builtin["capability_source"] = "official_cli_protocol"
		builtin["profile"] = account.Profile
		builtin["reasoning"] = map[string]any{}
		found := false
		for _, m := range out {
			if m.id == "wb-asr" {
				found = true
			}
		}
		if !found {
			out = append(out, fetchedModel{id: "wb-asr", entry: builtin, reasoning: map[string]any{}, fresh: true})
		}
	}
	if capable, ok := account.Mgr.(interface{ SupportsSpeech() bool }); ok && capable.SupportsSpeech() {
		for _, spec := range [][3]string{{"workbuddy-tts", "文本转语音", "text-to-audio"}, {"workbuddy-transcribe", "语音输入转写", "audio-to-text"}} {
			if _, exists := merged[spec[0]]; exists {
				continue
			}
			builtin := entry(spec[0], spec[1], 0, 0)
			builtin["model_type"], builtin["media_tags"], builtin["reasoning"] = "audio", []any{spec[2]}, map[string]any{}
			builtin["profile"], builtin["capability_source"] = account.Profile, "official_desktop_protocol"
			if spec[0] == "workbuddy-tts" {
				builtin["response_formats"] = []any{"wav", "pcm"}
			} else {
				builtin["response_formats"] = []any{"json", "text"}
			}
			out = append(out, fetchedModel{id: spec[0], entry: builtin, reasoning: map[string]any{}, fresh: true})
		}
	}
	costs := map[string]float64{}
	for _, model := range out {
		if cost, ok := model.entry["credits"].(float64); ok && cost >= 0 && !math.IsNaN(cost) && !math.IsInf(cost, 0) {
			costs[model.id] = cost
		}
	}
	r.mu.Lock()
	if r.accountCosts == nil {
		r.accountCosts = map[[2]string]map[string]float64{}
	}
	key := [2]string{account.Profile, account.UID}
	if !maps.Equal(r.accountCosts[key], costs) {
		r.accountCosts[key] = costs
		r.routingRevision++
	}
	if r.mediaAccounts == nil {
		r.mediaAccounts = map[string]map[string]map[string]any{}
	}
	media := map[string]map[string]any{}
	for _, m := range out {
		if m.entry["model_type"] != nil {
			media[m.id] = cloneModelEntry(m.entry)
		}
	}
	r.mediaAccounts[account.UID] = media
	r.mu.Unlock()
	return out
}

// fetchCatalogURL 拉取单路目录并共享 CLI 白名单/禁用标志/元数据解析。
// 失败返回 nil（HTTP 错误、业务错误码、畸形响应、无 cli 白名单且无企业自定义模型均算失败）。
func (r *Registry) fetchCatalogURL(ctx context.Context, url string, headers map[string]string, account *pool.Account) []fetchedModel {
	d := r.fetchMaintainedCatalog(ctx, url, headers, account, "cli")
	if d == nil {
		return nil
	}
	if strings.HasSuffix(url, "/v3/config") {
		r.savePromotionMetadata(account, d)
	}
	modelsRaw, _ := d["models"].([]any)
	agents, _ := d["agents"].([]any)
	var cliIDs []any
	cliFound := false
	for _, ag := range agents {
		if a, ok := ag.(map[string]any); ok && a["name"] == "cli" {
			cliIDs, cliFound = a["models"].([]any)
			break
		}
	}
	if !cliFound {
		modelsRaw = nil
	}
	enterprise := strings.TrimSpace(headers["X-Enterprise-Id"])
	if (account.Profile == "cn-cli" || account.Profile == "intl-cli") && strings.HasSuffix(url, "/v3/config") && enterprise != "" && enterprise != "." && enterprise != ".." {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		rows, _ := r.fetchCatalogEnvelope(readCtx, strings.TrimSuffix(url, "/v3/config")+"/console/enterprises/"+stdurl.PathEscape(enterprise)+"/config/models", headers)
		cancel()
		known := make(map[string]bool, len(modelsRaw))
		for _, raw := range modelsRaw {
			m, _ := raw.(map[string]any)
			known[str(m["id"])] = true
		}
		extra, _ := rows.([]any)

		for _, raw := range extra {
			m, _ := raw.(map[string]any)
			id := str(m["id"])
			if strings.HasPrefix(id, "custom:") && !known[id] {
				modelsRaw = append(modelsRaw, m)
				known[id] = true
			}
		}
	}
	if !cliFound && len(modelsRaw) == 0 {
		return nil
	}
	dyn := map[string]map[string]any{}
	for _, m := range modelsRaw {
		if mm, ok := m.(map[string]any); ok {
			if id := str(mm["id"]); id != "" {
				dyn[id] = mm
			}
		}
	}
	// Media capabilities are independent of the chat agent whitelist.
	seenIDs := map[string]bool{}
	for _, mid := range cliIDs {
		seenIDs[str(mid)] = true
	}
	for _, raw := range modelsRaw {
		m, _ := raw.(map[string]any)
		if (MediaKind(m) != "" || strings.HasPrefix(str(m["id"]), "custom:")) && !seenIDs[str(m["id"])] {
			cliIDs = append(cliIDs, m["id"])
			seenIDs[str(m["id"])] = true
		}
	}
	out := []fetchedModel{}
	for _, midAny := range cliIDs {
		mid := str(midAny)
		m := dyn[mid]
		if m == nil {
			continue
		}
		if disabled, _ := m["disabled"].(bool); disabled {
			continue
		}
		e := entry(mid, str(m["name"]), intOf(m["maxInputTokens"]), intOf(m["maxOutputTokens"]))
		reasoning := extractReasoning(m)
		e["reasoning"] = reasoning
		for k, v := range extractCaps(m) {
			e[k] = v
		}
		if kind := MediaKind(m); kind != "" {
			e["model_type"] = kind
			e["media_tags"] = m["tags"]
			e["video_generation"] = cloneCatalogValue(m["videoGeneration"])
			e["image_generation"] = cloneCatalogValue(m["imageGeneration"])
			e["supportsToolCall"] = false
			e["reasoning"] = map[string]any{}
			reasoning = map[string]any{}
		}
		e = withStandardFields(e)
		e["profile"] = account.Profile
		out = append(out, fetchedModel{id: mid, entry: e, reasoning: reasoning})
	}
	// An authoritative empty whitelist revokes its previous source snapshot.
	return out
}

func (r *Registry) fetchCatalogDocument(ctx context.Context, url string, headers map[string]string) map[string]any {
	data, _ := r.fetchCatalogDocumentResult(ctx, url, headers)
	return data
}

func (r *Registry) fetchCatalogDocumentResult(ctx context.Context, url string, headers map[string]string) (map[string]any, error) {
	raw, err := r.fetchCatalogEnvelope(ctx, url, headers)
	if err != nil {
		return nil, err
	}
	d, _ := raw.(map[string]any)
	if d == nil {
		return nil, errors.New("模型目录响应无效")
	}
	return d, nil
}
func (r *Registry) fetchCatalogEnvelope(ctx context.Context, url string, headers map[string]string) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("模型目录无响应")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, &catalogResponseError{status: resp.StatusCode}
	}
	var data map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&data) != nil {
		return nil, errors.New("模型目录响应无效")
	}
	// 业务错误码（上游按 code 字段报错时 HTTP 仍是 200）：不信任其中的模型清单。
	if code, hasCode := data["code"]; hasCode {
		switch c := code.(type) {
		case float64:
			if c == 12153 {
				return nil, &catalogResponseError{status: resp.StatusCode, code: 12153}
			}
			if c != 0 {
				return nil, errors.New("模型目录响应无效")
			}
		case string:
			if c == "12153" {
				return nil, &catalogResponseError{status: resp.StatusCode, code: 12153}
			}
			if c != "0" {
				return nil, errors.New("模型目录响应无效")
			}
		case nil:
		default:
			return nil, errors.New("模型目录响应无效")
		}
	}
	return data["data"], nil
}

func entry(mid, name string, ctx, maxtok int) map[string]any {
	if name == "" {
		name = mid
	}
	return map[string]any{
		"id": mid, "object": "model", "created": 1700000000, "owned_by": "workbuddy",
		"name": name, "context_length": ctx, "max_output_tokens": maxtok,
	}
}

func withStandardFields(e map[string]any) map[string]any {
	if kind, _ := e["model_type"].(string); kind == "image" || kind == "video" || kind == "audio" {
		e["vision"], e["image"], e["supports_image"] = false, false, false
		e["modalities"] = []string{"text"}
		e["input_modalities"] = []string{"text"}
		if tags, ok := e["media_tags"].([]any); ok {
			for _, tag := range tags {
				if tag == "image-to-image" || tag == "image-to-video" {
					e["input_modalities"] = []string{"text", "image"}
				}
			}
		}
		if kind == "image" {
			endpoints := []string{"image-generation"}
			if tags, ok := e["media_tags"].([]any); ok {
				for _, tag := range tags {
					if tag == "image-to-image" {
						endpoints = append(endpoints, "image-edit")
						break
					}
				}
			}
			e["supported_endpoint_types"] = endpoints
		} else if kind == "video" {
			e["supported_endpoint_types"] = []string{"openai-video"}
		}
		e["output_modalities"] = []string{kind}
		if kind == "audio" {
			e["input_modalities"] = []string{"audio", "video"}
			e["output_modalities"] = []string{"text"}
		}
		if kind == "audio" && e["capability_source"] == "official_desktop_protocol" {
			e["input_modalities"] = []string{"audio"}
		}
		if tags, ok := e["media_tags"].([]any); ok {
			for _, tag := range tags {
				if tag == "text-to-audio" {
					e["input_modalities"] = []string{"text"}
					e["output_modalities"] = []string{"audio"}
				}
			}
		}
		return e
	}
	multimodal := e["modality"] == "multimodal"
	if si, ok := e["supportsImages"].(bool); ok && si {
		multimodal = true
	}
	e["vision"] = multimodal
	e["image"] = multimodal
	e["supports_image"] = multimodal
	if multimodal {
		e["modalities"] = []string{"text", "image"}
		e["input_modalities"] = []string{"text", "image"}
	} else {
		e["modalities"] = []string{"text"}
		e["input_modalities"] = []string{"text"}
	}
	e["output_modalities"] = []string{"text"}
	return e
}

func withStandardAll(models []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, withStandardFields(cloneMap(m)))
	}
	return out
}

func extractReasoning(m map[string]any) map[string]any {
	cfg := map[string]any{
		"supportsReasoning": boolOf(m["supportsReasoning"]),
		"onlyReasoning":     boolOf(m["onlyReasoning"]),
	}
	if r, ok := m["reasoning"].(map[string]any); ok {
		if _, has := r["canDisableThinking"]; has {
			cfg["canDisableThinking"] = boolOf(r["canDisableThinking"])
		}
		if de, ok := r["defaultEffort"].(string); ok && de != "" {
			cfg["defaultEffort"] = de
		}
		if se, ok := r["supportedEfforts"].([]any); ok && len(se) > 0 {
			var list []string
			for _, x := range se {
				list = append(list, str(x))
			}
			cfg["supportedEfforts"] = list
		}
		// `effort`: the domestic catalog uses it instead of defaultEffort
		// (measured across both regions, 18 models carry it; it never co-occurs
		// with supportedEfforts). It records the DEFAULT rung the model runs at,
		// NOT the supported set — upstream does not validate reasoning_effort
		// values, so this is recorded for display/merge ranking only and must
		// never feed effort clamping.
		if _, hasDefault := cfg["defaultEffort"]; !hasDefault {
			if e, ok := r["effort"].(string); ok && e != "" {
				cfg["effort"] = e
			}
		}
	}
	return cfg
}

func extractCaps(m map[string]any) map[string]any {
	mid := str(m["id"])
	supportsImages := boolOf(m["supportsImages"])
	imgDisabled := boolOf(m["disabledMultimodal"])
	var modality string
	if forced, ok := modalityOverride[mid]; ok {
		supportsImages = forced
		if forced {
			modality = "multimodal"
		} else {
			modality = "text"
		}
	} else if supportsImages && !imgDisabled {
		modality = "multimodal"
	} else {
		modality = "text"
	}
	var credits any
	switch cr := m["credits"].(type) {
	case string:
		s := strings.TrimSpace(strings.ReplaceAll(cr, "x", ""))
		if s != "" {
			fields := strings.Fields(s)
			if len(fields) > 0 {
				if f, err := strconv.ParseFloat(fields[0], 64); err == nil {
					credits = f
				}
			}
		}
	case float64:
		credits = cr
	}
	desc := str(m["descriptionZh"])
	if desc == "" {
		desc = str(m["descriptionEn"])
	}
	// 上游 catalog 的 tags 里偶带营销标记（如 "badge:夜间折扣:#3B82F6"），
	// 原样透传给 WebUI 做价格时段提醒展示。
	var tags []any
	if t, ok := m["tags"].([]any); ok {
		tags = t
	}
	return map[string]any{
		"modality":         modality,
		"supportsToolCall": boolOf(m["supportsToolCall"]),
		"supportsImages":   supportsImages,
		"credits":          credits,
		"temperature":      m["temperature"],
		"top_p":            m["top_p"],
		"vendor":           m["vendor"],
		"description":      desc,
		"tags":             tags,
	}
}

// --- helpers ---

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func boolOf(v any) bool {
	b, _ := v.(bool)
	return b
}

func intOf(v any) int {
	if n, ok := toInt(v); ok {
		return n
	}
	return 0
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case int:
		return x, true
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func sortedSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneAll(models []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, cloneModelEntry(m))
	}
	return out
}

// Entries cross refresh/publication boundaries; all mutable nested containers
// are copied, including capability metadata and per-region costs.
func cloneModelEntry(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneCatalogValue(v)
	}
	return out
}
func cloneCatalogValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneModelEntry(x)
	case map[string]float64:
		out := make(map[string]float64, len(x))
		for k, v := range x {
			out[k] = v
		}
		return out
	case []string:
		return append([]string(nil), x...)
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = cloneCatalogValue(v)
		}
		return out
	default:
		return v
	}
}

func MediaKind(m map[string]any) string {
	tags, _ := m["tags"].([]any)
	for _, value := range tags {
		switch value {
		case "text-to-video", "image-to-video":
			return "video"
		case "text-to-image", "image-to-image":
			return "image"
		}
	}
	return ""
}

func (r *Registry) AccountMedia(uid, model string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.mediaAccounts[uid][model]; m != nil {
		return cloneModelEntry(m)
	}
	return nil
}
