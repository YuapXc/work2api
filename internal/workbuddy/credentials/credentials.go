// Package credentials reads local CodeBuddy/WorkBuddy auth files and manages
// token refresh. Ported from workbuddy_one/credentials.py.
package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"work2api/internal/core/provider"
	"work2api/internal/statebackup"

	"work2api/internal/workbuddy/httpclient"
	"work2api/internal/workbuddy/profiles"
	"work2api/internal/workbuddy/siterouting"
)

// AuthDirsFunc resolves the directories scanned for *.info files. Overridable
// for tests. authDir, when non-empty, wins outright.
func AuthDirs(authDir, projectAuthsDir string) []string {
	if authDir != "" {
		return []string{authDir}
	}
	var dirs []string
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, filepath.Join(home, "Library", "Application Support", "CodeBuddyExtension", "Data", "Public", "auth"))
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			local = filepath.Join(home, "AppData", "Local")
		}
		dirs = append(dirs, filepath.Join(local, "CodeBuddyExtension", "Data", "Public", "auth"))
	default:
		xdg := os.Getenv("XDG_DATA_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".local", "share")
		}
		dirs = append(dirs, filepath.Join(xdg, "CodeBuddyExtension", "Data", "Public", "auth"))
	}
	if projectAuthsDir != "" {
		dirs = append(dirs, projectAuthsDir)
	}
	return dirs
}

// FindAuthFiles returns all *.info auth files across the auth dirs.
func FindAuthFiles(authDir, projectAuthsDir string) []string {
	var found []string
	for _, d := range AuthDirs(authDir, projectAuthsDir) {
		info, err := os.Stat(d)
		if err != nil || !info.IsDir() {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(d, "*.info"))
		sort.Strings(matches)
		found = append(found, matches...)
	}
	return found
}

// Session is the decoded auth file: {auth:{...}, account:{...}}.
type Session struct {
	Auth    map[string]any `json:"auth"`
	Account map[string]any `json:"account"`
	// raw preserves unknown top-level fields on write-back.
	raw map[string]any
}

// Manager manages one account's credentials: read, expiry, refresh, write-back.
type Manager struct {
	authGuard       *provider.MaintenanceGuard
	authKey         string
	path            string
	client          *http.Client
	mu              sync.Mutex
	cached          *Session
	mtime           time.Time
	retired         bool
	flight          *refreshTask
	deniedToken     [32]byte
	deniedAt        time.Time
	deniedErr       error
	aheadAt         time.Time
	aheadFailures   int
	aheadIdentity   [32]byte
	pendingBase     []byte
	revokedIdentity string
	refusal         renewalRefusal
}

type refreshTask struct {
	proactive bool
	done      chan struct{}
	err       error
	cancel    context.CancelFunc
}

var ErrLoginRequired = errors.New("账号登录态失效，请重新授权")

// Only the caller that initiated a newly revoked refresh receives this marker.
var ErrNewRevocation = fmt.Errorf("%w", ErrLoginRequired)
var ErrCredentialsChanged = errors.New("账号凭据已变更，请重试")

// NewManager returns a credential manager for one *.info file.
func NewManager(path string) *Manager {
	return &Manager{
		path:   path,
		client: httpclient.New(15 * time.Second), // no proxy (mirrors trust_env=False)
	}
}

// Path returns the auth file path (used to classify account source).
func (m *Manager) Path() string { return m.path }

func (m *Manager) RevocationPath() string { return m.path + ".revoked" }

