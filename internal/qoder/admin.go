package qoder

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/qoder/account"
	"work2api/internal/qoder/checkin"
)

// Optional admin capabilities: qoder exposes account/model management, checkin,
// quota and per-account actions. These are read/actioned through the generic
// /admin/providers/qoder endpoints so the WebUI treats every provider uniformly.
var (
	_ provider.AdminRuntime     = (*Runtime)(nil)
	_ provider.Checkiner        = (*Runtime)(nil)
	_ provider.CreditRefresher  = (*Runtime)(nil)
	_ provider.AccountManager   = (*Runtime)(nil)
	_ provider.CheckinHistorian = (*Runtime)(nil)
)

func (r *Runtime) CheckinHistory(ctx context.Context, days int) (provider.CheckinCalendar, error) {
	history, today, window, err := checkin.Calendar(days)
	return provider.CheckinCalendar{History: history, Today: today, WindowDate: window, Timezone: "Asia/Shanghai"}, err
}

const quotaTTL = 30 * time.Second

type quotaFlight struct {
	done     chan struct{}
	identity [32]byte
	quota    *account.QuotaInfo
	err      error
}

// All manual, periodic and on-demand quota reads share the same in-flight
// request only when account credentials and region still match.
func (r *Runtime) queryQuota(ctx context.Context, id, region, token string) (*account.QuotaInfo, error) {
	identity := sha256.Sum256([]byte(region + "\x00" + token))
	r.quotaMu.Lock()
	if flight := r.quotaFlights[id]; flight != nil && flight.identity == identity {
		r.quotaMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			return flight.quota, flight.err
		}
	}
	if r.quotaFlights == nil {
		r.quotaFlights = map[string]*quotaFlight{}
	}
	flight := &quotaFlight{done: make(chan struct{}), identity: identity}
	r.quotaFlights[id] = flight
	r.quotaMu.Unlock()
	flight.quota, flight.err = account.FetchQuotaContext(ctx, token, account.NormalizeRegion(region))
	r.quotaMu.Lock()
	if r.quotaFlights[id] == flight {
		delete(r.quotaFlights, id)
	}
	close(flight.done)
	r.quotaMu.Unlock()
	return flight.quota, flight.err
}

