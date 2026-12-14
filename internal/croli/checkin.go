package croli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
)

// balanceInfo 是积分接口返回的账号余额。trial 为前 7 天试用额度。
type balanceInfo struct {
	Balance float64 `json:"balance"`
	Trial   struct {
		Active          bool    `json:"active"`
		DailyLimit      float64 `json:"dailyLimitCredits"`
		Used            float64 `json:"usedCredits"`
		Remaining       float64 `json:"remainingCredits"`
		RemainingResets int     `json:"remainingResets"`
		NextResetAt     string  `json:"nextResetAt"`
		EndsAt          string  `json:"endsAt"`
	} `json:"trial"`
}

// fetchBalance 读取账号余额；接口返回的 trial 字段用于展示每日试用额度。
func (rt *Runtime) fetchBalance(ctx context.Context, acct *account) (balanceInfo, error) {
	raw, status, err := rt.creditsRequest(ctx, acct, http.MethodGet, "/account/balance", nil)
	if err != nil {
		return balanceInfo{}, err
	}
	if status/100 != 2 {
		return balanceInfo{}, fmt.Errorf("Croli 积分接口 HTTP %d", status)
	}
	var balance balanceInfo
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || fields["balance"] == nil || businessFailed(fields) || json.Unmarshal(raw, &balance) != nil {
		return balanceInfo{}, errors.New("Croli 积分接口未返回有效余额")
	}
	return balance, nil
}

type checkinOutcome struct {
	Outcome string  `json:"outcome"` // claimed | done | inactive | captcha | ineligible | error
	Message string  `json:"message"`
	Credits float64 `json:"credits_awarded,omitempty"`
	Streak  int     `json:"streak,omitempty"`
	Balance float64 `json:"balance,omitempty"`
}

func (rt *Runtime) dailyTask(ctx context.Context, acct *account) (map[string]any, map[string]any, error) {
	raw, status, err := rt.creditsRequest(ctx, acct, http.MethodGet, "/ops/home", nil)
	if err != nil {
		return nil, nil, err
	}
	if status/100 != 2 {
		return nil, nil, fmt.Errorf("Croli 任务中心 HTTP %d", status)
	}
	var home map[string]any
	if err = json.Unmarshal(raw, &home); err != nil || home == nil || businessFailed(home) || businessFailed(jsonutil.MapAt(home, "data")) {
		return nil, nil, errors.New("Croli 任务中心未返回有效活动状态")
	}
	task, program := findTask(home, "daily-checkin")
	return task, program, nil
}