// Retire prevents an in-flight manager from recreating a deleted auth file.
func (m *Manager) Retire(removeFile bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retired = true
	if m.flight != nil {
		m.flight.cancel()
	}
	if removeFile {
		var failures []error
		for _, path := range []string{m.path, m.path + ".tmp", m.RevocationPath()} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	return nil
}

func (m *Manager) readRaw() (*Session, error) {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	s := &Session{raw: raw}
	if a, ok := raw["auth"].(map[string]any); ok {
		normalizeExpiry(a)
		s.Auth = a
	} else {
		s.Auth = map[string]any{}
	}
	if a, ok := raw["account"].(map[string]any); ok {
		s.Account = a
	} else {
		s.Account = map[string]any{}
	}
	return s, nil
}

func (m *Manager) loadIfStale() {
	info, err := os.Stat(m.path)
	if err != nil {
		if os.IsNotExist(err) && m.pendingBase != nil {
			m.cached, m.pendingBase = nil, nil
		}
		return
	}
	if m.cached == nil || !info.ModTime().Equal(m.mtime) {
		if s, err := m.readRaw(); err == nil {
			if m.pendingBase != nil {
				disk, _ := json.Marshal(s.raw)
				if bytes.Equal(disk, m.pendingBase) {
					m.mtime = info.ModTime()
					return
				}
			}
			m.pendingBase = nil
			m.cached = s
			m.mtime = info.ModTime()
			m.reconcileRevokedMarker(s)
		}
	}
}

type revokedMarker struct {
	Version  int       `json:"version"`
	Identity string    `json:"identity"`
	FirstAt  time.Time `json:"first_at"`
}

func (m *Manager) reconcileRevokedMarker(session *Session) {
	if m.revokedIdentity != "" && m.revokedIdentity == maintenanceIdentity(session) {
		return
	}
	m.revokedIdentity = ""
	data, err := os.ReadFile(m.RevocationPath())
	if err != nil {
		return
	}
	var marker revokedMarker
	if json.Unmarshal(data, &marker) == nil && marker.Version == 1 && marker.Identity == maintenanceIdentity(session) {
		m.revokedIdentity = marker.Identity
		return
	}
	_ = os.Remove(m.RevocationPath())
}

func writeRevokedMarker(destination string, marker revokedMarker) error {
	if existing, err := os.ReadFile(destination); err == nil {
		var saved revokedMarker
		if json.Unmarshal(existing, &saved) == nil && saved.Version == marker.Version && saved.Identity == marker.Identity {
			return nil
		}
	}
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(destination), ".workbuddy-revoked-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, destination)
}

func (m *Manager) rememberRevoked(session *Session) {
	identity := maintenanceIdentity(session)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retired || m.cached == nil || maintenanceIdentity(m.cached) != identity {
		return
	}
	m.revokedIdentity = identity
	current, err := m.readRaw()
	if err != nil || maintenanceIdentity(current) != identity {
		return
	}
	marker := revokedMarker{Version: 1, Identity: identity, FirstAt: time.Now().UTC()}
	if err := writeRevokedMarker(m.RevocationPath(), marker); err != nil {
		log.Printf("WorkBuddy 已确认刷新凭据撤销，但无法保存本地状态标记")
	}
}

func (m *Manager) session() (*Session, error) {
	m.loadIfStale()
	if m.cached == nil {
		return nil, errors.New("无法读取 auth 文件：" + m.path)
	}
	return m.cached, nil
}

func normalizeExpiry(a map[string]any) {
	for _, key := range []string{"expiresAt", "refreshExpiresAt"} {
		if v, ok := a[key].(float64); ok && v > 0 && v < 1e11 {
			a[key] = v * 1000
		}
	}
}

func (m *Manager) isExpired() bool {
	s, err := m.session()
	if err != nil {
		return true
	}
	var expiresAt float64
	if v, ok := s.Auth["expiresAt"].(float64); ok {
		expiresAt = v
	}
	return float64(time.Now().UnixMilli()) >= (expiresAt - 60_000)
}

func tokenTimes(token any) (issued, expires float64) {
	text, _ := token.(string)
	parts := strings.Split(text, ".")
	if len(parts) != 3 || len(parts[1]) > 32768 {
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return
	}
	var claims struct{ Iat, Exp float64 }
	if json.Unmarshal(raw, &claims) == nil {
		return claims.Iat, claims.Exp
	}
	return
}

func (m *Manager) desktop(s *Session) bool {
	return s.raw["kind"] == "desktop" || s.raw["source"] == "desktop" || strings.Contains(strings.ToLower(filepath.ToSlash(m.path)), "/codebuddyextension/data/public/auth/")
}

func (m *Manager) refreshAhead(s *Session) bool {
	if m.desktop(s) {
		return false
	}
	issued, expires := tokenTimes(s.Auth["accessToken"])
	now := float64(time.Now().Unix())
	if issued <= 0 || expires-issued < 20*86400 || issued > now || expires <= now {
		return false
	}
	token, _ := s.Auth["accessToken"].(string)
	identity := sha256.Sum256([]byte(token))
	if m.aheadIdentity != identity {
		m.aheadIdentity, m.aheadFailures, m.aheadAt = identity, 0, time.Time{}
	}
	return !time.Now().Before(m.aheadAt) && (expires-now <= 10*86400 || now-issued >= 86400)
}

// Profile returns the current credential's profile (falls back to default).
func (m *Manager) Profile() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.session()
	if err != nil {
		return siterouting.DefaultProfile
	}
	p, err := siterouting.ProfileForAuth(s.Auth)
	if err != nil {
		return siterouting.DefaultProfile
	}
	return p
}

