package runtime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"work2api/internal/store"
	"work2api/internal/workbuddy/billing"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/profiles"
)

var uidSafeRe = regexp.MustCompile(`[^A-Za-z0-9_\-]`)

func SafeUID(uid string) string {
	s := uidSafeRe.ReplaceAllString(uid, "")
	s = TrimDash(s)
	if s == "" {
		return "unknown"
	}
	return s
}

func TrimDash(s string) string {
	for len(s) > 0 && s[0] == '-' {
		s = s[1:]
	}
	for len(s) > 0 && s[len(s)-1] == '-' {
		s = s[:len(s)-1]
	}
	return s
}

type workBuddyAccountIdentity struct {
	uid, enterprise string
	known           bool
}

func workBuddyIdentity(account, auth map[string]any) workBuddyAccountIdentity {
	uid, _ := account["uid"].(string)
	enterprise, known := profiles.EnterpriseIdentity(auth, account)
	return workBuddyAccountIdentity{uid: uid, enterprise: enterprise, known: known}
}

func (i workBuddyAccountIdentity) scopedID() string {
	if !i.known {
		return ""
	}
	enterprise := "personal"
	if i.enterprise != "" {
		enterprise = hex.EncodeToString([]byte(i.enterprise))
	}
	return "wb-ent-" + hex.EncodeToString([]byte(i.uid)) + "-" + enterprise
}

func (r *Runtime) AuthPath(id string) string {
	return filepath.Join(r.ProjectAuths, "workbuddy-"+SafeUID(id)+".info")
}

func (r *Runtime) authFileIdentity(id string) (workBuddyAccountIdentity, bool, error) {
	if data, err := os.ReadFile(r.AuthPath(id)); err == nil {
		var saved credentials.Session
		if err := json.Unmarshal(data, &saved); err != nil {
			return workBuddyAccountIdentity{}, false, err
		}
		return workBuddyIdentity(saved.Account, saved.Auth), true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return workBuddyAccountIdentity{}, false, err
	}
	return workBuddyAccountIdentity{}, false, nil
}

func (r *Runtime) savedWorkBuddyIdentity(id string) (workBuddyAccountIdentity, bool, error) {
	row, err := r.db.GetAccount(id)
	if err != nil {
		return workBuddyAccountIdentity{}, false, err
	}
	if row != nil {
		if row["provider"] != "workbuddy" {
			return workBuddyAccountIdentity{}, true, nil
		}
		data, _ := row["auth_json"].(string)
		var saved credentials.Session
		if json.Unmarshal([]byte(data), &saved) == nil {
			if identity := workBuddyIdentity(saved.Account, saved.Auth); identity.uid != "" {
				return identity, true, nil
			}
		}
		return workBuddyAccountIdentity{uid: id}, true, nil
	}
	if disk, found, err := r.authFileIdentity(id); found || err != nil {
		return disk, found, err
	}
	if manager := r.Manager(id); manager != nil {
		if saved, err := manager.RawSession(); err == nil {
			return workBuddyIdentity(saved.Account, saved.Auth), true, nil
		}
	}
	return workBuddyAccountIdentity{}, false, nil
}

func (r *Runtime) CheckAuthFile(id string, raw map[string]any) (bool, error) {
	account, _ := raw["account"].(map[string]any)
	auth, _ := raw["auth"].(map[string]any)
	disk, found, err := r.authFileIdentity(id)
	if err != nil || found && disk != workBuddyIdentity(account, auth) {
		return false, errors.New("账号凭据文件冲突，请联系管理员处理")
	}
	return found, nil
}

