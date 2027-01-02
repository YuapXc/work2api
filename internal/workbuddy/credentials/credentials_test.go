package credentials

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/statebackup"
	"work2api/internal/workbuddy/httpclient"
)

type refreshTransport func(*http.Request) (*http.Response, error)

func (f refreshTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func writeTestCredential(t *testing.T, path, token string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"auth":    map[string]any{"accessToken": token, "refreshToken": "refresh-1", "expiresAt": 1, "domain": "www.workbuddy.cn"},
		"account": map[string]any{"uid": "test", "nickname": "alias"}, "preserved": "top-level",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSecondsAndMilliseconds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.info")
	expiry := time.Now().Add(time.Hour).Unix()
	for _, value := range []int64{expiry, expiry * 1000} {
		data := fmt.Sprintf(`{"auth":{"expiresAt":%d,"refreshExpiresAt":%d}}`, value, value)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		m := NewManager(path)
		s, err := m.readRaw()
		if err != nil || s.Auth["refreshExpiresAt"] != float64(expiry*1000) || m.isExpired() {
			t.Fatal(value, err)
		}
	}
}

func TestChatIdentityPreviewIsOfflineAndRedacted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "preview.info")
	writeTestCredential(t, path, "private-access-token")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]any
	if err = json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	fixture["auth"].(map[string]any)["deviceToken"] = "private-device-token"
	data, err = json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(path)
	m.client = &http.Client{Transport: refreshTransport(func(*http.Request) (*http.Response, error) {
		t.Error("offline preview attempted a network request")
		return nil, errors.New("no network")
	})}
	preview, err := m.ChatIdentityPreview()
	if err != nil || preview["local_only"] != true || preview["endpoint"] == "" {
		t.Fatal(preview, err)
	}
	raw, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-access-token", "private-device-token", "refresh-1", path, `"alias"`, `"test"`} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("identity preview leaked private data")
		}
	}
	if present, ok := preview["present"].(map[string]bool); !ok || !present["Authorization"] || !present["X-Device-Token"] {
		t.Fatal("credential presence missing", preview)
	}
	if err := m.Retire(false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ChatIdentityPreview(); err == nil {
		t.Fatal("removed account still has an identity preview")
	}
}

func refreshResponse(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}
}

func TestRefreshRefusalAdoptsOtherProcessToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.info")
	writeTestCredential(t, path, "expired")
	m := NewManager(path)
	var sends int
	m.client = &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
		sends++
		doc := map[string]any{"auth": map[string]any{"accessToken": "new-access", "refreshToken": "new-refresh", "expiresAt": time.Now().Add(time.Hour).UnixMilli(), "domain": "www.workbuddy.cn"}, "account": map[string]any{"uid": "test"}}
		raw, _ := json.Marshal(doc)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Error(err)
		}
		resp := refreshResponse(r, "{}")
		resp.StatusCode = 401
		return resp, nil
	})}
	headers, err := m.GetChatHeadersContext(t.Context())
	if err != nil || !strings.Contains(headers["Authorization"], "new-access") || sends != 1 {
		t.Fatal("concurrent refresh not adopted", err, sends)
	}
}