// Endpoint returns the current credential's upstream entry.
func (m *Manager) Endpoint() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.session()
	if err != nil {
		ep, _ := siterouting.EndpointForProfile(siterouting.DefaultProfile)
		return ep
	}
	ep, err := siterouting.EndpointForAuth(s.Auth)
	if err != nil {
		ep, _ = siterouting.EndpointForProfile(siterouting.DefaultProfile)
	}
	return ep
}

var errRefreshDeferred = errors.New("授权续期暂未通过，请稍后重试")

var ErrRenewalPaused = errors.New("账号连续续期失败，已暂停续期，请重新授权")
var renewalID = regexp.MustCompile(`[0-9a-f-]*[0-9][0-9a-f-]*`)

type renewalRejected struct {
	renewed bool
	words   [32]byte
}

func refusalReason(data map[string]any, code string) *renewalRejected {
	detail, _ := data["error"].(map[string]any)
	reason := code
	for _, v := range []any{data["msg"], data["message"], data["error_description"], detail["message"], data["error"]} {
		if s, ok := v.(string); ok && s != "" {
			reason = renewalID.ReplaceAllString(strings.ToLower(s), "#")
			break
		}
	}
	return &renewalRejected{words: sha256.Sum256([]byte(reason))}
}

func (*renewalRejected) Error() string { return errRefreshDeferred.Error() }

type renewalRefusal struct {
	identity    string
	kind        renewalRejected
	same, total int
	until       time.Time
	denied      bool
}

func (r renewalRefusal) stopped() bool { return r.same >= 6 || r.total >= 12 }

func (r renewalRefusal) active() bool {
	return r.stopped() || time.Now().Before(r.until)
}
func (r *renewalRefusal) fail(identity string, kind renewalRejected) {
	if r.kind != kind {
		r.same = 0
	}
	r.identity, r.kind = identity, kind
	r.same++
	r.total++
	r.until = time.Now().Add(time.Minute << min(4, r.total-1))
}

// Only a request using the current access token may affect its renewal backoff.
func (m *Manager) ObserveAccess(bearer string, renewedRejected bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retired || m.cached == nil || bearer == "" || m.cached.Auth["accessToken"] != strings.TrimPrefix(bearer, "Bearer ") {
		return
	}
	if !renewedRejected {
		m.refusal.denied = false
		if m.refusal.kind.renewed {
			m.refusal = renewalRefusal{}
		}
		return
	}
	if !m.refusal.active() {
		m.refusal.fail(maintenanceIdentity(m.cached), renewalRejected{renewed: true})
		m.refusal.denied = true
	}
}

var errRefreshUnchanged = errors.New("上游未返回新的凭据")

func refreshRevoked(status int, data map[string]any, body []byte) bool {
	if status == 429 || status >= 500 {
		return false
	}
	denied := data["code"] == float64(12153) || data["code"] == "12153"
	if status < 400 && data["data"] != nil && (data["code"] == nil || data["code"] == float64(0)) {
		return false
	}
	matches := func(value any) bool {
		s, _ := value.(string)
		s = strings.ToLower(s)
		return strings.Contains(s, "invalid_grant") || (status == 401 || denied) && strings.Contains(s, "revoked") && !strings.Contains(s, "not revoked")
	}
	if data == nil {
		return status >= 400 && !json.Valid(body) && matches(string(body))
	}
	detail, _ := data["error"].(map[string]any)
	for _, key := range []string{"code", "error", "message", "msg", "error_description"} {
		if matches(data[key]) || matches(detail[key]) {
			return true
		}
	}
	return false
}