// AdminData reports qoder's accounts (native ~/.qoder2api + locally-detected
// desktop credentials), models and a status summary for the WebUI. Each account
// row is enriched to mirror the workbuddy account table: quota (额度), checkin
// state (今日签到 / 连续), active/health status and source — everything qoder can
// actually provide. Quota is served from a short TTL cache and refreshed in the
// background on a miss, so page loads never block on the upstream billing call.
func (r *Runtime) AdminData(ctx context.Context) provider.AdminData {
	d := provider.AdminData{
		Maintenance: []provider.MaintenanceOption{
			{Key: "qoder_auto_renew", Label: "自动续期授权", Description: "每六小时检查；OAuth凭据满十二天续期，PAT及桌面原始凭据不改写"},
			{Key: "qoder_auto_checkin", Label: "中国站自动签到", Description: "按活动窗口补领，失败最多重试三次；默认关闭"},
			{Key: "qoder_auto_quota", Label: "定期刷新额度", Description: "沿用全局额度刷新间隔；默认关闭"},
			{Key: "qoder_continue_with_credits", Label: "额度用尽后继续使用 Credits", Description: "Qoder 明确返回 145 或 146 时允许确认扣除账号 Credits；默认关闭"},
		},
		DisplayName:  "Qoder",
		Ready:        r.Ready(),
		Capabilities: []string{"accounts", "models", "checkin", "credits", "oauth", "local_detect", "add_account"},
	}
	accts := []map[string]any{}
	if dataDirExists() {
		if list, err := account.List(); err == nil {
			for _, a := range list {
				if account.IsGatewayHidden(a.ID) {
					continue
				}
				secret, _ := account.GetSecret(a.ID)
				accts = append(accts, r.accountRow(a.ID, a.Name, string(a.Region), "native", a.AuthMode, a.Active, secret))
			}
		}
	}
	local := r.detectLocal()
	for i, c := range local {
		row := r.accountRow("qoder-local-"+c.Region, "本地 Qoder（"+c.Region+"）", c.Region, "local", "device", i == 0 && len(accts) == 0, c.DeviceToken)
		accts = append(accts, row)
	}
	d.Accounts = accts
	d.Resources = []provider.ResourceSummary{}
	for _, row := range accts {
		local := row["source"] == "local"
		name, _ := row["label"].(string)
		removeLabel := "删除"
		confirmation := "删除网关保存的账号与凭据，历史用量保留；重新导入或授权可恢复。"
		reason := ""
		if local {
			removeLabel = "隐藏"
			confirmation = "仅在网关持续隐藏此账号，不删除 Qoder 桌面凭据；重新导入或授权可恢复。"
			reason = "桌面登录态由客户端管理"
		}
		d.Resources = append(d.Resources, provider.ResourceMetadata(row, "account", map[string]provider.ResourceAction{
			"renew":    {Label: "续期", Enabled: !local && row["auth_mode"] == "oauth"},
			"rename":   {Label: "重命名", Enabled: !local, Value: name, Reason: reason},
			"activate": {Label: "设为激活", Enabled: !local, Reason: reason},
			"delete":   {Label: removeLabel, Enabled: true, Confirmation: confirmation},
		}))
	}

	models := []map[string]any{}
	byAccount := map[string]map[string]provider.CatalogModel{}
	for _, m := range r.catalogModels(nil, byAccount) {
		row := map[string]any{"id": m.ID, "name": m.Name, "context": m.Context, "max_output": m.MaxOutput}
		for k, v := range m.Extra {
			row[k] = v
		}
		models = append(models, row)
	}
	d.Models = models
	for _, row := range accts {
		region, _ := row["region"].(string)
		plan, _ := row["plan"].(string)
		label, _ := row["label"].(string)
		domain := region + "/" + plan
		if plan == "" {
			// Unknown plans cannot establish compatible billing for peers.
			domain += "/" + fmt.Sprint(row["id"])
		}
		budget := provider.CreditBudget(row, domain, label+" · "+region, "额度", float64(time.Now().Unix()))
		budget.ModelCosts = map[string]float64{}
		for id, model := range byAccount[budget.AccountID] {
			budget.Models = append(budget.Models, id)
			if price, ok := model.Extra["price_factor"].(*float64); ok && price != nil && model.Extra["pricing_known"] == true {
				budget.ModelCosts[id] = *price
				if *price == 0 {
					budget.FreeModels = append(budget.FreeModels, id)
				}
			}
		}
		if len(budget.Models) == 0 {
			budget.EstimateUnavailable = "未取得该账号的模型目录"
		}
		if row["quota_mixed_units"] == true || row["quota_unit"] != nil && row["quota_unit"] != "credits" {
			budget.EstimateUnavailable = "额度单位与逐次消费无法直接换算"
			if unit, ok := row["quota_unit"].(string); ok {
				budget.Unit = unit
			}
		}
		d.Budgets = append(d.Budgets, budget)
	}

	region := ""
	if acct, _, err := r.pickAccount(); err == nil {
		region = string(acct.Region)
	}
	d.Status = map[string]any{
		"account_count": len(accts), "model_count": len(models), "region": region,
	}
	if !d.Ready {
		d.Notes = "未探测到 Qoder 桌面登录，也没有 ~/.qoder2api 账号；请在本机登录 Qoder 桌面端、扫码登录，或粘贴 PAT 添加账号"
	}
	return d
}

// accountRow builds one enriched account row (aligned with the workbuddy columns).
func (r *Runtime) accountRow(id, label, region, source, authMode string, active bool, secret string) map[string]any {
	hasSecret := secret != ""
	row := map[string]any{
		"id": id, "label": label, "region": region, "source": source,
		"auth_mode": authMode, "active": active, "has_secret": hasSecret,
		"healthy": hasSecret, "health_basis": "credential",
	}
	// Use the same full credential identity as dispatch, including refresh tokens.
	cooldownRegion := account.Region(region)
	if source == "local" {
		cooldownRegion = account.NormalizeRegion(region)
	}
	key := modelCatalogKey(&account.Account{ID: id, Region: cooldownRegion}, secret)
	r.mu.Lock()
	until := r.accountCooldowns[key]
	r.mu.Unlock()
	if hasSecret && time.Now().Before(until) {
		row["healthy"] = false
		row["cooldown_until"] = float64(until.UnixMilli()) / 1000
	}
	if pending := checkin.PendingMaintenance(id, deviceTokenFromSecret(secret)); len(pending) > 0 {
		row["maintenance"] = pending
	}
	// checkin state from local history
	streak, _, totalCredits, claimedToday := checkin.LocalStats(id)
	row["checkin_today"] = claimedToday
	row["streak_days"] = streak
	row["checkin_total_credits"] = totalCredits
	// quota (cached; background refresh on miss)
	if q, ok := r.quotaFor(id, source, region); ok {
		row["quota_stale"] = q.failed || time.Since(q.ts) >= quotaTTL
		row["quota_refresh_failed"] = q.failed
		if !q.ts.IsZero() {
			row["quota_updated_at"] = q.ts.Unix()
		}
		if q.ts.IsZero() {
			return row
		}
		if q.mixed {
			row["quota_mixed_units"] = true
		} else if q.unit != "" {
			row["credits_remaining"], row["credits_total"], row["quota_unit"] = q.remaining, q.total, q.unit
		}
		row["plan"] = q.plan
		row["quota_exceeded"] = q.exceeded
		if q.expiresAt > 0 {
			row["credits_expire_at"] = q.expiresAt
		}
		if q.resetAt > 0 {
			row["credits_reset_at"] = q.resetAt
		}
		if len(q.packages) > 0 {
			// 与 workbuddy 同键名：WebUI 账号表的积分构成弹层直接复用
			row["credit_packages"] = q.packages
		}
	}
	return row
}

