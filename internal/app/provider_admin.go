package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"time"
	"work2api/internal/qoder"

	"work2api/internal/core/provider"
	"work2api/internal/store"
)

func (s *Server) mountProviderAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/account-checks", s.adminAccountCheckSnapshots)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/{id}/check", s.adminAccountCheck)
	mux.HandleFunc("GET /admin/providers/{name}/accounts/{id}/test-models", s.adminAccountTestModels)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/{id}/test", s.adminAccountTest)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/{id}/renew", s.adminProviderRenew)
	mux.HandleFunc("GET /admin/providers", s.adminProviders)
	mux.HandleFunc("GET /admin/providers/{name}", s.adminProviderDetail)
	mux.HandleFunc("POST /admin/providers/{name}/checkin", s.adminProviderCheckin)
	mux.HandleFunc("POST /admin/providers/{name}/credits/refresh", s.adminProviderCredits)
	mux.HandleFunc("GET /admin/providers/{name}/oauth/options", s.adminProviderOAuthOptions)
	mux.HandleFunc("POST /admin/providers/{name}/oauth/begin", s.adminProviderOAuthBegin)
	mux.HandleFunc("POST /admin/providers/{name}/oauth/poll", s.adminProviderOAuthPoll)
	mux.HandleFunc("POST /admin/providers/{name}/oauth/complete", s.adminProviderOAuthComplete)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/{id}/activate", s.adminProviderActivate)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/{id}/rename", s.adminProviderRename)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/{id}/settings", s.adminProviderAccountSettings)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/import", s.adminProviderImportAccount)
	mux.HandleFunc("POST /admin/providers/{name}/accounts/import-local", s.adminProviderImportLocal)
	mux.HandleFunc("DELETE /admin/providers/{name}/accounts/{id}", s.adminProviderDeleteAccount)
	mux.HandleFunc("GET /admin/providers/{name}/config", s.adminProviderGetConfig)
	mux.HandleFunc("POST /admin/providers/{name}/device-authorization", s.adminProviderDeviceAuthorization)
	mux.HandleFunc("POST /admin/providers/{name}/config", s.adminProviderSaveConfig)
}