// ResolveAuthAccount must be called under AccountMu after validating the submitted UID.
func (r *Runtime) ResolveAuthAccount(raw map[string]any) (string, error) {
	account, _ := raw["account"].(map[string]any)
	auth, _ := raw["auth"].(map[string]any)
	identity := workBuddyIdentity(account, auth)
	if identity.uid == "" {
		return "", errors.New("上游账号信息不完整")
	}
	scoped := identity.scopedID()
	if len(scoped) > 220 {
		return "", errors.New("账号企业标识过长")
	}
	legacy, found, err := r.savedWorkBuddyIdentity(identity.uid)
	if err != nil {
		return "", errors.New("原账号凭据无法读取，请联系管理员处理")
	}
	if found {
		if legacy.uid != identity.uid {
			return "", errors.New("账号凭据文件冲突，请联系管理员处理")
		}
		if legacy == identity {
			return identity.uid, nil
		}
		if scoped == "" {
			return "", errors.New("新凭据缺少可核实的企业标识，原账号已保留")
		}
	}
	if scoped != "" {
		saved, exists, err := r.savedWorkBuddyIdentity(scoped)
		if err != nil || exists && saved != identity {
			return "", errors.New("企业账号凭据文件冲突，请联系管理员处理")
		}
		if found || exists {
			return scoped, nil
		}
	}
	return identity.uid, nil
}

func authAccountFileID(path string, account, auth map[string]any) string {
	id := workBuddyIdentity(account, auth)
	if scoped := id.scopedID(); scoped != "" && filepath.Base(path) == "workbuddy-"+scoped+".info" {
		return scoped
	}
	return id.uid
}

// RegisterAuthUpload writes an uploaded auth JSON to the project auths/ dir and
// registers it into the pool + DB.
func (o *Runtime) RegisterAuthUpload(data []byte) (map[string]any, *apiError) {
	o.AccountMu.Lock()
	defer o.AccountMu.Unlock()
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, errBody(400, "auth 文件不是合法 JSON", "invalid_request_error")
	}
	account, _ := raw["account"].(map[string]any)
	uid := ""
	if account != nil {
		uid, _ = account["uid"].(string)
	}
	if uid == "" {
		return nil, errBody(400, "auth 文件中缺少 uid", "invalid_request_error")
	}
	uid, resolveErr := o.ResolveAuthAccount(raw)
	if resolveErr != nil {
		return nil, errBody(409, resolveErr.Error(), "conflict")
	}
	if _, err := o.CheckAuthFile(uid, raw); err != nil {
		return nil, errBody(409, err.Error(), "conflict")
	}
	previousAccount, err := o.db.GetAccount(uid)
	if err != nil {
		return nil, errBody(503, "账号登记查询失败", "server_error")
	}
	if previousAccount != nil && previousAccount["provider"] != "workbuddy" {
		return nil, errBody(409, "账号标识已被其他渠道使用", "conflict")
	}
	if previous := o.Manager(uid); previous != nil {
		if err := previous.Retire(false); err != nil {
			return nil, errBody(500, "停止旧账户凭据刷新失败", "server_error")
		}
	}
	if err := os.MkdirAll(o.ProjectAuths, 0o755); err != nil {
		return nil, errBody(500, "无法创建 auths 目录", "server_error")
	}
	path := o.AuthPath(uid)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, errBody(500, "写入 auth 文件失败", "server_error")
	}
	mgr := credentials.NewManager(path)
	if err := o.db.SetAccountHidden(uid, false); err != nil {
		return nil, errBody(500, "恢复账户注册失败", "server_error")
	}
	if _, err := PersistAccountFor(o.db, uid, raw); err != nil {
		return nil, errBody(500, "账号登记失败", "server_error")
	}
	added := o.Pool.AddAccount(uid, mgr)
	o.SetManager(uid, mgr)
	return map[string]any{"uid": uid, "added": added}, nil
}

func HiddenAccountKey(uid string) string {
	return store.HiddenAccountKey(uid)
}