// tokenFor resolves an account id to its device token (native secret or local).
func (r *Runtime) tokenFor(id, source, region string) string {
	if source == "local" {
		for _, c := range r.detectLocal() {
			if c.Region == region {
				return c.DeviceToken
			}
		}
		return ""
	}
	sec, err := account.GetSecret(id)
	if err != nil {
		return ""
	}
	return deviceTokenFromSecret(sec)
}

// quotaFor returns a cached quota snapshot, kicking a background refresh on a
// stale/absent entry so the next poll shows it without blocking this load.
func (r *Runtime) quotaFor(id, source, region string) (quotaEntry, bool) {
	token := r.tokenFor(id, source, region)
	identity := sha256.Sum256([]byte(region + "\x00" + token))
	r.quotaMu.Lock()
	e, ok := r.quotaCache[id]
	if ok && e.identity != identity {
		delete(r.quotaCache, id)
		e = quotaEntry{}
		ok = false
	}
	fresh := ok && time.Since(e.attempt) < quotaTTL
	inflight := r.quotaInflight[id]
	if !fresh && !inflight {
		r.quotaInflight[id] = true
		go r.refreshQuota(id, source, region)
	}
	r.quotaMu.Unlock()
	return e, ok
}

// refreshQuota fetches and caches one account's quota.
func (r *Runtime) refreshQuota(id, source, region string) {
	r.refreshQuotaContext(context.Background(), id, source, region)
}

func (r *Runtime) refreshQuotaContext(ctx context.Context, id, source, region string) {
	defer func() {
		r.quotaMu.Lock()
		r.quotaInflight[id] = false
		r.quotaMu.Unlock()
	}()
	token := r.tokenFor(id, source, region)
	if token == "" {
		return
	}
	q, err := r.queryQuota(ctx, id, region, token)
	identity := sha256.Sum256([]byte(region + "\x00" + token))
	if r.tokenFor(id, source, region) != token {
		return
	}
	r.quotaMu.Lock()
	e := r.quotaCache[id]
	if e.identity != identity {
		e = quotaEntry{}
	}
	if err == nil && q != nil {
		e = buildQuotaEntry(q)
	}
	e.failed = err != nil || q == nil
	e.attempt = time.Now()
	e.identity = identity
	if !account.IsGatewayHidden(id) {
		r.quotaCache[id] = e
	}
	r.quotaMu.Unlock()
}

func buildQuotaEntry(q *account.QuotaInfo) quotaEntry {
	e := quotaEntry{plan: q.Plan, exceeded: q.IsQuotaExceeded, expiresAt: quotaExpirySeconds(q.ExpiresAt), ts: time.Now()}
	if q.UserQuota != nil {
		pkg := quotaBucketPackage("订阅额度", q.UserQuota)
		if e.expiresAt > 0 {
			pkg["expire_at"] = float64(e.expiresAt)
		}
		e.packages = append(e.packages, pkg)
	}
	if q.AddonQuota != nil {
		e.packages = append(e.packages, quotaBucketPackage("加油包", q.AddonQuota))
	}
	// 专属资源包（活动赠送）与订阅/加油包并存：漏掉它会让显示的积分比实际少
	// 一截（buddy-proxy #51 实测 2000+2000 只显示 2000）。每个包单独一行明细，
	// 过期时间用包自带的（比账号级的更早）。
	for _, p := range q.DedicatedPackages {
		pkg := map[string]any{"name": p.Label, "remain": p.Remaining, "used": p.Used, "total": p.Total, "budget_restricted": true}
		if p.Description != "" {
			pkg["description"] = p.Description
		}
		if p.Unit != "" {
			pkg["unit"] = p.Unit
		}
		if expiry := quotaExpirySeconds(p.ExpireAt); expiry > 0 {
			pkg["expire_at"] = float64(expiry)
		}
		e.packages = append(e.packages, pkg)
	}
	for _, pkg := range e.packages {
		remain, _ := pkg["remain"].(float64)
		if remain <= 0 {
			continue
		}
		if reset, ok := pkg["reset_time"].(string); ok {
			for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05"} {
				if t, err := time.ParseInLocation(layout, reset, time.FixedZone("UTC+8", 8*3600)); err == nil && t.Unix() > time.Now().Unix() && (e.resetAt == 0 || t.Unix() < e.resetAt) {
					e.resetAt = t.Unix()
					break
				}
			}
		}
	}
	for _, pkg := range e.packages {
		unit, _ := pkg["unit"].(string)
		unit = strings.ToLower(strings.TrimSpace(unit))
		if unit == "" {
			unit = "credits"
		}
		if e.unit != "" && e.unit != unit {
			e.mixed, e.unit, e.remaining, e.total = true, "", 0, 0
			break
		}
		e.unit = unit
		e.remaining += pkg["remain"].(float64)
		e.total += pkg["total"].(float64)
	}
	return e
}

