package qoder

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"strings"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/qoder/account"
	"work2api/internal/qoder/bridge"
)

type accountModelSnapshot struct {
	models     map[string]bool
	names      map[string][]string
	generation uint64
	catalog    []provider.CatalogModel
	accountID  string
	expires    time.Time
}
type servingAccount struct {
	account *account.Account
	secret  string
	bridge  *bridge.Bridge
}

// A request/permission/content error cannot be repaired by consuming another
// account. Local DNS and client cancellation must not cool healthy accounts.
func canFailover(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return false
	}
	var upstream *bridge.UpstreamError
	if errors.As(err, &upstream) {
		if upstream.ErrType == bridge.ErrTypeQuota || upstream.ErrType == bridge.ErrTypeQueueStalled || upstream.ErrType == bridge.ErrTypeQueueTimeout {
			return true
		}
		if upstream.ErrType == "upstream_queued" || upstream.ErrType == "resource_limit" || upstream.ErrType == bridge.ErrTypeWorkspaceQuota || upstream.ErrType == bridge.ErrTypeDailyAllowance {
			return false
		}
		if upstream.ErrType == bridge.ErrTypeContentFilter || bridge.IsContentPolicy(upstream.Detail) {
			return false
		}
		return upstream.Status == 429 || bridge.IsTransientUpstream(upstream.Status, upstream.Detail)
	}
	return bridge.IsTransientTransport(err)
}

type accountAffinity struct {
	id                  string
	preferred, identity [32]byte
	expires             time.Time
}