// Delete only gateway-owned files whose decoded UID matches this account.
// Desktop files are left intact; the persisted marker prevents rediscovery.
func (o *Runtime) DeleteAccount(uid string) error {
	o.AccountMu.Lock()
	defer o.AccountMu.Unlock()
	if err := o.db.SetAccountHidden(uid, true); err != nil {
		return err
	}
	o.Pool.RemoveAccount(uid)
	mgr := o.Manager(uid)
	managerPath := ""
	if mgr != nil {
		managerPath = mgr.Path()
	}
	o.SetManager(uid, nil)
	o.LimMu.Lock()
	delete(o.Limiters, uid)
	o.LimMu.Unlock()
	o.CooldownMu.Lock()
	for key := range o.Cooldowns {
		if strings.HasPrefix(key, uid+"|") {
			delete(o.Cooldowns, key)
		}
	}
	o.CooldownMu.Unlock()
	if o.Sessions != nil {
		o.Sessions.RemoveAccount(uid)
	}
	var failures []string
	if _, err := o.db.DeleteAccount(uid); err != nil {
		failures = append(failures, "数据库清理失败: "+err.Error())
	}
	if mgr != nil {
		if err := mgr.Retire(false); err != nil {
			failures = append(failures, err.Error())
		}
	}
	root, rootErr := filepath.EvalSymlinks(o.ProjectAuths)
	if rootErr == nil {
		for _, path := range credentials.FindAuthFiles(o.ProjectAuths, "") {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(root, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				continue
			}
			candidate := credentials.NewManager(path)
			saved, err := candidate.RawSession()
			if err != nil || path != managerPath && authAccountFileID(path, saved.Account, saved.Auth) != uid {
				continue
			}
			if err := candidate.Retire(true); err != nil {
				failures = append(failures, err.Error())
			}
		}
	} else if !os.IsNotExist(rootErr) {
		failures = append(failures, rootErr.Error())
	}
	if len(failures) > 0 {
		return fmt.Errorf("账号已隐藏并移出分发，但部分资源清理失败：%s", strings.Join(failures, "; "))
	}
	return nil
}

// RenameAccount changes only the gateway alias, never the upstream identity.
func (o *Runtime) RenameAccount(uid, name string) error {
	o.AccountMu.Lock()
	defer o.AccountMu.Unlock()
	row, err := o.db.GetAccount(uid)
	if err != nil {
		return err
	}
	if row == nil || row["provider"] != "workbuddy" {
		return fmt.Errorf("账号不存在")
	}
	name = strings.TrimSpace(name)
	if err := o.db.SetAccountState(uid, map[string]any{"alias": name}); err != nil {
		return err
	}
	o.Pool.SetAlias(uid, name)
	return nil
}

func BillingCheckin(ctx context.Context, mgr *credentials.Manager) (billing.CheckinResult, error) {
	switch mgr.Profile() {
	case "intl-cli":
		return billing.CheckinResult{Outcome: "inactive", Message: "国际 CodeBuddy 暂不支持签到"}, nil
	case "intl-work":
		return billing.CheckinIfAvailable(ctx, mgr)
	}
	return billing.DailyCheckin(ctx, mgr)
}

func (o *Runtime) SetAccountEnabled(uid string, enabled bool) error {
	o.AccountMu.Lock()
	defer o.AccountMu.Unlock()
	row, err := o.db.GetAccount(uid)
	if err != nil {
		return err
	}
	if row == nil || row["provider"] != "workbuddy" {
		return fmt.Errorf("账号不存在")
	}
	value, reason := 0, "手动停用"
	if enabled {
		value, reason = 1, ""
	}
	if err := o.db.SetAccountState(uid, map[string]any{"enabled": value, "disabled_reason": reason}); err != nil {
		return err
	}
	o.Pool.SetEnabled(uid, enabled, reason)
	return nil
}

func (o *Runtime) SetAccountPriority(uid string, priority int) error {
	o.AccountMu.Lock()
	defer o.AccountMu.Unlock()
	row, err := o.db.GetAccount(uid)
	if err != nil {
		return err
	}
	if row == nil || row["provider"] != "workbuddy" {
		return fmt.Errorf("账号不存在")
	}
	if err := o.db.SetAccountState(uid, map[string]any{"priority": priority}); err != nil {
		return err
	}
	o.Pool.SetPriority(uid, priority)
	return nil
}