func TestRevokedRefreshTokenIsNotUsedAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revoked.info")
	writeTestCredential(t, path, "old")
	m := NewManager(path)
	var attempts atomic.Int32
	m.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return refreshResponse(req, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`), nil
	})}
	for i := range 2 {
		if _, err := m.GetChatHeadersContext(t.Context()); !errors.Is(err, ErrLoginRequired) || errors.Is(err, ErrNewRevocation) != (i == 0) {
			t.Fatal(err)
		}
	}
	if attempts.Load() != 1 {
		t.Fatalf("revoked refresh repeated: %d", attempts.Load())
	}
	marker, err := os.ReadFile(m.RevocationPath())
	var saved revokedMarker
	if err != nil || json.Unmarshal(marker, &saved) != nil || saved.FirstAt.IsZero() || strings.Contains(string(marker), "refresh-1") || strings.Contains(string(marker), `"old"`) {
		t.Fatalf("invalid revocation marker: %v", err)
	}
	mode, err := os.Stat(m.RevocationPath())
	if err != nil || runtime.GOOS != "windows" && mode.Mode().Perm() != 0600 {
		t.Fatalf("unsafe revocation marker mode: %v %v", mode, err)
	}
	restarted := NewManager(path)
	restarted.client = m.client
	if !restarted.AuthorizationInvalid() {
		t.Fatal("revoked credential eligible for selection after restart")
	}
	if _, err := restarted.GetChatHeadersContext(t.Context()); !errors.Is(err, ErrLoginRequired) || attempts.Load() != 1 {
		t.Fatalf("restart resent revoked credential: %v attempts=%d", err, attempts.Load())
	}
	old, _ := restarted.RawSession()
	writeTestCredential(t, path, "reauthorized")
	updated := time.Now().Add(time.Second)
	if err := os.Chtimes(path, updated, updated); err != nil {
		t.Fatal(err)
	}
	if restarted.AuthorizationInvalid() {
		t.Fatal("reauthorized account still ineligible")
	}
	m.rememberRevoked(old)
	if _, err := os.Stat(m.RevocationPath()); !os.IsNotExist(err) {
		t.Fatalf("old refusal replaced reauthorization: %v", err)
	}
	restarted.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return refreshResponse(req, `{"code":0,"data":{"accessToken":"new-access","refreshToken":"new-refresh","expiresIn":3600,"domain":"www.workbuddy.cn"}}`), nil
	})}
	if _, err := restarted.GetChatHeadersContext(t.Context()); err != nil || attempts.Load() != 2 {
		t.Fatalf("replacement credential remained blocked: %v attempts=%d", err, attempts.Load())
	}
	current, _ := restarted.RawSession()
	restarted.rememberRevoked(current)
	if _, err := os.Stat(restarted.RevocationPath()); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Retire(true); err != nil {
		t.Fatal(err)
	}
	restarted.rememberRevoked(current)
	if _, err := os.Stat(restarted.RevocationPath()); !os.IsNotExist(err) {
		t.Fatalf("retired account retained a revocation marker: %v", err)
	}
}

func TestRefreshSharedCancellationAndBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.info")
	writeTestCredential(t, path, "old")
	m := NewManager(path)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	m.client = &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			return refreshResponse(r, `{"code":0,"data":{"accessToken":"new","expiresIn":3600}}`), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceled := make(chan error, 1)
	go func() { _, err := m.GetChatHeadersContext(ctx); canceled <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	// The shared task must hold backup coordination after its caller leaves.
	cancel()
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter blocked on network mutex")
	}
	if unlock, ok := statebackup.TrySnapshot(); ok {
		unlock()
		t.Fatal("backup omitted running refresh")
	}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := m.GetHeadersContext(context.Background())
			if err == nil && h["Authorization"] != "Bearer new" {
				err = errors.New("old token returned")
			}
			results <- err
		}()
	}
	close(release)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("duplicate refresh", calls.Load())
	}
	s, err := m.RawSession()
	if err != nil || s.Auth["refreshToken"] != "refresh-1" || s.raw["preserved"] != "top-level" {
		t.Fatal("credential metadata lost", err)
	}
	// Deferred task cleanup may follow notification by a scheduler quantum.
	deadline := time.Now().Add(time.Second)
	for {
		if unlock, ok := statebackup.TrySnapshot(); ok {
			unlock()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backup lease leaked")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRefreshDoesNotOverwriteReplacement(t *testing.T) {
	for _, retire := range []bool{false, true} {
		t.Run(map[bool]string{false: "reimport", true: "delete"}[retire], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.info")
			writeTestCredential(t, path, "old")
			m := NewManager(path)
			entered, release := make(chan struct{}), make(chan struct{})
			m.client = &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
				close(entered)
				select {
				case <-release:
					return refreshResponse(r, `{"code":0,"data":{"accessToken":"stale","expiresIn":3600}}`), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			})}
			result := make(chan error, 1)
			go func() { _, err := m.GetHeadersContext(context.Background()); result <- err }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("refresh did not start")
			}
			if retire {
				if err := m.Retire(true); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestCredential(t, path, "replacement")
			}
			close(release)
			select {
			case err := <-result:
				if err == nil {
					t.Fatal("stale refresh succeeded")
				}
			case <-time.After(time.Second):
				t.Fatal("task failed to finish")
			}
			if retire {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("deleted credential recreated", err)
				}
			} else {
				raw, err := os.ReadFile(path)
				if err != nil || strings.Contains(string(raw), "stale") || !strings.Contains(string(raw), "replacement") {
					t.Fatal("replacement overwritten", err)
				}
			}
		})
	}
}

func TestRefreshRejectsMissingTokenWithoutChangingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.info")
	writeTestCredential(t, path, "old")
	before, _ := os.ReadFile(path)
	m := NewManager(path)
	m.client = &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
		return refreshResponse(r, `{"code":0,"data":{"expiresIn":3600}}`), nil
	})}
	if _, err := m.GetHeadersContext(context.Background()); err == nil {
		t.Fatal("missing access token accepted")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("invalid response changed credential")
	}
}

func TestConfirmedAuthExpiryStopsAllCredentialConsumers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.info")
	writeTestCredential(t, path, "old")
	m := NewManager(path)
	g := provider.NewMaintenanceGuard(filepath.Join(t.TempDir(), "maintenance.json"))
	m.BindMaintenance(g, "account")
	var calls atomic.Int32
	m.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Header: make(http.Header)}, nil
		}
		return refreshResponse(req, `{"code":0,"data":{"accessToken":"valid","expiresIn":3600}}`), nil
	})}
	if _, err := m.GetChatHeadersContext(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatal(err)
	}
	if !m.AuthorizationInvalid() {
		t.Fatal("refresh 401 did not invalidate credential")
	}
	if _, err := m.CatalogHeadersContext(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatal(err)
	}
	if err := m.KeepaliveErrorContext(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("known invalid credential was retried", calls.Load())
	}
	writeTestCredential(t, path, "new-credential")
	if _, err := m.GetChatHeadersContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.AuthorizationInvalid() || calls.Load() != 2 {
		t.Fatal("new credential could not recover")
	}
}

func TestEnterpriseRedirectCannotForwardCredentialsToAnotherHost(t *testing.T) {
	from, _ := http.NewRequest("GET", "https://team.sso.codebuddy.cn/v3/config", nil)
	for _, target := range []string{"https://evil.test/x", "http://team.sso.codebuddy.cn/x", "https://team.sso.codebuddy.cn:444/x"} {
		req, _ := http.NewRequest("GET", target, nil)
		if httpclient.GuardRedirect(nil)(req, []*http.Request{from}) != http.ErrUseLastResponse {
			t.Fatal("cross-origin redirect accepted", target)
		}
	}
	req, _ := http.NewRequest("GET", "https://team.sso.codebuddy.cn/next", nil)
	if err := httpclient.GuardRedirect(nil)(req, []*http.Request{from}); err != nil {
		t.Fatal(err)
	}
}

func TestEnterpriseRenewalRetainsAccountOrigin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "enterprise.info")
	writeTestCredential(t, path, "old")
	raw, _ := os.ReadFile(path)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["auth"].(map[string]any)["domain"] = "team.sso.codebuddy.cn"
	doc["auth"].(map[string]any)["enterpriseId"] = "example-enterprise"
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(path)
	m.client = &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "team.sso.codebuddy.cn" || r.URL.Path != "/v2/plugin/auth/token/refresh" || r.Header.Get("X-Domain") != "team.sso.codebuddy.cn" {
			t.Error("renewal wrong origin", r.URL)
		}
		return refreshResponse(r, `{"code":0,"data":{"accessToken":"new","expiresIn":3600}}`), nil
	})}
	headers, err := m.GetChatHeadersContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.Endpoint() != "https://team.sso.codebuddy.cn" || headers["X-Enterprise-Id"] != "example-enterprise" {
		t.Fatal("renewal lost enterprise origin or account scope")
	}
}

func TestLongLivedSignInRefreshesBeforeExpiryAndBacksOff(t *testing.T) {
	for _, result := range []string{"new", "failed", "same"} {
		path := filepath.Join(t.TempDir(), "account.info")
		now := time.Now().Unix()
		jwt := func(iat, exp int64) string {
			return "x." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iat":%d,"exp":%d}`, iat, exp))) + ".x"
		}
		token := jwt(now-2*86400, now+26*86400)
		writeTestCredential(t, path, token)
		raw, _ := os.ReadFile(path)
		var s map[string]any
		json.Unmarshal(raw, &s)
		a := s["auth"].(map[string]any)
		a["expiresAt"] = float64((now + 26*86400) * 1000)
		a["refreshExpiresAt"] = float64((now + 28*86400) * 1000)
		raw, _ = json.Marshal(s)
		os.WriteFile(path, raw, 0600)
		mgr := NewManager(path)
		var calls atomic.Int32
		mgr.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if result == "failed" {
				return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
			}
			if result == "same" {
				return refreshResponse(req, fmt.Sprintf(`{"code":0,"data":{"accessToken":%q,"expiresIn":2419200}}`, token)), nil
			}
			return refreshResponse(req, fmt.Sprintf(`{"code":0,"data":{"accessToken":%q,"refreshToken":%q,"expiresIn":2419200}}`, jwt(now, now+28*86400), jwt(now, now+30*86400))), nil
		})}
		for i := 0; i < 2; i++ {
			if _, err := mgr.GetHeadersContext(t.Context()); err != nil {
				t.Fatal("valid access blocked by proactive renewal", err)
			}
		}
		if calls.Load() != 1 {
			t.Fatal("renewal not shared/backed off", calls.Load())
		}
		if result == "new" {
			s, err := mgr.RawSession()
			if err != nil || s.Auth["refreshExpiresAt"] != float64((now+30*86400)*1000) {
				t.Fatal("new refresh expiry not used", s, err)
			}
		}
		if result == "same" {
			if err := mgr.KeepaliveErrorContext(t.Context()); err != nil {
				t.Fatal("a valid unchanged token failed ordinary keepalive", err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(raw) {
				t.Fatal("unchanged credentials were persisted", err)
			}
			if err := mgr.RecoverChatAuthorization(t.Context(), "Bearer "+token); !errors.Is(err, errRefreshUnchanged) {
				t.Fatal("rejected token would be reused", err)
			}
		}
	}
}

func TestRefreshTemporaryFailureDoesNotRevoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.info")
	writeTestCredential(t, path, "old")
	m := NewManager(path)
	var calls atomic.Int32
	m.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return refreshResponse(req, `{"code":12153,"msg":"temporary service unavailable"}`), nil
	})}
	_, err := m.GetChatHeadersContext(t.Context())
	_, markerErr := os.Stat(m.RevocationPath())
	if err == nil || errors.Is(err, ErrLoginRequired) || !os.IsNotExist(markerErr) || m.AuthorizationInvalid() {
		t.Fatal(err, markerErr)
	}
	if _, err = m.GetChatHeadersContext(t.Context()); err == nil || calls.Load() != 1 {
		t.Fatal("missing backoff", err, calls.Load())
	}
}
func TestRenewalRefusedAfterRefresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.info")
	writeTestCredential(t, path, "initial")
	m := NewManager(path)
	var sends atomic.Int32
	m.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
		return refreshResponse(req, fmt.Sprintf(`{"code":0,"data":{"accessToken":"new-%d","expiresIn":3600}}`, sends.Add(1))), nil
	})}
	current := "Bearer initial"
	for round := 1; round <= 6; round++ {
		if err := m.RecoverChatAuthorization(t.Context(), current); err != nil {
			t.Fatal(round, err)
		}
		prev := current
		current = fmt.Sprintf("Bearer new-%d", round)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { m.ObserveAccess(current, true) })
		}
		wg.Wait()
		m.ObserveAccess(prev, false)
		if m.refusal.total != round || m.AuthorizationInvalid() != (round == 6) {
			t.Fatal(round, m.refusal.total)
		}
		if err := m.RecoverChatAuthorization(t.Context(), current); err == nil || int(sends.Load()) != round {
			t.Fatal(round, err)
		}
		m.refusal.until = time.Time{}
	}
	if _, err := os.Stat(m.RevocationPath()); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if NewManager(path).AuthorizationInvalid() {
		t.Fatal("temporary pause survived restart")
	}
	m.ObserveAccess(current, false)
	if m.AuthorizationInvalid() || m.refusal.total != 0 {
		t.Fatal("success did not release paused renewal")
	}
}

