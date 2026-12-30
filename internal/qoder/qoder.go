// Package qoder is a faithful in-process port of the standalone qoder2api Go
// gateway, exposed as a provider.Runtime for the work2api unified server.
//
// The cosy crypto (internal/qoder/cosy) is copied verbatim from upstream and the
// protocol bridge (internal/qoder/bridge) keeps the OpenAI-Chat / Anthropic-
// Messages / Codex-Responses <-> qoder-SSE conversion identical. Accounts are
// loaded from the qoder2api data dir (QODER2API_HOME, default ~/.qoder2api) so a
// user already running qoder2api needs no re-import.
package qoder

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"work2api/internal/tokenusage"

	_ "embed"

	"work2api/internal/core/provider"
	"work2api/internal/qoder/account"
	"work2api/internal/qoder/bridge"
	"work2api/internal/qoder/cosy"
	"work2api/internal/qoder/localcred"
	"work2api/internal/qoder/logger"
)

//go:embed baseprompt.json
var basePromptJSON []byte

const (
	runtimeName   = "qoder"
	runtimePrefix = "qoder/"
)

// fallbackModelKeys is a conservative, unverified catalog used until discovery
// succeeds. Actual account entitlements always come from the signed model list.
var fallbackModelKeys = []string{
	"qmodel_38max", "qfmodel",
}

const fallbackContextWindow = 180000

// Runtime implements provider.Runtime for the qoder upstream. Bridges are
// expensive to build (session bootstrap + jobToken exchange), so one is cached
// per account id.
type Runtime struct {
	modelRefresh         map[[32]byte]*modelCatalogFlight
	checkinFlight        *checkinFlight
	maintenanceMu        sync.Mutex
	autoWindow           string
	autoCheckins         map[string]autoCheckinState
	autoRetry            time.Time
	lastQuotaMaintenance time.Time
	lastTokenMaintenance time.Time
	mu                   sync.Mutex
	bridges              map[string]*bridge.Bridge
	bridgeKeys           map[string][32]byte
	bridgeGeneration     map[string]uint64
	bridgeInflight       map[string]*bridgeInitialization
	modelCache           []provider.CatalogModel
	modelCacheKey        [32]byte
	modelCacheLoaded     bool
	modelCacheStale      bool
	accountCooldowns     map[[32]byte]time.Time
	accountModels        map[[32]byte]accountModelSnapshot
	accountAffinities    map[[32]byte]accountAffinity
	saltSet              bool

	localOnce  sync.Once
	localCreds []localcred.Credential

	oauthMu     sync.Mutex
	oauthStates map[string]*oauthState

	quotaMu       sync.Mutex
	quotaFlights  map[string]*quotaFlight
	quotaCache    map[string]quotaEntry
	quotaInflight map[string]bool
}

type bridgeInitialization struct {
	done   chan struct{}
	key    [32]byte
	bridge *bridge.Bridge
	err    error
}

// quotaEntry caches a per-account quota snapshot with a fetch timestamp so the
// admin views can show 额度 without a live upstream call on every page load.
type quotaEntry struct {
	remaining float64
	total     float64
	unit      string
	mixed     bool
	plan      string
	exceeded  bool
	expiresAt int64
	resetAt   int64
	// packages 活动赠送的专属资源包明细（与 workbuddy credit_packages 同构，
	// WebUI 账号表可直接复用积分构成弹层）。
	packages []map[string]any
	ts       time.Time
	identity [32]byte
	attempt  time.Time
	failed   bool
}

type checkinFlight struct {
	done    chan struct{}
	result  map[string]any
	err     error
	partial bool
}

