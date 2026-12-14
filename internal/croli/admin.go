package croli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"work2api/internal/core/provider"
)

// 可选管理能力：账号、模型、签到、额度与网页授权都通过通用管理端点暴露。
var (
	_ provider.AdminRuntime   = (*Runtime)(nil)
	_ provider.AccountManager = (*Runtime)(nil)
	_ provider.AccountChecker = (*Runtime)(nil)
)

// AdminData 汇总渠道状态。积分查询带 60 秒缓存，避免每次刷新页面都打上游。
func (rt *Runtime) AdminData(ctx context.Context) provider.AdminData {
	data := provider.AdminData{
		DisplayName: "Croli",
		Ready:       rt.Ready(),
		Capabilities: []string{
			"accounts", "models", "checkin", "credits", "oauth",
		},
		Maintenance: []provider.MaintenanceOption{
			{Key: "croli_auto_checkin", Label: "每日自动签到", Description: "每 12 小时最多一次，失败不重试；默认关闭"},
		},
	}
	if !data.Ready {
		data.Notes = "尚未授权：在账号页点「授权登录」，用 Croli 账号完成一次网页授权即可。"
		data.Status = map[string]any{"account_count": 0, "model_count": 0}
		return data
	}

	rows := []map[string]any{}
	for _, acct := range rt.accountList() {
		row := rt.accountRow(ctx, acct)
		rows = append(rows, row)
	}
	data.Accounts = rows
	data.Resources = []provider.ResourceSummary{}
	for _, row := range rows {
		data.Resources = append(data.Resources, provider.ResourceMetadata(row, "account", accountActions()))
	}
	models := []map[string]any{}
	for _, model := range rt.Models(ctx) {
		entry := map[string]any{
			"id":         model.ID,
			"name":       model.Name,
			"object":     "model",
			"owned_by":   runtimeName,
			"provider":   runtimeName,
			"vision":     model.Vision,
			"modalities": model.Modalities,
		}
		for key, value := range model.Extra {
			entry[key] = value
		}
		models = append(models, entry)
	}
	data.Models = models
	status := map[string]any{
		"account_count": len(rows),
		"model_count":   len(models),
	}
	if active, err := rt.pickAccount(""); err == nil {
		if balance := rt.cachedCredits(ctx, active); balance != nil {
			status["credits_remaining"] = balance.Balance
			status["credits_unit"] = "积分"
			status["trial_remaining"] = balance.Trial.Remaining
			status["trial_daily"] = balance.Trial.DailyLimit
		}
	}
	data.Status = status
	return data
}

// accountRow 生成一行账号摘要：展示名、激活状态、令牌有效期与余额。
func (rt *Runtime) accountRow(ctx context.Context, acct *account) map[string]any {
	acct.mu.Lock()
	auth := acct.auth
	invalid := acct.invalid
	acct.mu.Unlock()
	rt.mu.RLock()
	active := rt.active == auth.UID
	rt.mu.RUnlock()
	row := map[string]any{
		"id":           auth.UID,
		"uid":          auth.UID,
		"label":        accountLabel(auth),
		"email":        auth.Email,
		"source":       "oauth",
		"enabled":      !invalid,
		"active":       active,
		"healthy":      !invalid,
		"has_secret":   auth.RefreshToken != "",
		"auth_invalid": invalid,
		"expires_at":   auth.ExpiresAt,
		"quota_unit":   "积分",
	}
	if balance := rt.cachedCredits(ctx, acct); balance != nil {
		row["credits_remaining"] = balance.Balance
		row["credits_unit"] = "积分"
		row["trial_remaining"] = balance.Trial.Remaining
		row["trial_daily"] = balance.Trial.DailyLimit
		row["quota_stale"] = false
	} else {
		row["quota_stale"] = true
	}
	return row
}

// cachedCredits 读取余额并缓存 60 秒。
func (rt *Runtime) cachedCredits(ctx context.Context, acct *account) *balanceInfo {
	acct.mu.Lock()
	if acct.credits != nil && time.Since(acct.creditsAt) < time.Minute {
		balance := *acct.credits
		acct.mu.Unlock()
		return &balance
	}
	acct.mu.Unlock()
	balance, err := rt.fetchBalance(ctx, acct)
	if err != nil {
		acct.mu.Lock()
		defer acct.mu.Unlock()
		return acct.credits
	}
	acct.mu.Lock()
	acct.credits = &balance
	acct.creditsAt = time.Now()
	acct.mu.Unlock()
	return &balance
}

// CheckAccountIDs 声明哪些账号支持只读检查。
func (rt *Runtime) CheckAccountIDs() []string {
	ids := []string{}
	for _, acct := range rt.accountList() {
		ids = append(ids, acct.uid())
	}
	return ids
}

func (rt *Runtime) CheckAccountIdentity(id string) string {
	rt.mu.RLock()
	acct := rt.accounts[id]
	rt.mu.RUnlock()
	if acct == nil {
		return ""
	}
	// 检查缓存只需要“凭据代际”，用摘要避免把访问令牌写进状态文件。
	sum := sha256.Sum256([]byte(acct.identity()))
	return hex.EncodeToString(sum[:])
}

// CheckAccount 用模型的只读列表验证登录态、设备签名与免费池 Key 是否同时有效。
func (rt *Runtime) CheckAccount(ctx context.Context, id string, _ bool) provider.AccountCheck {
	rt.mu.RLock()
	acct := rt.accounts[id]
	rt.mu.RUnlock()
	if acct == nil {
		return provider.Checked("invalid", "account", "账号不存在")
	}
	started := time.Now()
	if _, err := rt.connection(ctx, acct, false); err != nil {
		return checkFailure(err, started)
	}
	response, err := rt.signedDo(ctx, acct, "GET", "/v1/models", nil, "")
	if err != nil {
		return checkFailure(err, started)
	}
	defer response.Body.Close()
	if _, err := readModels(response, id); err != nil {
		return checkFailure(err, started)
	}
	check := provider.Checked("valid", "models", "登录态、设备签名与免费池 Key 均可用")
	check.LatencyMS = time.Since(started).Milliseconds()
	return check
}

func checkFailure(err error, started time.Time) provider.AccountCheck {
	var auth *authError
	if errors.As(err, &auth) {
		check := provider.Checked("reauthorize", "account", auth.Error())
		check.LatencyMS = time.Since(started).Milliseconds()
		return check
	}
	check := provider.Checked("invalid", "models", err.Error())
	check.LatencyMS = time.Since(started).Milliseconds()
	return check
}

// accountActions 声明账号卡片可用的统一操作。
func accountActions() map[string]provider.ResourceAction {
	return map[string]provider.ResourceAction{
		"activate": {Label: "设为默认", Enabled: true},
		"rename":   {Label: "重命名", Enabled: true},
		"delete":   {Label: "删除", Enabled: true, Confirmation: "删除网关保存的 Croli 凭据，历史用量保留；重新授权可恢复。"},
	}
}