func (m *Manager) refreshContext(ctx context.Context, force bool) error {
	m.mu.Lock()
	if m.retired {
		m.mu.Unlock()
		return errors.New("账号已移除")
	}
	if m.pendingBase != nil {
		err := m.saveRenewedLocked(m.cached)
		if err != nil || !force || m.pendingBase != nil {
			m.mu.Unlock()
			return err
		}
	}
	s, err := m.session()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	original, err := json.Marshal(s.raw)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	// Work on a private snapshot; network waits never hold the manager mutex.
	var raw map[string]any
	if err := json.Unmarshal(original, &raw); err != nil {
		m.mu.Unlock()
		return err
	}
	snapshot := &Session{raw: raw}
	snapshot.Auth, _ = raw["auth"].(map[string]any)
	snapshot.Account, _ = raw["account"].(map[string]any)
	if snapshot.Auth == nil {
		snapshot.Auth = map[string]any{}
	}
	if snapshot.Account == nil {
		snapshot.Account = map[string]any{}
	}
	s = snapshot
	m.mu.Unlock()
	headers := profiles.CredentialHeaders(s.Auth, profiles.Account(s.Account))
	refreshToken, _ := s.Auth["refreshToken"].(string)
	headers["X-Refresh-Token"] = refreshToken
	headers["X-Auth-Refresh-Source"] = "plugin"
	url, err := siterouting.RefreshURLForAuth(s.Auth)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(body) > 1<<20 {
		return errors.New("刷新 token 响应过大")
	}
	var data map[string]any
	decodeErr := json.Unmarshal(body, &data)
	code, _ := data["code"].(float64)
	revoked := refreshRevoked(resp.StatusCode, data, body)
	if resp.StatusCode == 401 || revoked || code == 11140 || code == 12153 || data["code"] == "12153" {
		err := m.reissued(ctx, s, true)
		if revoked && errors.Is(err, ErrLoginRequired) {
			m.rememberRevoked(s)
		}
		if revoked || code == 11140 || !errors.Is(err, ErrLoginRequired) {
			return err
		}
	}
	reason, _ := data["code"].(string)
	if code != 0 {
		reason = itoa(int(code))
	}
	status := resp.StatusCode
	if reason == "12153" || reason == "10000" || status < 500 && status != 408 && status != 425 && status != 429 &&
		(status >= 400 || reason != "" && reason != "0") {
		return refusalReason(data, reason)
	}
	if decodeErr != nil {
		return errors.New("刷新 token 失败（非 JSON 响应）")
	}
	if resp.StatusCode >= 400 {
		return errors.New("刷新 token 失败（HTTP " + itoa(resp.StatusCode) + "）")
	}
	if code, _ := data["code"].(float64); code != 0 || data["data"] == nil {
		return errors.New("刷新 token 失败")
	}
	newAuth, _ := data["data"].(map[string]any)
	if token, _ := newAuth["accessToken"].(string); token == "" {
		return errors.New("刷新 token 失败：空 data")
	}
	if empty(newAuth["refreshToken"]) {
		newAuth["refreshToken"] = s.Auth["refreshToken"]
	}
	if empty(newAuth["domain"]) {
		newAuth["domain"] = s.Auth["domain"]
	}
	if enterprise, ok := s.Auth["enterpriseId"]; ok && empty(newAuth["enterpriseId"]) {
		newAuth["enterpriseId"] = enterprise
	}
	previousEnterprise, previousKnown := profiles.EnterpriseIdentity(s.Auth, s.Account)
	renewedEnterprise, renewedKnown := profiles.EnterpriseIdentity(newAuth, s.Account)
	if previousKnown && renewedKnown && previousEnterprise != renewedEnterprise {
		return ErrCredentialsChanged
	}
	if empty(newAuth["tokenType"]) {
		newAuth["tokenType"] = s.Auth["tokenType"]
	}
	now := time.Now().UnixMilli()
	normalizeExpiry(newAuth)
	newAuth["lastRefreshTime"] = now
	if empty(newAuth["expiresAt"]) {
		if in, ok := newAuth["expiresIn"].(float64); ok {
			newAuth["expiresAt"] = float64(now) + in*1000
		}
	}
	if empty(newAuth["refreshExpiresAt"]) {
		if in, ok := newAuth["refreshExpiresIn"].(float64); ok {
			newAuth["refreshExpiresAt"] = float64(now) + in*1000
		} else if _, exp := tokenTimes(newAuth["refreshToken"]); exp > 0 {
			newAuth["refreshExpiresAt"] = exp * 1000
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retired {
		return errors.New("账号已移除")
	}
	// A re-import, deletion or desktop credential rotation must win over an old response.
	current, err := m.readRaw()
	if err != nil {
		return err
	}
	currentRaw, err := json.Marshal(current.raw)
	if err != nil {
		return err
	}
	if !bytes.Equal(currentRaw, original) {
		return ErrCredentialsChanged
	}
	changed := false
	for _, key := range []string{"accessToken", "refreshToken", "domain", "tokenType"} {
		before, _ := s.Auth[key].(string)
		after, _ := newAuth[key].(string)
		changed = changed || before != after
	}
	if !changed {
		return errRefreshUnchanged
	}
	s.Auth = newAuth
	s.raw["auth"] = newAuth
	m.pendingBase = original
	m.cached = s
	return m.saveRenewedLocked(s)
}

func (m *Manager) saveRenewedLocked(s *Session) error {
	out, err := json.MarshalIndent(s.raw, "", "  ")
	if err != nil {
		return err
	}
	for range 3 {
		current, err := m.readRaw()
		if os.IsNotExist(err) {
			m.cached, m.pendingBase = nil, nil
			return ErrCredentialsChanged
		}
		if err != nil {
			continue
		}
		disk, _ := json.Marshal(current.raw)
		if !bytes.Equal(disk, m.pendingBase) {
			m.cached, m.pendingBase = current, nil
			return ErrCredentialsChanged
		}
		file, err := os.CreateTemp(filepath.Dir(m.path), ".workbuddy-renewal-*")
		if err != nil {
			continue
		}
		_, err = file.Write(out)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(file.Name(), m.path)
		}
		if err != nil {
			_ = os.Remove(file.Name())
			continue
		}
		m.pendingBase = nil
		if info, err := os.Stat(m.path); err == nil {
			m.mtime = info.ModTime()
		}
		return nil
	}
	log.Printf("WorkBuddy 续期已生效，凭据文件保存失败，将在下次使用时重试")
	return nil
}

func (m *Manager) reissued(ctx context.Context, old *Session, wait bool) error {
	uid, _ := old.Account["uid"].(string)
	if uid == "" {
		return ErrLoginRequired
	}
	profile, _ := siterouting.ProfileForAuth(old.Auth)
	enterprise, known := profiles.EnterpriseIdentity(old.Auth, old.Account)
	for _, delay := range []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond} {
		if delay > 0 && !wait {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		m.mu.Lock()
		if m.retired {
			m.mu.Unlock()
			return ErrCredentialsChanged
		}
		current, err := m.readRaw()
		if err == nil {
			newProfile, _ := siterouting.ProfileForAuth(current.Auth)
			access, _ := current.Auth["accessToken"].(string)
			expires, _ := current.Auth["expiresAt"].(float64)
			currentEnterprise, currentKnown := profiles.EnterpriseIdentity(current.Auth, current.Account)
			if current.Account["uid"] == uid && currentEnterprise == enterprise && currentKnown == known &&
				newProfile == profile && access != "" && access != old.Auth["accessToken"] && expires > float64(time.Now().UnixMilli()) {
				m.cached, m.pendingBase = current, nil
				if info, err := os.Stat(m.path); err == nil {
					m.mtime = info.ModTime()
				}
				m.mu.Unlock()
				return nil
			}
		}
		m.mu.Unlock()
	}
	return ErrLoginRequired
}

// encryptedToken reports whether auth stores accessToken as CodeBuddy's
// at-rest encrypted envelope ({"$wbEncrypted":1,"envelope":"..."}) rather than a
// plaintext string. The newer CodeBuddy desktop encrypts the local Tencent
// (domestic) token this way; we cannot decrypt it (the key lives in the
// extension), so such a credential is unusable until re-imported in plaintext
// (e.g. via WebUI OAuth login, which is how intl accounts already work).
func encryptedToken(auth map[string]any) bool {
	if m, ok := auth["accessToken"].(map[string]any); ok {
		if _, enc := m["$wbEncrypted"]; enc {
			return true
		}
	}
	return false
}

// ensureFresh shares a bounded refresh, while each waiter retains its own
// cancellation. The task owns a backup lease until its atomic write completes.
func (m *Manager) ensureFresh(ctx context.Context, force bool, rejected ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.retired {
		m.mu.Unlock()
		return errors.New("账号已移除")
	}
	s, sessionErr := m.session()
	if sessionErr != nil {
		m.mu.Unlock()
		return sessionErr
	} else if encryptedToken(s.Auth) {
		m.mu.Unlock()
		return ErrLoginRequired
	}
	identity := maintenanceIdentity(s)
	if identity == m.revokedIdentity {
		m.mu.Unlock()
		return ErrLoginRequired
	}
	guard, key := m.authGuard, m.authKey
	if guard != nil && guard.State(key, identity).NeedsLogin {
		m.mu.Unlock()
		return ErrLoginRequired
	}
	if m.refusal.identity != identity {
		m.refusal = renewalRefusal{}
	}
	task := m.flight
	owner := task == nil
	var rejectedHash [32]byte
	if len(rejected) > 0 {
		token, _ := s.Auth["accessToken"].(string)
		if token != rejected[0] {
			m.mu.Unlock()
			return nil
		}
		rejectedHash = sha256.Sum256([]byte(rejected[0] + "\x00" + identity))
		if task == nil && m.deniedToken == rejectedHash && time.Since(m.deniedAt) < 30*time.Second {
			err := m.deniedErr
			m.mu.Unlock()
			return err
		}
	}
	early := !force && !m.isExpired()
	if task == nil && early && m.pendingBase == nil && !m.refreshAhead(s) {
		m.mu.Unlock()
		return nil
	}
	if task == nil && m.pendingBase == nil && m.refusal.active() {
		blocked := m.refusal.stopped()
		if blocked && !early {
			m.refusal.denied = true
		}
		m.mu.Unlock()
		if early {
			return nil
		}
		if blocked {
			return ErrRenewalPaused
		}
		return errRefreshDeferred
	}
	if task == nil {
		sharedCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		task = &refreshTask{done: make(chan struct{}), cancel: cancel, proactive: early}
		m.flight = task
		oldToken, _ := s.Auth["accessToken"].(string)
		if len(rejected) > 0 {
			m.deniedToken = rejectedHash
			m.deniedAt = time.Now()
			m.deniedErr = errors.New("凭据续期暂不可用")
		}
		leave := statebackup.Enter()
		go func() {
			defer leave()
			defer cancel()
			err := m.refreshContext(sharedCtx, force)
			m.mu.Lock()
			currentAccess := ""
			if m.cached != nil {
				currentAccess, _ = m.cached.Auth["accessToken"].(string)
			}
			sameAccess := currentAccess == oldToken
			var refused *renewalRejected
			if m.cached != nil && maintenanceIdentity(m.cached) == identity && errors.As(err, &refused) {
				m.refusal.fail(identity, *refused)
				if m.refusal.stopped() && !early {
					m.refusal.denied = true
					err = ErrRenewalPaused
				}
			} else if err == nil && m.cached != nil {
				if len(rejected) > 0 && m.refusal.kind.renewed {
					m.refusal.identity = maintenanceIdentity(m.cached)
					m.refusal.until = time.Time{}
				} else {
					m.refusal = renewalRefusal{}
				}
			}
			if early {
				if err != nil || sameAccess {
					m.aheadFailures = min(m.aheadFailures+1, 6)
					m.aheadAt = time.Now().Add(min(time.Minute*time.Duration(1<<uint(m.aheadFailures-1)), 30*time.Minute))
				} else {
					m.aheadFailures, m.aheadAt = 0, time.Time{}
				}
			}
			revoked := m.revokedIdentity == identity
			if early && err != nil && !revoked && sameAccess && !m.isExpired() && !errors.Is(err, errRefreshUnchanged) {
				log.Printf("WorkBuddy 提前续期失败，继续使用当前有效凭据并延后重试（%T）", err)
			}
			if (!early || revoked) && guard != nil && errors.Is(err, ErrLoginRequired) {
				if current, e := m.session(); e == nil && maintenanceIdentity(current) == identity {
					guard.Observe(key, identity, "authorization_expired", true)
				}
			}
			if len(rejected) > 0 && err == nil && sameAccess {
				err = errRefreshUnchanged
			}
			task.err = err
			if len(rejected) > 0 && m.deniedToken == rejectedHash {
				m.deniedErr = err
			}
			m.flight = nil
			close(task.done)
			m.mu.Unlock()
		}()
	}
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-task.done:
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(rejected) > 0 && task.err == nil {
			m.mu.Lock()
			sameAccess := m.cached != nil && m.cached.Auth["accessToken"] == rejected[0]
			m.mu.Unlock()
			if sameAccess {
				return errRefreshUnchanged
			}
		}
		canKeepAccess := len(rejected) == 0 && errors.Is(task.err, errRefreshUnchanged) ||
			early && task.proactive && task.err != nil && !errors.Is(task.err, ErrCredentialsChanged)
		if canKeepAccess {
			m.mu.Lock()
			usable := !m.retired && !m.isExpired() && (m.revokedIdentity == "" || m.cached != nil && maintenanceIdentity(m.cached) != m.revokedIdentity)
			m.mu.Unlock()
			if usable {
				return nil
			}
		}
		if owner && errors.Is(task.err, ErrLoginRequired) {
			m.mu.Lock()
			revoked := m.revokedIdentity == identity && !m.retired
			m.mu.Unlock()
			if revoked {
				return ErrNewRevocation
			}
		}
		return task.err
	}
}