// New constructs the qoder runtime. It applies the qoder2api install salt so
// device fingerprints match the account's existing qoder2api deployment. When
// the qoder2api data dir does not exist (user does not use qoder) it stays
// dormant and creates nothing on disk — the salt/settings are only touched once
// a real account is present.
//
// logLevel is the gateway-wide LOG_LEVEL ("debug"/"info"/"error"); when non-empty
// it drives the qoder logger and takes precedence over the qoder store's own
// setting, so a single LOG_LEVEL in .env controls console verbosity everywhere.
func New(logLevel string) *Runtime {
	if dataDirExists() {
		if salt, err := account.EnsureMachineSalt(); err == nil {
			cosy.SetInstallSalt(salt)
		} else {
			logger.Error("qoder: ensure machine salt: %T", err)
		}
		if st, err := account.LoadSettings(); err == nil && st != nil {
			logger.SetLevel(st.LogLevel)
		}
	}
	// Gateway LOG_LEVEL wins over the qoder store fallback set above.
	logger.SetLevel(strings.ToLower(strings.TrimSpace(logLevel)))
	return &Runtime{
		bridges:          map[string]*bridge.Bridge{},
		bridgeKeys:       map[string][32]byte{},
		bridgeGeneration: map[string]uint64{},
		bridgeInflight:   map[string]*bridgeInitialization{},
		oauthStates:      map[string]*oauthState{},
		quotaCache:       map[string]quotaEntry{},
		quotaInflight:    map[string]bool{},
	}
}

// dataDirExists reports whether the qoder2api data dir is present WITHOUT
// creating it (account.List/EnsureMachineSalt would MkdirAll otherwise, which
// would litter ~/.qoder2api on every work2api startup for non-qoder users).
func dataDirExists() bool {
	info, err := os.Stat(account.DataRoot())
	return err == nil && info.IsDir()
}

func (r *Runtime) Name() string   { return runtimeName }
func (r *Runtime) Prefix() string { return runtimePrefix }

// detectLocal probes the local Qoder desktop safeStorage vault once and caches
// the result. This lets a user with Qoder installed use the gateway without a
// manual OAuth: the desktop device token (dt-/drt-) is DPAPI-recoverable.
func (r *Runtime) detectLocal() []localcred.Credential {
	r.localOnce.Do(func() {
		creds, err := localcred.Detect()
		if err != nil {
			logger.Info("qoder: 本地凭据探测未命中: %T", err)
			return
		}
		r.localCreds = creds
		if len(creds) > 0 {
			logger.Info("qoder: 探测到 %d 个本地 Qoder 桌面凭据", len(creds))
		}
	})
	var visible []localcred.Credential
	for _, c := range r.localCreds {
		if !account.IsGatewayHidden("qoder-local-" + c.Region) {
			visible = append(visible, c)
		}
	}
	return visible
}

// Ready reports whether at least one usable credential exists: a native
// ~/.qoder2api account with a secret, or a recoverable local Qoder desktop login.
func (r *Runtime) Ready() bool {
	if dataDirExists() {
		if accounts, err := account.List(); err == nil {
			for i := range accounts {
				if !account.IsGatewayHidden(accounts[i].ID) && account.HasSecret(accounts[i].ID) {
					return true
				}
			}
		}
	}
	return len(r.detectLocal()) > 0
}

// pickAccount returns the account to serve plus its secret. It prefers a native
// ~/.qoder2api account (active first, else first with a secret), then falls back
// to a recovered local Qoder desktop credential.
func (r *Runtime) pickAccount() (*account.Account, string, error) {
	if dataDirExists() {
		if acct, _ := account.GetActive(); acct != nil && !account.IsGatewayHidden(acct.ID) && account.HasSecret(acct.ID) {
			if sec, err := account.GetSecret(acct.ID); err == nil {
				return acct, sec, nil
			}
		}
		if accounts, err := account.List(); err == nil {
			for i := range accounts {
				if !account.IsGatewayHidden(accounts[i].ID) && account.HasSecret(accounts[i].ID) {
					if sec, err := account.GetSecret(accounts[i].ID); err == nil {
						return &accounts[i], sec, nil
					}
				}
			}
		}
	}
	if creds := r.detectLocal(); len(creds) > 0 {
		c := creds[0]
		acct := &account.Account{
			ID:     "qoder-local-" + c.Region,
			Name:   "本地 Qoder（" + c.Region + "）",
			Region: account.NormalizeRegion(c.Region),
		}
		return acct, c.DeviceToken, nil
	}
	return nil, "", fmt.Errorf("无可用 qoder 凭据（~/.qoder2api 无账号，且未探测到本地 Qoder 桌面登录）")
}