func (rt *Runtime) adminCheckin(ctx context.Context, acct *account) (checkinOutcome, error) {
	if !acct.checkinMu.TryLock() {
		return checkinOutcome{}, errors.New("Croli 签到正在进行，请稍后查询")
	}
	defer acct.checkinMu.Unlock()
	task, program, err := rt.dailyTask(ctx, acct)
	if err != nil {
		return checkinOutcome{}, err
	}
	if task == nil {
		return checkinOutcome{Outcome: "inactive", Message: "Croli 当前没有每日签到活动"}, nil
	}
	if taskDone(task) {
		return checkinOutcome{Outcome: "done", Message: "今日已签到", Streak: streakOf(task)}, nil
	}
	switch strings.ToLower(jsonutil.StringAt(program, "status")) {
	case "inactive", "ended", "expired", "disabled", "paused":
		return checkinOutcome{Outcome: "inactive", Message: "Croli 每日签到活动当前未开放"}, nil
	}
	switch strings.ToLower(jsonutil.StringAt(task, "status")) {
	case "captcha", "challenge", "verification_required", "verification-required":
		return checkinOutcome{Outcome: "captcha", Message: "Croli 要求验证码，请在客户端手动签到"}, nil
	case "ineligible", "not_eligible", "not-eligible", "blocked":
		return checkinOutcome{Outcome: "ineligible", Message: "这个账号不能参加 Croli 每日签到"}, nil
	case "inactive", "ended", "expired", "disabled", "paused":
		return checkinOutcome{Outcome: "inactive", Message: "Croli 每日签到活动当前未开放"}, nil
	}
	taskID := strings.TrimSpace(jsonutil.StringAt(task, "id"))
	if taskID == "" {
		return checkinOutcome{}, errors.New("签到任务缺少 taskId")
	}
	body, _ := json.Marshal(map[string]any{"taskId": taskID})
	raw, status, err := rt.creditsRequest(ctx, acct, http.MethodPost, "/ops/checkin", body)
	if err != nil {
		return checkinOutcome{}, err
	}
	if status/100 != 2 && status != http.StatusConflict {
		return checkinOutcome{}, fmt.Errorf("Croli 签到接口 HTTP %d", status)
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		payload = nil
	}
	data := jsonutil.MapAt(payload, "data")
	if len(data) == 0 {
		data = payload
	}
	if data["alreadyCheckedIn"] == true || payload["alreadyCheckedIn"] == true {
		return checkinOutcome{Outcome: "done", Message: "今日已签到", Streak: streakOf(data)}, nil
	}
	confirm := func() (checkinOutcome, error) {
		current, _, readErr := rt.dailyTask(ctx, acct)
		if readErr == nil && strings.TrimSpace(jsonutil.StringAt(current, "id")) == taskID && taskDone(current) {
			return checkinOutcome{Outcome: "done", Message: "今日已签到", Streak: streakOf(current)}, nil
		}
		return checkinOutcome{}, errors.New("Croli 签到结果未确认，请查询任务中心")
	}
	if status == http.StatusConflict {
		return confirm()
	}
	if businessFailed(payload) || businessFailed(data) {
		return checkinOutcome{}, errors.New("Croli 未确认签到成功，请查询任务中心")
	}
	credits := numberAt(data, "creditsAwarded", "credits_awarded")
	if payload["success"] != true && data["success"] != true && credits <= 0 && !taskDone(data) {
		return confirm()
	}
	outcome := checkinOutcome{
		Outcome: "claimed",
		Credits: credits,
		Streak:  streakOf(map[string]any{"streak": data["streak"]}),
	}
	outcome.Message = "签到成功"
	if outcome.Credits > 0 {
		outcome.Message += fmt.Sprintf("，+%g 积分", outcome.Credits)
	}
	if outcome.Streak > 0 {
		outcome.Message += fmt.Sprintf("；连续签到 %d 天", outcome.Streak)
	}
	return outcome, nil
}

func businessFailed(m map[string]any) bool {
	if m["success"] == false || m["ok"] == false || hasReplyError(m["error"]) {
		return true
	}
	switch m["code"] {
	case nil, "", "0", "200", float64(0), float64(200), "OK", "SUCCESS":
	default:
		return true
	}
	switch strings.ToLower(jsonutil.StringAt(m, "status")) {
	case "failed", "error", "denied", "rejected":
		return true
	}
	return false
}

// AdminCheckin 对所有账号执行签到，返回管理台可直接展示的结果。
func (rt *Runtime) AdminCheckin(ctx context.Context) (map[string]any, error) {
	accounts := rt.accountList()
	if len(accounts) == 0 {
		return nil, errors.New("尚未添加 Croli 账号")
	}
	results := make([]map[string]any, 0, len(accounts))
	ok := true
	for _, acct := range accounts {
		uid := acct.uid()
		outcome, err := rt.adminCheckin(ctx, acct)
		if err != nil {
			ok = false
			results = append(results, map[string]any{"account_id": uid, "status": "error", "message": err.Error()})
			continue
		}
		status := "claimed"
		switch outcome.Outcome {
		case "done":
			status = "skipped"
		case "inactive", "ineligible", "captcha":
			status = "paused"
		}
		results = append(results, map[string]any{
			"account_id": uid,
			"status":     status,
			"message":    outcome.Message,
			"credits":    outcome.Credits,
			"streak":     outcome.Streak,
		})
	}
	if !ok {
		msg := "部分 Croli 账号签到失败或结果未确认"
		if len(results) == 1 {
			msg = results[0]["message"].(string)
		}
		return map[string]any{"results": results}, errors.New(msg)
	}
	return map[string]any{"results": results, "message": "Croli 签到已完成"}, nil
}

// AdminRefreshCredits 刷新并返回余额；WebUI 的额度卡片与概览都读这里。
func (rt *Runtime) AdminRefreshCredits(ctx context.Context) (map[string]any, error) {
	acct, err := rt.pickAccount("")
	if err != nil {
		return nil, err
	}
	balance, err := rt.fetchBalance(ctx, acct)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"account_id":      acct.uid(),
		"credits_balance": balance.Balance,
		"trial_active":    balance.Trial.Active,
		"trial_daily":     balance.Trial.DailyLimit,
		"trial_used":      balance.Trial.Used,
		"trial_remaining": balance.Trial.Remaining,
		"trial_resets":    balance.Trial.RemainingResets,
		"trial_reset_at":  balance.Trial.NextResetAt,
		"trial_ends_at":   balance.Trial.EndsAt,
	}, nil
}