// Quota timestamps are milliseconds upstream. Accept legacy seconds, but omit
// nonpositive values and the far-future unlimited sentinel used by Qoder.
func quotaExpirySeconds(value int64) int64 {
	if value >= 100000000000 {
		value /= 1000
	}
	if value <= 0 || value >= 4102444800 {
		return 0
	}
	return value
}

// ResetTime is a replenishment boundary, not an expiry; keep the two distinct.
func quotaBucketPackage(name string, bucket *account.QuotaBucket) map[string]any {
	pkg := map[string]any{"name": name, "remain": bucket.Remaining, "used": bucket.Used, "total": bucket.Total}
	if bucket.ResetTime != "" {
		pkg["reset_time"] = bucket.ResetTime
	}
	if bucket.Unit != "" {
		pkg["unit"] = bucket.Unit
	}
	return pkg
}

// --- provider.AccountManager (per-account actions, native accounts only) ---

// ActivateAccount sets the active ~/.qoder2api account (qoder's analog of
// workbuddy priority: which account serves requests).
func (r *Runtime) ActivateAccount(id string) error {
	if err := account.SetActive(id); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.bridges, id) // rebuild bridge on next use
	previous := r.bridgeGeneration[id]
	r.bridgeGeneration[id]++
	for key, snapshot := range r.accountModels {
		if snapshot.accountID == id && snapshot.generation == previous {
			snapshot.generation = r.bridgeGeneration[id]
			r.accountModels[key] = snapshot
		}
	}
	r.mu.Unlock()
	return nil
}

// RenameAccount sets a native account's display name.
func (r *Runtime) RenameAccount(id, name string) error {
	list, err := account.List()
	if err != nil {
		return err
	}
	for i := range list {
		if list[i].ID == id {
			list[i].Name = strings.TrimSpace(name)
			return account.Save(&list[i])
		}
	}
	return fmt.Errorf("账号不存在：%s", id)
}

// DeleteAccount removes a native account and its cached bridge.
func (r *Runtime) DeleteAccount(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := account.SetGatewayHidden(id, true); err != nil {
		return err
	}
	r.bridgeGeneration[id]++
	delete(r.bridges, id)
	delete(r.bridgeKeys, id)
	r.quotaMu.Lock()
	delete(r.quotaCache, id)
	r.quotaMu.Unlock()
	if strings.HasPrefix(id, "qoder-local-") {
		return nil
	}
	secretErr := account.DeleteSecret(id)
	acctErr := account.Delete(id)
	if os.IsNotExist(acctErr) {
		acctErr = nil
	}
	return errors.Join(secretErr, acctErr)
}

// ExportCredentials implements provider.CredentialExporter: native ~/.qoder2api
// accounts carry their full account JSON + secret (importable by copying back
// into ~/.qoder2api); locally-detected desktop credentials export their device
// token with source "local" (importable as a native account).
func (r *Runtime) ExportCredentials() (map[string]any, error) {
	accounts := []map[string]any{}
	if dataDirExists() {
		if list, err := account.List(); err == nil {
			for i := range list {
				a := &list[i]
				entry := map[string]any{"source": "native", "account": a}
				if sec, err := account.GetSecret(a.ID); err == nil {
					entry["secret"] = sec
				}
				accounts = append(accounts, entry)
			}
		}
	}
	for _, c := range r.detectLocal() {
		accounts = append(accounts, map[string]any{
			"source": "local", "id": "qoder-local-" + c.Region,
			"name": "本地 Qoder（" + c.Region + "）", "region": c.Region,
			"secret": c.DeviceToken,
		})
	}
	return map[string]any{
		"accounts": accounts,
		"note":     "native 账号可将 account+secret 保存为 ~/.qoder2api/accounts/<id>.json 与 secrets/<id>.token；local 为本机桌面登录探测，迁移需在目标机器重新登录或导入 device token",
	}, nil
}