// bridgeFor builds (or returns the cached) bridge for an account. The base
// prompt template is rendered per-bridge exactly like qoder2api's
// startBridgeWithAccount (fresh UUIDs + timestamp spliced into the template).
func (r *Runtime) bridgeFor(ctx context.Context, acct *account.Account, secret string) (*bridge.Bridge, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	key := sha256.Sum256([]byte(string(acct.Region) + "\x00" + secret))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		// Ensure the install salt is applied before any fingerprint is derived. Done
		// lazily (not in New) so a data dir created after startup is still honored.
		if !r.saltSet {
			if salt, err := account.EnsureMachineSalt(); err == nil {
				cosy.SetInstallSalt(salt)
			}
			r.saltSet = true
		}
		if b, ok := r.bridges[acct.ID]; ok && b != nil {
			if r.bridgeKeys[acct.ID] == key {
				r.mu.Unlock()
				return b, nil
			}
		}
		if secret == "" {
			r.mu.Unlock()
			return nil, fmt.Errorf("empty qoder secret for %s", acct.ID)
		}
		if pending, ok := r.bridgeInflight[acct.ID]; ok {
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-pending.done:
				if pending.key == key {
					return pending.bridge, pending.err
				}
				continue
			}
		}
		pending := &bridgeInitialization{done: make(chan struct{}), key: key}
		r.bridgeInflight[acct.ID] = pending
		generation := r.bridgeGeneration[acct.ID]
		r.mu.Unlock()
		tmpl := string(basePromptJSON)
		for _, ukey := range []string{"{UUID1}", "{UUID2}", "{UUID3}", "{UUID4}", "{UUID5}"} {
			tmpl = strings.ReplaceAll(tmpl, ukey, cosy.NewUUID())
		}
		tmpl = strings.ReplaceAll(tmpl, "{TIME1}", fmt.Sprintf("%d", cosy.UnixMs()))
		var templateBase map[string]interface{}
		_ = json.Unmarshal([]byte(tmpl), &templateBase)

		b, err := bridge.NewBridgeContext(ctx, secret, acct.Region, templateBase, acct.CheckinFingerprint)
		if acct.AuthMode == "oauth" && !strings.HasPrefix(acct.ID, "qoder-local-") && qoderRenewalRefused(err) {
			if renewed := newQoderSecret(ctx, acct.ID, secret); renewed != "" {
				secret = renewed
				key = sha256.Sum256([]byte(string(acct.Region) + "\x00" + secret))
				b, err = bridge.NewBridgeContext(ctx, secret, acct.Region, templateBase, acct.CheckinFingerprint)
			}
		}
		// Re-read native credentials before publishing; external imports may change
		// the secret while the network initialization is in progress.
		if err == nil && !strings.HasPrefix(acct.ID, "qoder-local-") {
			current, readErr := account.GetSecret(acct.ID)
			if readErr != nil || current != secret {
				err = fmt.Errorf("qoder credentials changed during initialization")
			}
		}
		r.mu.Lock()
		if r.bridgeGeneration[acct.ID] != generation || account.IsGatewayHidden(acct.ID) {
			err = fmt.Errorf("qoder account removed or changed during initialization")
		}
		if err == nil {
			r.bridges[acct.ID] = b
			r.bridgeKeys[acct.ID] = key
		}
		delete(r.bridgeInflight, acct.ID)
		pending.bridge = b
		if err != nil {
			pending.bridge = nil
			pending.err = fmt.Errorf("create bridge: %w", err)
		}
		close(pending.done)
		r.mu.Unlock()
		if err != nil {
			return nil, fmt.Errorf("create bridge: %w", err)
		}
		return b, nil
	}
}

// Models returns the active account's cached catalog without network I/O.
// Until discovery succeeds, it exposes a clearly marked conservative fallback.
func (r *Runtime) Models(context.Context) []provider.CatalogModel {
	return r.catalogModels(nil, nil)
}