func (m *Manager) GetHeaders() (map[string]string, error) {
	return m.GetHeadersContext(context.Background())
}
func (m *Manager) GetHeadersContext(ctx context.Context) (map[string]string, error) {
	return m.headersContext(ctx, false)
}

// Share the existing cancellable/CAS-safe refresh flight after billing rejects
// an otherwise locally fresh access token.
func (m *Manager) RefreshBillingAuthorization(ctx context.Context, rejected ...string) error {
	return m.ensureFresh(ctx, true, rejected...)
}
func (m *Manager) GetChatHeaders() (map[string]string, error) {
	return m.GetChatHeadersContext(context.Background())
}
func (m *Manager) GetChatHeadersContext(ctx context.Context) (map[string]string, error) {
	return m.headersContext(ctx, true)
}
func (m *Manager) headersContext(ctx context.Context, chat bool) (map[string]string, error) {
	if err := m.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.retired {
		return nil, errors.New("账号已移除")
	}
	s, err := m.session()
	if err != nil {
		return nil, err
	}
	if encryptedToken(s.Auth) {
		return nil, ErrLoginRequired
	}
	if chat {
		return profiles.ChatHeaders(s.Auth, profiles.Account(s.Account)), nil
	}
	return profiles.CredentialHeaders(s.Auth, profiles.Account(s.Account)), nil
}