func (s *Server) adminProviderRenew(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	renewer, ok := rt.(provider.AccountRenewer)
	if !ok {
		writeAPIErr(w, errBody(400, "该渠道不支持授权续期", "invalid_request_error"))
		return
	}
	if err := renewer.RenewAccount(r.Context(), r.PathValue("id")); err != nil {
		writeAPIErr(w, errBody(400, err.Error(), "renewal_failed"))
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) adminProviderImportLocal(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	importer, ok := rt.(provider.LocalAccountImporter)
	if !ok {
		writeAPIErr(w, errBody(400, "该渠道不支持本机导入", "invalid_request_error"))
		return
	}
	result, err := importer.ImportLocalAccounts(r.Context())
	if err != nil {
		writeAPIErr(w, errBody(400, "本机导入失败", "invalid_request_error"))
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) adminProviderAccountSettings(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	var body struct {
		Enabled  *bool `json:"enabled"`
		Priority *int  `json:"priority"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeAPIErr(w, errBody(400, "请求格式错误", "invalid_request_error"))
		return
	}
	if decoder.Decode(&struct{}{}) != io.EOF || (body.Enabled == nil) == (body.Priority == nil) {
		writeAPIErr(w, errBody(400, "每次只更新一个账号设置", "invalid_request_error"))
		return
	}
	var err error
	if body.Enabled != nil {
		operation, supported := rt.(provider.AccountEnabler)
		if !supported {
			writeAPIErr(w, errBody(400, "该渠道不支持账号启停", "invalid_request_error"))
			return
		}
		err = operation.SetAccountEnabled(r.PathValue("id"), *body.Enabled)
	} else {
		operation, supported := rt.(provider.AccountPrioritizer)
		if !supported {
			writeAPIErr(w, errBody(400, "该渠道不支持优先级", "invalid_request_error"))
			return
		}
		err = operation.SetAccountPriority(r.PathValue("id"), *body.Priority)
	}
	if err != nil {
		writeAPIErr(w, errBody(400, err.Error(), "invalid_request_error"))
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// configRuntime resolves a provider to its ConfigRuntime, or writes an error.
func (s *Server) configRuntime(w http.ResponseWriter, name string) (provider.ConfigRuntime, bool) {
	rt, ok := s.o.runtimes.ByName(name)
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+name, "invalid_request_error").Body)
		return nil, false
	}
	cr, ok := rt.(provider.ConfigRuntime)
	if !ok {
		writeJSON(w, 400, errBody(400, name+" 不支持配置编辑", "invalid_request_error").Body)
		return nil, false
	}
	return cr, true
}

func (s *Server) adminProviderGetConfig(w http.ResponseWriter, r *http.Request) {
	cr, ok := s.configRuntime(w, r.PathValue("name"))
	if !ok {
		return
	}
	doc, err := cr.ConfigDoc()
	if err != nil {
		writeJSON(w, 500, errBody(500, err.Error(), "internal_error").Body)
		return
	}
	writeJSON(w, 200, doc)
}

func (s *Server) adminProviderSaveConfig(w http.ResponseWriter, r *http.Request) {
	cr, ok := s.configRuntime(w, r.PathValue("name"))
	if !ok {
		return
	}
	body, _ := readJSON(r)
	if err := cr.SaveConfigDoc(body); err != nil {
		writeJSON(w, 400, errBody(400, err.Error(), "invalid_request_error").Body)
		return
	}
	// 返回刷新后的配置视图（由可能已被替换的新运行时提供）
	if rt, ok := s.o.runtimes.ByName(r.PathValue("name")); ok {
		if ncr, ok := rt.(provider.ConfigRuntime); ok {
			if doc, err := ncr.ConfigDoc(); err == nil {
				writeJSON(w, 200, map[string]any{"ok": true, "config": doc})
				return
			}
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// accountManager resolves a provider to its AccountManager, or writes an error.
func (s *Server) accountManager(w http.ResponseWriter, name string) (provider.Runtime, bool) {
	rt, ok := s.o.runtimes.ByName(name)
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+name, "invalid_request_error").Body)
		return nil, false
	}
	return rt, true
}

func (s *Server) adminProviderActivate(w http.ResponseWriter, r *http.Request) {
	am, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	activate, supported := am.(provider.AccountActivator)
	if !supported {
		writeAPIErr(w, errBody(400, "该渠道不支持激活账号", "invalid_request_error"))
		return
	}
	if err := activate.ActivateAccount(r.PathValue("id")); err != nil {
		writeJSON(w, 400, errBody(400, err.Error(), "invalid_request_error").Body)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) adminProviderRename(w http.ResponseWriter, r *http.Request) {
	am, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	body, bodyErr := readJSON(r)
	name, validName := body["name"].(string)
	if bodyErr != nil || !validName {
		writeAPIErr(w, errBody(400, "名称必须为字符串", "invalid_request_error"))
		return
	}
	rename, supported := am.(provider.AccountRenamer)
	if !supported {
		writeAPIErr(w, errBody(400, "该渠道不支持重命名", "invalid_request_error"))
		return
	}
	if err := rename.RenameAccount(r.PathValue("id"), name); err != nil {
		writeJSON(w, 400, errBody(400, err.Error(), "invalid_request_error").Body)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) adminProviderDeleteAccount(w http.ResponseWriter, r *http.Request) {
	am, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	remove, supported := am.(provider.AccountDeleter)
	if !supported {
		writeAPIErr(w, errBody(400, "该渠道不支持删除账号", "invalid_request_error"))
		return
	}
	if err := remove.DeleteAccount(r.PathValue("id")); err != nil {
		writeJSON(w, 400, errBody(400, err.Error(), "invalid_request_error").Body)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// adminProviderImportAccount adds an account from a pasted personal access
// token (the headless-server path; qoder PAT). The token is validated against
// the upstream before anything is persisted.
func (s *Server) adminProviderImportAccount(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.o.runtimes.ByName(r.PathValue("name"))
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+r.PathValue("name"), "invalid_request_error").Body)
		return
	}
	imp, ok := rt.(provider.AccountImporter)
	if !ok {
		writeJSON(w, 400, errBody(400, r.PathValue("name")+" 不支持凭 token 添加账号", "invalid_request_error").Body)
		return
	}
	body, err := readJSON(r)
	if err != nil {
		writeJSON(w, 400, errBody(400, "bad json", "invalid_request_error").Body)
		return
	}
	token, _ := body["token"].(string)
	if token == "" {
		writeJSON(w, 400, errBody(400, "token 不能为空", "invalid_request_error").Body)
		return
	}
	delete(body, "token")
	acct, err := imp.AddAccountByToken(r.Context(), token, body)
	if err != nil {
		writeJSON(w, 502, errBody(502, err.Error(), "upstream_error").Body)
		return
	}
	result := map[string]any{"ok": true, "account": acct}
	s.verifyAddedAccount(r.Context(), rt.Name(), acct, result)
	writeJSON(w, 200, result)
}

// oauthRuntime resolves a provider name to its OAuthRuntime, or writes an error.
func (s *Server) oauthRuntime(w http.ResponseWriter, name string) (provider.OAuthRuntime, bool) {
	rt, ok := s.o.runtimes.ByName(name)
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+name, "invalid_request_error").Body)
		return nil, false
	}
	or, ok := rt.(provider.OAuthRuntime)
	if !ok {
		writeJSON(w, 400, errBody(400, name+" 不支持扫码登录", "invalid_request_error").Body)
		return nil, false
	}
	return or, true
}

func (s *Server) adminProviderOAuthOptions(w http.ResponseWriter, r *http.Request) {
	or, ok := s.oauthRuntime(w, r.PathValue("name"))
	if !ok {
		return
	}
	writeJSON(w, 200, map[string]any{"options": or.OAuthOptions()})
}

func (s *Server) adminProviderOAuthBegin(w http.ResponseWriter, r *http.Request) {
	or, ok := s.oauthRuntime(w, r.PathValue("name"))
	if !ok {
		return
	}
	body, _ := readJSON(r)
	res, err := or.OAuthBegin(body)
	if err != nil {
		writeJSON(w, 502, errBody(502, err.Error(), "upstream_error").Body)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) adminProviderOAuthPoll(w http.ResponseWriter, r *http.Request) {
	or, ok := s.oauthRuntime(w, r.PathValue("name"))
	if !ok {
		return
	}
	body, _ := readJSON(r)
	loginID, _ := body["login_id"].(string)
	res, err := or.OAuthPoll(loginID)
	if err != nil {
		writeJSON(w, 502, errBody(502, err.Error(), "upstream_error").Body)
		return
	}
	if res["status"] == "ready" {
		account, _ := res["account"].(map[string]any)
		if r.PathValue("name") == "workbuddy" {
			account = res
		}
		s.verifyAddedAccount(r.Context(), r.PathValue("name"), account, res)
	}
	writeJSON(w, 200, res)
}

func (s *Server) adminProviderOAuthComplete(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	callback, ok := rt.(provider.OAuthCallbackRuntime)
	if !ok {
		writeAPIErr(w, errBody(400, "该渠道不支持手动回调", "invalid_request_error"))
		return
	}
	body, err := readJSON(r)
	if err != nil {
		writeAPIErr(w, errBody(400, "请求格式错误", "invalid_request_error"))
		return
	}
	if err = callback.OAuthComplete(str2(body["login_id"]), str2(body["callback_url"])); err != nil {
		writeAPIErr(w, errBody(400, err.Error(), "invalid_request_error"))
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// adminProviders returns a cross-provider summary for the overview cards.
func (s *Server) adminProviders(w http.ResponseWriter, r *http.Request) {
	list := []map[string]any{}
	rts := s.o.runtimes.Runtimes()
	sort.Slice(rts, func(i, j int) bool { return rts[i].Name() < rts[j].Name() })
	for _, rt := range rts {
		if ar, ok := rt.(provider.AdminRuntime); ok {
			list = append(list, runtimeSummary(rt.Name(), ar.AdminData(r.Context())))
		}
	}
	writeJSON(w, 200, map[string]any{"providers": list})
}

// adminProviderDetail returns one provider's full accounts + models + status.
func (s *Server) adminProviderDetail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	rt, ok := s.o.runtimes.ByName(name)
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+name, "invalid_request_error").Body)
		return
	}
	ar, ok := rt.(provider.AdminRuntime)
	if !ok {
		writeJSON(w, 200, map[string]any{"name": name, "ready": rt.Ready()})
		return
	}
	d := ar.AdminData(r.Context())
	contributions, err := s.o.db.ListContributions()
	if err != nil {
		writeAPIErr(w, errBody(503, "账号归属查询失败", "server_error"))
		return
	}
	users, err := s.o.db.ListUsers()
	if err != nil {
		writeAPIErr(w, errBody(503, "账号归属查询失败", "server_error"))
		return
	}
	names := map[int64]string{}
	for _, u := range users {
		names[u.ID] = u.Username
	}
	owners := map[string]store.Contribution{}
	for _, c := range contributions {
		owners[c.AccountUID] = c
	}
	checker, checkSupported := rt.(provider.AccountChecker)
	checkIDs := map[string]bool{}
	if checkSupported {
		for _, id := range checker.CheckAccountIDs() {
			checkIDs[id] = true
		}
	}
	rows := make([]map[string]any, 0, len(d.Accounts))
	for _, original := range d.Accounts {
		row := map[string]any{}
		for k, v := range original {
			row[k] = v
		}
		uid := str2(row["uid"])
		if uid == "" {
			uid = str2(row["id"])
		}
		if checkSupported && checkIDs[uid] {
			row["account_check_supported"] = true
			check, test := s.o.accountChecks.snapshot(rt, checker, uid)
			if check != nil {
				row["account_check"] = check
			}
			if test != nil {
				row["account_test"] = test
			}
		}
		if name == "qoder" {
			uid = "qoder:" + uid
		}
		if health, ok := s.o.accountHealth.snapshot(name, uid); ok {
			row["health"] = health
		}
		if c, ok := owners[uid]; ok {
			row["owner_username"] = names[c.UserID]
			row["owner_user_id"] = c.UserID
			row["contribution_status"] = c.Status
		}
		rows = append(rows, row)
	}
	d.Accounts = rows
	writeJSON(w, 200, adminDataToMap(name, d))
}

func (s *Server) adminProviderCheckin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	rt, ok := s.o.runtimes.ByName(name)
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+name, "invalid_request_error").Body)
		return
	}
	ci, ok := rt.(provider.Checkiner)
	if !ok {
		writeJSON(w, 400, errBody(400, name+" 不支持签到", "invalid_request_error").Body)
		return
	}
	res, err := ci.AdminCheckin(r.Context())
	if err != nil {
		writeJSON(w, 502, errBody(502, err.Error(), "upstream_error").Body)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) adminProviderCredits(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	rt, ok := s.o.runtimes.ByName(name)
	if !ok {
		writeJSON(w, 404, errBody(404, "未知供应商："+name, "invalid_request_error").Body)
		return
	}
	cr, ok := rt.(provider.CreditRefresher)
	if !ok {
		writeJSON(w, 400, errBody(400, name+" 不支持额度查询", "invalid_request_error").Body)
		return
	}
	res, err := cr.AdminRefreshCredits(r.Context())
	if err != nil {
		writeJSON(w, 502, errBody(502, err.Error(), "upstream_error").Body)
		return
	}
	writeJSON(w, 200, res)
}

// runtimeSummary reduces an AdminData to the overview-card fields.
func runtimeSummary(name string, d provider.AdminData) map[string]any {
	return map[string]any{
		"name": name, "display_name": d.DisplayName, "ready": d.Ready,
		"default": d.Default, "capabilities": d.Capabilities, "status": d.Status,
		"notes": d.Notes, "config_editor": d.ConfigEditor, "maintenance": d.Maintenance,
	}
}

// adminDataToMap is the full-detail shape (adds accounts + models).
func adminDataToMap(name string, d provider.AdminData) map[string]any {
	m := runtimeSummary(name, d)
	m["accounts"] = d.Accounts
	m["resources"] = d.Resources
	m["models"] = d.Models
	return m
}

// workbuddyAdmin builds the default provider's summary (detail=false) or full
// detail (detail=true) from the existing pool + models, matching the AdminData
// shape the runtimes emit so the frontend treats all providers uniformly.
func (s *Server) workbuddyAdmin(detail bool) map[string]any {
	d := s.o.wb.AdminData(context.Background())
	if detail {
		return adminDataToMap("workbuddy", d)
	}
	return runtimeSummary("workbuddy", d)
}
func (s *Server) runWorkbuddyCheckin(ctx context.Context) map[string]any {
	res, _ := s.o.wb.AdminCheckin(ctx)
	return res
}

func (s *Server) verifyAddedAccount(ctx context.Context, name string, account, result map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	verified := false
	switch name {
	case "workbuddy":
		if uid := str2(account["uid"]); uid != "" {
			verified = s.o.wb.Catalog.RefreshAccount(ctx, uid)
		}
	case "qoder":
		if rt, ok := s.o.runtimes.ByName(name); ok {
			if channel, ok := rt.(*qoder.Runtime); ok && str2(account["id"]) != "" {
				verified = channel.RefreshOwnedAccount(ctx, str2(account["id"])) == nil
			}
		}
	default:
		return
	}
	result["models_verified"] = verified
	if !verified {
		result["message"] = "账号已保存，模型目录尚未验证，请在模型页刷新目录，无需重启网关"
	}
}

func (s *Server) adminProviderDeviceAuthorization(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rt, ok := s.accountManager(w, r.PathValue("name"))
	if !ok {
		return
	}
	auth, ok := rt.(provider.DeviceAuthorizationRuntime)
	if !ok {
		writeAPIErr(w, errBody(400, "该渠道不支持设备授权", "invalid_request_error"))
		return
	}
	body, err := readJSON(r)
	if err != nil {
		writeAPIErr(w, errBody(400, "请求格式错误", "invalid_request_error"))
		return
	}
	action, _ := body["action"].(string)
	result, err := auth.DeviceAuthorization(r.Context(), action, body)
	if err != nil {
		writeAPIErr(w, errBody(400, err.Error(), "authorization_error"))
		return
	}
	writeJSON(w, 200, result)
}