func (r *Runtime) SelectedModels(_ context.Context, requested map[string]bool) []provider.CatalogModel {
	return r.catalogModels(requested, nil)
}
func (r *Runtime) catalogModels(requested map[string]bool, byAccount map[string]map[string]provider.CatalogModel) []provider.CatalogModel {
	if !r.Ready() {
		return nil
	}
	current, secret, _ := r.pickAccount()
	accounts, _ := account.List()
	valid := map[string][32]byte{}
	for i := range accounts {
		a := &accounts[i]
		if account.IsGatewayHidden(a.ID) {
			continue
		}
		if sec, e := account.GetSecret(a.ID); e == nil && sec != "" {
			valid[a.ID] = modelCatalogKey(a, sec)
		}
	}
	for _, local := range r.detectLocal() {
		a := &account.Account{ID: "qoder-local-" + local.Region, Region: account.NormalizeRegion(local.Region)}
		valid[a.ID] = modelCatalogKey(a, local.DeviceToken)
	}
	currentKey := [32]byte{}
	if current != nil {
		currentKey = modelCatalogKey(current, secret)
		valid[current.ID] = currentKey
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []provider.CatalogModel{}
	index := map[string]int{}
	hasCatalog := false
	freeSource := func(m provider.CatalogModel) bool {
		factor, ok := m.Extra["price_factor"].(*float64)
		return ok && factor != nil && *factor == 0 && m.Extra["pricing_known"] == true
	}
	add := func(m provider.CatalogModel, id string) {
		hasCatalog = true
		if requested != nil && !requested[m.ID] {
			return
		}
		if byAccount != nil {
			if byAccount[id] == nil {
				byAccount[id] = map[string]provider.CatalogModel{}
			}
			if _, exists := byAccount[id][m.ID]; !exists {
				byAccount[id][m.ID] = m
			}
		}
		if i, ok := index[m.ID]; ok {
			if freeSource(m) {
				out[i].Extra["has_free_source"] = true
			}
			uids, _ := out[i].Extra["account_uids"].([]string)
			for _, uid := range uids {
				if uid == PortalAccountUID(id) {
					return
				}
			}
			out[i].Extra["account_uids"] = append(uids, PortalAccountUID(id))
			return
		}
		m.Extra = cloneCatalogExtra(m.Extra)
		m.Extra["account_uids"] = []string{PortalAccountUID(id)}
		m.Extra["has_free_source"] = freeSource(m)
		index[m.ID] = len(out)
		out = append(out, m)
	}
	if r.modelCacheLoaded && current != nil && r.modelCacheKey == currentKey {
		for _, m := range r.modelCache {
			if requested != nil && !requested[m.ID] {
				continue
			}
			m.Extra = cloneCatalogExtra(m.Extra)
			m.Extra["catalog_source"] = "live"
			m.Extra["catalog_stale"] = r.modelCacheStale
			add(m, current.ID)
		}
	}
	for key, snapshot := range r.accountModels {
		if v, ok := valid[snapshot.accountID]; !ok || v != key {
			continue
		}
		for _, m := range snapshot.catalog {
			add(m, snapshot.accountID)
		}
	}
	if !hasCatalog && !(r.modelCacheLoaded && current != nil && r.modelCacheKey == currentKey) {
		return r.fallbackModels()
	}
	return out
}

// RefreshModels performs network discovery only on explicit/scheduled refresh.
// Ordinary catalog and health reads use Models' cached/fallback snapshot.
func (r *Runtime) RefreshModels(ctx context.Context) error {
	if !r.Ready() {
		return fmt.Errorf("Qoder 未配置可用凭据")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	accounts, err := account.List()
	if err != nil {
		return err
	}
	localSecrets := map[string]string{}
	for _, local := range r.detectLocal() {
		a := account.Account{ID: "qoder-local-" + local.Region, Region: account.NormalizeRegion(local.Region)}
		accounts = append(accounts, a)
		localSecrets[a.ID] = local.DeviceToken
	}
	var failures []error
	for i := range accounts {
		a := &accounts[i]
		if account.IsGatewayHidden(a.ID) {
			continue
		}
		secret := localSecrets[a.ID]
		if secret == "" && !strings.HasPrefix(a.ID, "qoder-local-") {
			secret, _ = account.GetSecret(a.ID)
		}
		if secret == "" {
			continue
		}
		key := modelCatalogKey(a, secret)
		if e := r.refreshAccountCatalog(ctx, a, secret, key, true); e != nil {
			failures = append(failures, e)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.Join(failures...)
}

type modelCatalogFlight struct {
	done chan struct{}
	err  error
}

func (r *Runtime) refreshAccountCatalog(ctx context.Context, acct *account.Account, secret string, key [32]byte, force bool) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	if flight := r.modelRefresh[key]; flight != nil {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-flight.done:
			return flight.err
		}
	}
	if snapshot := r.accountModels[key]; !force && snapshot.generation == r.bridgeGeneration[snapshot.accountID] && snapshot.expires.After(time.Now()) {
		r.mu.Unlock()
		return nil
	}
	if acct == nil {
		r.mu.Unlock()
		return errors.New("刷新 Qoder 模型目录需要有效账号")
	}
	if r.modelRefresh == nil {
		r.modelRefresh = make(map[[32]byte]*modelCatalogFlight)
	}
	flight := &modelCatalogFlight{done: make(chan struct{})}
	r.modelRefresh[key] = flight
	r.mu.Unlock()

	finished := false
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		flight.err = err
		if !finished {
			flight.err = errors.New("Qoder 模型目录刷新未完成")
		}
		delete(r.modelRefresh, key)
		close(flight.done)
	}()
	err = r.refreshAccountModels(ctx, acct, secret, key)
	finished = true
	return err
}

func (r *Runtime) refreshAccountModels(ctx context.Context, acct *account.Account, secret string, key [32]byte) error {
	r.mu.Lock()
	generation := r.bridgeGeneration[acct.ID]
	r.mu.Unlock()
	b, err := r.bridgeFor(ctx, acct, secret)
	if err != nil {
		r.markCatalogStale(key)
		logger.Error("qoder: models bridge build failed: %T", err)
		return err
	}
	models, err := b.ListAvailableModelsContext(ctx)
	if err != nil {
		r.markCatalogStale(key)
		logger.Error("qoder: ListAvailableModels failed (%T), retaining last snapshot", err)
		return fmt.Errorf("qoder model discovery failed: %v", err)
	}
	out := make([]provider.CatalogModel, 0, len(models))
	available := make(map[string]bool, len(models))
	for _, m := range models {
		if !m.Enable {
			continue
		}
		available[m.Key] = true
		ctxWin := m.ContextWindow
		if ctxWin == 0 {
			ctxWin = m.MaxInputTokens
		}
		if ctxWin == 0 {
			ctxWin = fallbackContextWindow
		}
		entry := provider.CatalogModel{
			ID:         runtimePrefix + m.Key,
			Name:       m.DisplayName,
			Vision:     m.IsVL,
			Modalities: modelModalities(m.IsVL),
			MaxOutput:  m.MaxOutputTokens,
			Context:    ctxWin,
			Extra: map[string]any{
				"enable":           m.Enable,
				"is_default":       m.IsDefault,
				"is_reasoning":     m.IsReasoning,
				"price_factor":     m.PriceFactor,
				"context_tiers":    m.ContextTiers,
				"pricing_source":   "upstream_catalog",
				"pricing_unit":     "relative_multiplier",
				"pricing_known":    m.PriceFactor != nil,
				"max_input_tokens": m.MaxInputTokens,
				// 统一目录暴露标准模态字段：WebUI 的 ModelCard 按
				// modality/vision/supports_image 判定多模态标签，缺省即显示"文本"。
				"modality":       modalityOf(m.IsVL),
				"supportsImages": m.IsVL,
			},
		}
		if reasoning := m.ReasoningMetadata(); reasoning != nil {
			entry.Extra["reasoning"] = reasoning
		}
		out = append(out, entry)
	}
	current, currentSecret := r.checkCredential(acct.ID)
	if current == nil || modelCatalogKey(current, currentSecret) != key {
		return errors.New("Qoder 账号凭据已变更")
	}
	active, activeSecret, _ := r.pickAccount()
	updateActive := active != nil && modelCatalogKey(active, activeSecret) == key
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bridgeGeneration[acct.ID] != generation {
		return errors.New("Qoder 账号凭据已变更")
	}
	if r.accountModels == nil {
		r.accountModels = map[[32]byte]accountModelSnapshot{}
	}
	now := time.Now()
	for id, snapshot := range r.accountModels {
		if id != key && snapshot.accountID == acct.ID {
			delete(r.accountModels, id)
		}
	}
	r.accountModels[key] = accountModelSnapshot{models: available, names: catalogNames(out), generation: generation, catalog: out, accountID: acct.ID, expires: now.Add(5 * time.Minute)}
	if updateActive {
		r.modelCache = out
		r.modelCacheKey = key
		r.modelCacheLoaded = true
		r.modelCacheStale = false
	}
	return nil
}

func modelCatalogKey(acct *account.Account, secret string) [32]byte {
	fp, _ := json.Marshal(acct.CheckinFingerprint)
	return sha256.Sum256([]byte(acct.ID + "\x00" + string(acct.Region) + "\x00" + secret + "\x00" + string(fp)))
}

func catalogNames(models []provider.CatalogModel) map[string][]string {
	names := make(map[string][]string, len(models))
	for _, m := range models {
		if name := bridge.DisplayNameKey(m.Name); name != "" {
			names[name] = append(names[name], strings.TrimPrefix(m.ID, runtimePrefix))
		}
	}
	return names
}

func qoderAgent(proto provider.Protocol, model string) string {
	switch proto {
	case provider.ProtocolAnthropic:
		return "claude"
	case provider.ProtocolResponses:
		return "codex"
	}
	return bridge.InferAgent(model)
}

func (r *Runtime) ResolveCatalogName(proto provider.Protocol, model string, visible func(string, string) bool) (string, bool, error) {
	bare := strings.TrimPrefix(model, runtimePrefix)
	if bare == "" {
		return model, false, nil
	}
	if configured := bridge.ConfiguredModel(qoderAgent(proto, bare), bare); configured != "" {
		return runtimePrefix + configured, true, nil
	}
	key, name := strings.ToLower(bare), bridge.DisplayNameKey(bare)
	var target string
	step5Replacement := false
	ambiguous, haveLowerKey := false, false
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, snap := range r.accountModels {
		if snap.generation != r.bridgeGeneration[snap.accountID] {
			continue
		}
		legacyVisible := key != "hmodel" || visible == nil || visible(runtimePrefix+key, PortalAccountUID(snap.accountID))
		if snap.models[bare] && legacyVisible {
			return runtimePrefix + bare, true, nil
		}
		haveLowerKey = haveLowerKey || snap.models[key] && legacyVisible
		if key == "hmodel" && slices.Contains(snap.names["step5"], "jmodel") && (visible == nil || visible(runtimePrefix+"jmodel", PortalAccountUID(snap.accountID))) {
			step5Replacement = true
		}
		for _, matched := range snap.names[name] {
			if visible != nil && !visible(runtimePrefix+matched, PortalAccountUID(snap.accountID)) {
				continue
			}
			if target != "" && target != matched {
				ambiguous = true
			} else {
				target = matched
			}
		}
	}
	if haveLowerKey {
		return runtimePrefix + key, true, nil
	}
	if ambiguous {
		return model, false, errors.New("Qoder 模型显示名不唯一，请使用 /v1/models 中的模型 ID")
	}
	if target != "" {
		return runtimePrefix + target, true, nil
	}
	if step5Replacement {
		return runtimePrefix + "jmodel", true, nil
	}
	if target := bridge.BuiltinModelAlias(bare); target != "" {
		return runtimePrefix + target, true, nil
	}
	return runtimePrefix + key, false, nil
}

func (r *Runtime) markCatalogStale(key [32]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.modelCacheKey == key {
		r.modelCacheStale = true
	}
}

func cloneCatalogExtra(extra map[string]any) map[string]any {
	out := make(map[string]any, len(extra)+2)
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// modalityOf / modelModalities 把上游 is_vl 布尔翻译成统一目录的标准模态字段，
// 语义与 workbuddy 目录（models.go extractCaps/withStandardFields）一致：
// multimodal = 文本 + 图片输入，输出恒为文本。
func modalityOf(isVL bool) string {
	if isVL {
		return "multimodal"
	}
	return "text"
}

func modelModalities(isVL bool) []string {
	if isVL {
		return []string{"text", "image"}
	}
	return []string{"text"}
}

func (r *Runtime) fallbackModels() []provider.CatalogModel {
	out := make([]provider.CatalogModel, 0, len(fallbackModelKeys))
	for _, key := range fallbackModelKeys {
		out = append(out, provider.CatalogModel{
			ID:      runtimePrefix + key,
			Name:    key,
			Context: fallbackContextWindow,
			Extra:   map[string]any{"catalog_source": "fallback", "catalog_stale": true},
		})
	}
	return out
}

// Serve handles one inference request end-to-end, writing the client response
// to req.Writer via the ported bridge handlers.
func (r *Runtime) Serve(ctx context.Context, req provider.ServeRequest) (provider.UsageReport, error) {
	report := provider.UsageReport{Status: "ok"}
	requestedModel := str(req.Payload["model"])
	model := strings.TrimPrefix(requestedModel, runtimePrefix)
	if !req.CatalogModelResolved {
		model = bridge.MapModel(qoderAgent(req.Protocol, model), model)
	}
	permissionModel := runtimePrefix + model
	ctx = bridge.WithResolvedModel(ctx, model)

	acct, secret, err := r.pickServingAccount(ctx, permissionModel)
	if err != nil {
		writeServeError(req, err)
		report.Status = "error"
		report.Error = err.Error()
		return report, err
	}
	preferredKey := modelCatalogKey(acct, secret)
	affinityKey, hasAffinity := requestAffinityKey(req)
	if sticky, stickySecret := r.affinityAccount(affinityKey, hasAffinity, preferredKey); sticky != nil && accountAllowed(ctx, sticky.ID, permissionModel) == nil {
		acct, secret = sticky, stickySecret
	}
	selected := acct
	selectedSecret := secret
	tried := map[string]bool{acct.ID: true}
	r.mu.Lock()
	selectedKey := modelCatalogKey(acct, secret)
	coolUntil := r.accountCooldowns[selectedKey]
	snapshot, listed := r.accountModels[selectedKey]
	missing := req.CatalogModelResolved && listed && snapshot.generation == r.bridgeGeneration[acct.ID] && snapshot.expires.After(time.Now()) && !snapshot.models[model]
	cooling := time.Now().Before(coolUntil)
	r.mu.Unlock()
	if cooling || missing {
		candidate, e := r.nextAccountBridge(ctx, acct.Region, model, tried, permissionModel)
		if candidate == nil {
			if e == nil {
				e = fmt.Errorf("Qoder 账号暂时不可用，请稍后重试")
				if missing && !cooling {
					e = provider.NewAPIError(503, "当前账号目录没有该 Qoder 模型", "model_unavailable")
				}
				if cooling && req.Writer != nil {
					req.Writer.Header().Set("Retry-After", fmt.Sprintf("%d", max(1, int(time.Until(coolUntil).Seconds()+0.999))))
				}
			}
			writeServeError(req, e)
			return provider.UsageReport{Status: "error", Error: e.Error()}, e
		}
		acct, secret = candidate.account, candidate.secret
		selected, selectedSecret = acct, secret
	}
	report.AccountUID = acct.ID
	r.rememberAffinity(affinityKey, hasAffinity, preferredKey, acct, secret)
	next := func(ctx context.Context, model string, previous error) (*bridge.Bridge, error) {
		if !canFailover(previous) {
			return nil, nil
		}
		r.coolAccount(selected, selectedSecret, previous)
		if len(tried) >= 3 {
			return nil, nil
		}
		candidate, err := r.nextAccountBridge(ctx, acct.Region, model, tried, permissionModel)
		if candidate == nil {
			return nil, err
		}
		selected, selectedSecret = candidate.account, candidate.secret
		report.AccountUID = selected.ID
		r.rememberAffinity(affinityKey, hasAffinity, preferredKey, selected, selectedSecret)
		return candidate.bridge, nil
	}
	ctx = bridge.WithAccountFallback(ctx, next)
	ctx = bridge.WithQueueDispatchCheck(ctx, func(ctx context.Context) error { return accountAllowed(ctx, selected.ID, permissionModel) })

	if err := accountAllowed(ctx, acct.ID, permissionModel); err != nil {
		writeServeError(req, err)
		return provider.UsageReport{Status: "error", Error: err.Error()}, err
	}
	if !strings.HasPrefix(acct.ID, "qoder-local-") {
		account.FlushPendingRenewal(acct.ID)
	}
	b, err := r.bridgeFor(ctx, acct, secret)
	if err != nil && ctx.Err() == nil {
		candidate, candidateErr := next(ctx, model, err)
		if candidateErr != nil {
			err = candidateErr
		} else if candidate != nil {
			b, err = candidate, nil
		}
	}
	if err != nil {
		writeServeError(req, err)
		report.Status = "error"
		report.Error = err.Error()
		return report, err
	}

	// Strip the "qoder/" namespace so the bridge sees the bare upstream key.
	if m, ok := req.Payload["model"].(string); ok {
		req.Payload["model"] = strings.TrimPrefix(m, runtimePrefix)
	}

	if err := accountAllowed(ctx, selected.ID, permissionModel); err != nil {
		writeServeError(req, err)
		return provider.UsageReport{Status: "error", Error: err.Error()}, err
	}
	ctx, queueSnapshot := bridge.WithQueueDiagnostics(ctx)
	var res bridge.ServeResult
	switch req.Protocol {
	case provider.ProtocolChat:
		res, err = b.ServeChat(ctx, req.Writer, req.Payload)
	case provider.ProtocolAnthropic:
		res, err = b.ServeClaude(ctx, req.Writer, req.Payload)
	case provider.ProtocolResponses:
		res, err = b.ServeCodex(ctx, req.Writer, req.Payload)
	default:
		err = fmt.Errorf("unsupported protocol %q", req.Protocol)
		writeServeError(req, err)
	}

	report.Queue = queueSnapshot()
	report.InputTokens = res.InputTokens
	counts := tokenusage.Read(res.Usage)
	report.InvalidTokens = counts.Invalid
	report.TokensKnown = new(res.UsageKnown && !counts.Invalid)
	report.OutputTokens = res.OutputTokens
	report.NoRouteReplay = report.NoRouteReplay || tokenusage.HasPositiveTotal(res.Usage)
	report.FinishReason = res.FinishReason
	report.Output = res.Output
	report.Reasoning = res.Reasoning
	report.CachedTokens, _ = tokenusage.ValidCacheForInput(res.Usage, counts.Input)
	report.ReasoningTokens = tokenusage.Reasoning(res.Usage)
	report.CacheCreationTokens = tokenusage.Created(res.Usage)
	report.Credits = billedCredits(res.Usage)
	if res.FinishReason == "length" || res.FinishReason == "content_filter" {
		report.Status = "incomplete"
	}
	if err != nil {
		if ctx.Err() == nil && canFailover(err) {
			r.coolAccount(selected, selectedSecret, err)
		}
		report.Status = "error"
		report.Error = err.Error()
		return report, err
	}
	return report, nil
}

func billedCredits(usage map[string]any) *float64 {
	if usage["billable"] == false {
		return new(float64)
	}
	for _, key := range []string{"credit", "credits"} {
		if value, ok := usage[key].(float64); ok && value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0) {
			return &value
		}
	}
	return nil
}

// writeServeError emits a minimal OpenAI-style JSON error when the request
// cannot even reach the bridge handlers (which otherwise write their own errors).
func writeServeError(req provider.ServeRequest, err error) {
	if req.Writer == nil {
		return
	}
	req.Writer.Header().Set("Content-Type", "application/json")
	var api *provider.APIError
	if errors.As(err, &api) {
		req.Writer.WriteHeader(api.Status)
		_ = json.NewEncoder(req.Writer).Encode(api.Body)
		return
	}
	req.Writer.WriteHeader(http.StatusServiceUnavailable)
	body, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{"message": err.Error(), "type": "qoder_error"},
	})
	_, _ = req.Writer.Write(body)
}

var _ provider.Runtime = (*Runtime)(nil)

func (r *Runtime) StateSources() []provider.StateSource {
	return []provider.StateSource{{Path: account.DataRoot()}}
}

func LockPaths() []string { return []string{filepath.Join(account.DataRoot(), ".instance.lock")} }