// CatalogHeaders returns model-catalog request headers.
func (m *Manager) CatalogHeaders() (map[string]string, error) {
	return m.CatalogHeadersContext(context.Background())
}
func (m *Manager) CatalogHeadersContext(ctx context.Context) (map[string]string, error) {
	if err := m.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.session()
	if err != nil {
		return nil, err
	}
	return profiles.CatalogHeaders(s.Auth, profiles.Account(s.Account)), nil
}

// Keepalive forces a token refresh. Returns true on success.
func (m *Manager) Keepalive() bool {
	return m.KeepaliveContext(context.Background())
}

func (m *Manager) KeepaliveContext(ctx context.Context) bool {
	return m.ensureFresh(ctx, true) == nil
}
func (m *Manager) KeepaliveErrorContext(ctx context.Context) error { return m.ensureFresh(ctx, true) }

// Fingerprint only the actual authorization material; timestamps/alias edits
// must not restart failed maintenance. Never expose this value to clients.
func (m *Manager) MaintenanceIdentity() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.session()
	if err != nil {
		return "", err
	}
	return maintenanceIdentity(s), nil
}

// RawSession returns the full auth file content.
func (m *Manager) RawSession() (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session()
}

func AccountNickname(auth, account map[string]any) string {
	if id, _ := profiles.EnterpriseIdentity(auth, account); id != "" {
		for _, key := range []string{"displayName", "enterpriseUserName"} {
			if name, _ := account[key].(string); strings.TrimSpace(name) != "" {
				return strings.TrimSpace(name)
			}
		}
	}
	name, _ := account["nickname"].(string)
	return name
}