func requestAffinityKey(req provider.ServeRequest) ([32]byte, bool) {
	session := provider.ExplicitSessionID(req.Headers, req.Payload)
	if session == "" {
		return [32]byte{}, false
	}
	caller := req.Caller
	if caller.AppName == "" {
		caller.AppName = req.AppName
	}
	return sha256.Sum256([]byte(provider.ScopedSessionID(caller, req.Headers, runtimeName, str(req.Payload["model"]), session))), true
}
func (r *Runtime) rememberAffinity(key [32]byte, enabled bool, preferred [32]byte, acct *account.Account, secret string) {
	if !enabled {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accountAffinities == nil {
		r.accountAffinities = make(map[[32]byte]accountAffinity)
	}
	now := time.Now()
	for id, value := range r.accountAffinities {
		if !value.expires.After(now) {
			delete(r.accountAffinities, id)
		}
	}
	if _, exists := r.accountAffinities[key]; !exists && len(r.accountAffinities) >= 256 {
		var oldest [32]byte
		var expires time.Time
		for id, value := range r.accountAffinities {
			if expires.IsZero() || value.expires.Before(expires) {
				oldest, expires = id, value.expires
			}
		}
		delete(r.accountAffinities, oldest)
	}
	r.accountAffinities[key] = accountAffinity{acct.ID, preferred, modelCatalogKey(acct, secret), now.Add(30 * time.Minute)}
}
func (r *Runtime) affinityAccount(key [32]byte, enabled bool, preferred [32]byte) (*account.Account, string) {
	if !enabled {
		return nil, ""
	}
	r.mu.Lock()
	entry := r.accountAffinities[key]
	r.mu.Unlock()
	if entry.preferred != preferred || !entry.expires.After(time.Now()) || account.IsGatewayHidden(entry.id) {
		return nil, ""
	}
	if strings.HasPrefix(entry.id, "qoder-local-") {
		for _, local := range r.detectLocal() {
			acct := &account.Account{ID: "qoder-local-" + local.Region, Region: account.NormalizeRegion(local.Region)}
			if acct.ID == entry.id && modelCatalogKey(acct, local.DeviceToken) == entry.identity {
				return acct, local.DeviceToken
			}
		}
		return nil, ""
	}
	acct, e := account.Get(entry.id)
	secret, se := account.GetSecret(entry.id)
	if e != nil || se != nil || acct == nil || modelCatalogKey(acct, secret) != entry.identity {
		return nil, ""
	}
	return acct, secret
}

func (r *Runtime) coolAccount(acct *account.Account, secret string, cause error) {
	duration := 15 * time.Second
	var upstream *bridge.UpstreamError
	if errors.As(cause, &upstream) && (upstream.ErrType == bridge.ErrTypeQueueStalled || upstream.ErrType == bridge.ErrTypeQueueTimeout) {
		return
	}
	if errors.As(cause, &upstream) && bridge.ErrorStatus(upstream) == 429 {
		duration = time.Minute
		if upstream.RetryAfter > 0 {
			duration = upstream.RetryAfter
		}
	}
	key := modelCatalogKey(acct, secret)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accountCooldowns == nil {
		r.accountCooldowns = make(map[[32]byte]time.Time)
	}
	now := time.Now()
	for id, until := range r.accountCooldowns {
		if !until.After(now) {
			delete(r.accountCooldowns, id)
		}
	}
	until := now.Add(duration)
	if until.After(r.accountCooldowns[key]) {
		r.accountCooldowns[key] = until
	}
}

// Failover never changes the active flag or region, and only selects a model
// explicitly advertised by the candidate account. Unknown catalogs are skipped.
func (r *Runtime) nextAccountBridge(ctx context.Context, region account.Region, model string, tried map[string]bool, requested ...string) (*servingAccount, error) {
	permissionModel := runtimePrefix + model
	if len(requested) > 0 {
		permissionModel = requested[0]
	}
	accounts, err := account.List()
	if err != nil {
		return nil, err
	}
	for _, local := range r.detectLocal() {
		accounts = append(accounts, account.Account{ID: "qoder-local-" + local.Region, Region: account.NormalizeRegion(local.Region)})
	}
	for i := range accounts {
		acct := &accounts[i]
		if len(tried) >= 3 {
			break
		}
		if tried[acct.ID] || account.NormalizeRegion(string(acct.Region)) != account.NormalizeRegion(string(region)) || account.IsGatewayHidden(acct.ID) {
			continue
		}
		if accountAllowed(ctx, acct.ID, permissionModel) != nil {
			continue
		}
		secret, e := account.GetSecret(acct.ID)
		if e != nil || secret == "" {
			for _, local := range r.detectLocal() {
				if acct.ID == "qoder-local-"+local.Region {
					secret = local.DeviceToken
					break
				}
			}
		}
		if secret == "" {
			continue
		}
		key := modelCatalogKey(acct, secret)
		r.mu.Lock()
		cool := time.Now().Before(r.accountCooldowns[key])
		snapshot := r.accountModels[key]
		current := snapshot.generation == r.bridgeGeneration[acct.ID]
		r.mu.Unlock()
		if cool {
			continue
		}
		tried[acct.ID] = true
		probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		var probeErr error
		if !current || !snapshot.expires.After(time.Now()) {
			probeErr = r.refreshAccountCatalog(probeCtx, acct, secret, key, false)
			if probeErr == nil {
				r.mu.Lock()
				snapshot = r.accountModels[key]
				r.mu.Unlock()
			}
		}
		var b *bridge.Bridge
		if probeErr == nil && snapshot.models[model] {
			b, probeErr = r.bridgeFor(probeCtx, acct, secret)
		}
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if probeErr != nil || b == nil || account.IsGatewayHidden(acct.ID) {
			continue
		}
		// Re-read native identity after network waits: deletion/reimport must
		// not revive a previously captured credential through failover.
		if !strings.HasPrefix(acct.ID, "qoder-local-") {
			current, e := account.Get(acct.ID)
			currentSecret, se := account.GetSecret(acct.ID)
			if e != nil || se != nil || current == nil || modelCatalogKey(current, currentSecret) != key {
				continue
			}
		}
		if err := accountAllowed(ctx, acct.ID, permissionModel); err != nil {
			return nil, err
		}
		return &servingAccount{acct, secret, b}, nil
	}
	return nil, nil
}