func TestRenewalRefusalReason(t *testing.T) {
	var same, alternating renewalRefusal
	for i := 1; i <= 12; i++ {
		reason := func(s string) renewalRejected {
			return *refusalReason(map[string]any{"msg": fmt.Sprintf("%s, id=%d", s, i)}, "12153")
		}
		same.fail("a", reason("temporary"))
		alternating.fail("b", reason([]string{"temporary", "unavailable"}[i%2]))
		if same.stopped() != (i >= 6) || alternating.stopped() != (i >= 12) {
			t.Fatal(i)
		}
	}
}

func TestRefreshRevokedEvidence(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"error":{"message":"invalid_grant"}}`, true},
		{401, "refresh token revoked", true},
		{200, `{"code":"12153"}`, false},
		{200, `{"code":12153,"msg":"refresh token revoked"}`, true},
		{200, `{"code":12153,"msg":"temporary failure"}`, false},
		{400, `{"message":"invalid request","request":{"error":"invalid_grant"}}`, false},
		{200, `{"code":0,"data":{"accessToken":"test"},"msg":"invalid_grant"}`, false},
		{429, `{"error":"invalid_grant"}`, false},
		{503, `{"code":12153}`, false},
	} {
		var data map[string]any
		_ = json.Unmarshal([]byte(tc.body), &data)
		if refreshRevoked(tc.status, data, []byte(tc.body)) != tc.want {
			t.Errorf("status %d body %s", tc.status, tc.body)
		}
	}
}

func TestRefreshInvalidGrantSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.info")
	writeTestCredential(t, path, "old")
	for i := range 2 {
		m := NewManager(path)
		m.BindMaintenance(provider.NewMaintenanceGuard(filepath.Join(dir, "guard.json")), "test")
		m.client = &http.Client{Transport: refreshTransport(func(req *http.Request) (*http.Response, error) {
			if i > 0 {
				t.Error("retried revoked credential")
			}
			return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
		})}
		if _, e := m.GetChatHeadersContext(t.Context()); !errors.Is(e, ErrLoginRequired) || !m.AuthorizationInvalid() {
			t.Fatal(e)
		}
	}
}

func TestEnterpriseDisplayName(t *testing.T) {
	for _, tc := range []struct{ id, display, want string }{{"e", "display", "display"}, {"e", "", "enterprise"}, {"", "display", "alias"}} {
		path := filepath.Join(t.TempDir(), "auth.info")
		data, _ := json.Marshal(map[string]any{"auth": map[string]any{"accessToken": "fixture", "domain": "www.workbuddy.cn"}, "account": map[string]any{"enterpriseId": tc.id, "uid": "test", "nickname": "alias", "displayName": tc.display, "enterpriseUserName": "enterprise"}})
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if got := NewManager(path).Summary()["nickname"]; got != tc.want {
			t.Fatal(got, tc.want)
		}
	}
}