// Summary returns display fields for the account.
func (m *Manager) Summary() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.session()
	if err != nil {
		return map[string]any{}
	}
	host := ""
	if endpoint, e := siterouting.EndpointForAuth(s.Auth); e == nil {
		if name := strings.TrimPrefix(endpoint, "https://"); siterouting.CloudHostedDomain(name) {
			host = name
		}
	}
	return map[string]any{
		"uid":             s.Account["uid"],
		"nickname":        AccountNickname(s.Auth, s.Account),
		"enterprise_host": host,
		"enterprise_id":   s.Account["enterpriseId"],
		"token_expired":   m.isExpired(),
	}
}

func empty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	default:
		return false
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// A bare edge denial is not evidence that a browser refresh token should be spent.
var ErrAuthorizationKept = errors.New("上游未接受本次授权，已保留当前登录状态")

func (m *Manager) RecoverBareAuthorization(ctx context.Context, bearer string) error {
	m.mu.Lock()
	old := m.cached
	if old == nil || m.retired {
		m.mu.Unlock()
		return ErrCredentialsChanged
	}
	if old.Auth["accessToken"] != strings.TrimPrefix(bearer, "Bearer ") {
		m.mu.Unlock()
		return nil
	}
	protect := !m.desktop(old) && !empty(old.Auth["refreshToken"])
	m.mu.Unlock()
	if !protect {
		return m.RecoverChatAuthorization(ctx, bearer)
	}
	err := m.reissued(ctx, old, false)
	if errors.Is(err, ErrLoginRequired) {
		return ErrAuthorizationKept
	}
	return err
}