// AdminCheckin runs the campaigns checkin for every usable qoder credential.
func (r *Runtime) AdminCheckin(ctx context.Context) (map[string]any, error) {
	return r.runCheckin(ctx, nil)
}

func (r *Runtime) runCheckin(ctx context.Context, skip func(string) bool) (map[string]any, error) {
	r.mu.Lock()
	if flight := r.checkinFlight; flight != nil {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			if skip == nil && flight.partial && flight.err == nil {
				return r.runCheckin(ctx, nil)
			}
			return flight.result, flight.err
		}
	}
	flight := &checkinFlight{done: make(chan struct{}), partial: skip != nil}
	r.checkinFlight = flight
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.checkinFlight = nil; close(flight.done); r.mu.Unlock() }()
	results := []map[string]any{}
	if skip == nil {
		skip = func(string) bool { return false }
	}
	if dataDirExists() {
		for _, res := range checkin.CheckinAllContext(ctx, skip) {
			results = append(results, checkinRow(res))
		}
	}
	for _, c := range r.detectLocal() {
		id := "qoder-local-" + c.Region
		if skip(id) {
			continue
		}
		if account.NormalizeRegion(c.Region) != account.RegionCN {
			results = append(results, map[string]any{"account_id": id, "account": "本地 Qoder（" + c.Region + "）", "ok": false, "status": "unsupported", "message": "暂不支持国际站签到"})
			continue
		}
		res := checkin.CheckinWithTokenContext(ctx, id, "本地 Qoder（"+c.Region+"）", c.DeviceToken)
		results = append(results, checkinRow(res))
	}
	flight.result = map[string]any{"ok": true, "results": results}
	flight.err = ctx.Err()
	return flight.result, flight.err
}

func checkinRow(res checkin.CheckinResult) map[string]any {
	row := map[string]any{
		"account_id": res.AccountID, "account": res.Account,
		"ok": res.Succeeded(), "status": res.Status, "message": res.Message,
		"amount": res.Amount, "streak_days": res.StreakDays,
	}
	if res.RetryAt > 0 {
		row["retry_at"] = res.RetryAt
	}
	return row
}

// AdminRefreshCredits fetches the picked account's quota. Quota is queried with a
// device token, so PAT-only accounts (whose secret is not a dt-/JSON device
// token) report unsupported rather than erroring.
func (r *Runtime) AdminRefreshCredits(ctx context.Context) (map[string]any, error) {
	acct, secret, err := r.pickAccount()
	if err != nil {
		return nil, err
	}
	token := deviceTokenFromSecret(secret)
	if token == "" {
		return map[string]any{"ok": false, "account_id": acct.ID, "unsupported": true,
			"message": "该账号为 PAT，暂不支持额度查询（仅设备令牌账号支持）"}, nil
	}
	q, err := r.queryQuota(ctx, acct.ID, string(acct.Region), token)
	source := "native"
	if strings.HasPrefix(acct.ID, "qoder-local-") {
		source = "local"
	}
	if r.tokenFor(acct.ID, source, string(acct.Region)) == token && !account.IsGatewayHidden(acct.ID) {
		identity := sha256.Sum256([]byte(string(acct.Region) + "\x00" + token))
		r.quotaMu.Lock()
		e := r.quotaCache[acct.ID]
		if e.identity != identity {
			e = quotaEntry{}
		}
		if err == nil && q != nil {
			e = buildQuotaEntry(q)
		}
		e.identity, e.attempt, e.failed = identity, time.Now(), err != nil || q == nil
		r.quotaCache[acct.ID] = e
		r.quotaMu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "account_id": acct.ID, "quota": q}, nil
}

// deviceTokenFromSecret extracts a dt-… device token from a raw or JSON secret.
func deviceTokenFromSecret(secret string) string {
	s := strings.TrimSpace(secret)
	if strings.HasPrefix(s, "{") {
		var j struct {
			DeviceToken string `json:"device_token"`
		}
		if json.Unmarshal([]byte(s), &j) == nil {
			return j.DeviceToken
		}
		return ""
	}
	if strings.HasPrefix(s, "dt-") {
		return s
	}
	return ""
}