// accountCredits 读取账号余额，失败时返回 nil，不影响管理页加载。
func (rt *Runtime) accountCredits(ctx context.Context, acct *account) *balanceInfo {
	balance, err := rt.fetchBalance(ctx, acct)
	if err != nil {
		return nil
	}
	return &balance
}

func (rt *Runtime) accountList() []*account {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	out := make([]*account, 0, len(rt.accounts))
	for _, uid := range rt.order {
		if acct := rt.accounts[uid]; acct != nil {
			out = append(out, acct)
		}
	}
	return out
}

// Maintain 由共享调度器驱动：保持令牌温热，并按设置执行自动签到。
func (rt *Runtime) Maintain(ctx context.Context, settings map[string]string, now time.Time) {
	if !rt.Ready() || ctx.Err() != nil {
		return
	}
	for _, acct := range rt.accountList() {
		acct.mu.Lock()
		expiresAt := acct.auth.ExpiresAt
		acct.mu.Unlock()
		if expiresAt == 0 || now.Add(time.Hour).Before(time.Unix(expiresAt, 0)) {
			continue
		}
		if err := rt.refresh(ctx, acct); err != nil {
			var auth *authError
			if errors.As(err, &auth) {
				rt.logger.Warn("Croli 账号需要重新授权", "component", "croli.maintain", "uid", acct.uid())
			}
		}
	}
	if settings["croli_auto_checkin"] != "1" || !rt.checkinDue(now) {
		return
	}
	rt.markCheckin(now)
	if _, err := rt.AdminCheckin(ctx); err != nil {
		rt.logger.Warn("Croli 自动签到失败", "component", "croli.maintain", "error", err)
	}
}

func (rt *Runtime) checkinDue(now time.Time) bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.lastCheckin.Before(now.Add(-12 * time.Hour))
}

func (rt *Runtime) markCheckin(now time.Time) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.lastCheckin = now
}

// findTask 在任务中心响应中按 key 查找任务与所属活动。
func findTask(home map[string]any, key string) (map[string]any, map[string]any) {
	data := home
	if inner, ok := home["data"].(map[string]any); ok {
		data = inner
	}
	if data["enabled"] == false {
		return nil, nil
	}
	programs, _ := data["programs"].([]any)
	for _, rawProgram := range programs {
		program, _ := rawProgram.(map[string]any)
		if program == nil {
			continue
		}
		tasks, _ := program["tasks"].([]any)
		for _, rawTask := range tasks {
			task, _ := rawTask.(map[string]any)
			if task != nil && strings.TrimSpace(jsonutil.StringAt(task, "key")) == key {
				return task, program
			}
		}
	}
	return nil, nil
}

func taskDone(task map[string]any) bool {
	switch strings.ToLower(jsonutil.StringAt(task, "status")) {
	case "claimed", "completed", "complete", "done", "received":
		return true
	}
	milestones, _ := task["milestones"].([]any)
	for _, raw := range milestones {
		milestone, _ := raw.(map[string]any)
		switch strings.ToLower(jsonutil.StringAt(milestone, "status")) {
		case "claimed", "completed", "complete", "done", "received":
			return true
		}
	}
	return false
}

func streakOf(task map[string]any) int {
	return int(numberAt(map[string]any{"streak": task["streak"]}, "streak.current"))
}

func numberAt(object map[string]any, paths ...string) float64 {
	for _, path := range paths {
		parts := strings.Split(path, ".")
		var value any = object
		for _, part := range parts {
			next, ok := value.(map[string]any)
			if !ok {
				value = nil
				break
			}
			value = next[part]
		}
		switch typed := value.(type) {
		case float64:
			return typed
		case int:
			return float64(typed)
		case int64:
			return float64(typed)
		case json.Number:
			f, _ := typed.Float64()
			return f
		}
	}
	return 0
}

var (
	_ provider.Checkiner            = (*Runtime)(nil)
	_ provider.CreditRefresher      = (*Runtime)(nil)
	_ provider.BackgroundMaintainer = (*Runtime)(nil)
)