// RecoverChatAuthorization refreshes only the generation rejected by a real
// chat HTTP401. Concurrent callers join the shared billing/chat refresh flight.
func (m *Manager) RecoverChatAuthorization(ctx context.Context, rejectedBearer string) error {
	token := strings.TrimPrefix(rejectedBearer, "Bearer ")
	if token == "" {
		return errors.New("缺少被拒绝的凭据")
	}
	return m.ensureFresh(ctx, true, token)
}

func (m *Manager) SupportsTranscription() bool { return strings.HasPrefix(m.Profile(), "cn-") }

// ChatIdentityPreview constructs headers locally; no expiry refresh or request is made.
func (m *Manager) ChatIdentityPreview() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retired {
		return nil, errors.New("账号已移除")
	}
	session, err := m.session()
	if err != nil {
		return nil, errors.New("本地授权文件不可读取")
	}
	profile, err := siterouting.ProfileForAuth(session.Auth)
	if err != nil {
		return nil, errors.New("账号出站身份不可识别")
	}
	endpoint, err := siterouting.EndpointForAuth(session.Auth)
	if err != nil {
		return nil, err
	}
	headers := profiles.ChatHeaders(session.Auth, profiles.Account(session.Account))
	safe := map[string]string{}
	for _, name := range []string{"User-Agent", "X-IDE-Type", "X-IDE-Name", "X-IDE-Version", "x-stainless-arch", "x-stainless-os", "x-stainless-lang", "x-stainless-package-version", "x-stainless-runtime", "x-stainless-runtime-version"} {
		if value := headers[name]; value != "" {
			safe[name] = value
		}
	}
	present := map[string]bool{}
	for _, name := range []string{"Authorization", "X-Device-Token", "X-User-Id", "X-Enterprise-Id", "X-Request-ID", "X-Conversation-ID", "X-Conversation-Request-ID", "X-Conversation-Message-ID"} {
		present[name] = headers[name] != ""
	}
	if token, _ := session.Auth["accessToken"].(string); strings.TrimSpace(token) == "" || encryptedToken(session.Auth) {
		present["Authorization"] = false
	}
	return map[string]any{"profile": profile, "endpoint": endpoint + "/v2/chat/completions", "headers": safe, "present": present, "local_only": true}, nil
}

func (m *Manager) SupportsSpeech() bool { return true }
