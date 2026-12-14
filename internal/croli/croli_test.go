package croli

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"work2api/internal/core/provider"
)

func testRuntime(t *testing.T) *Runtime {
	t.Helper()
	rt, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return rt
}

func providerIDs(models []provider.CatalogModel) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func testAuth(expires time.Time) Auth {
	return Auth{
		Version:      1,
		UID:          "user_test",
		AccessToken:  "at_test",
		RefreshToken: "rt_test",
		ExpiresAt:    expires.Unix(),
	}
}

func TestParseCatalogSkipsImageModels(t *testing.T) {
	raw := []byte(`{"object":"list","data":[
		{"id":"gpt-5.6-sol","supported_endpoint_types":["anthropic","openai"]},
		{"id":"bytedance-seed/seedream-5-5","supported_endpoint_types":["openai"]},
		{"id":"DeepSeek-V4.1-Flash","supported_endpoint_types":["anthropic","openai"]},
		{"id":"gpt-image-2","supported_endpoint_types":["openai"]}
	]}`)
	models, err := parseCatalog(raw, "user_test")
	if err != nil {
		t.Fatalf("parseCatalog: %v", err)
	}
	ids := providerIDs(models)
	want := []string{"croli/DeepSeek-V4.1-Flash", "croli/gpt-5.6-sol"}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}
	if models[0].Extra["native_protocol"] != "chat" {
		t.Fatalf("missing native_protocol metadata")
	}
}

func TestDeviceSignatureMatchesCanonicalMessage(t *testing.T) {
	rt := testRuntime(t)
	device := rt.device
	body := []byte(`{"model":"x"}`)
	headers, err := device.signedHeaders("csk_test", "POST", "/v1/chat/completions", body)
	if err != nil {
		t.Fatalf("signedHeaders: %v", err)
	}
	bodySum := sha256.Sum256(body)
	keySum := sha256.Sum256([]byte("csk_test"))
	canonical := strings.Join([]string{
		"POST", "/v1/chat/completions", headers["x-croli-timestamp"], headers["x-croli-nonce"],
		hex.EncodeToString(bodySum[:]), hex.EncodeToString(keySum[:]),
	}, "\n")
	signature, err := base64.RawURLEncoding.DecodeString(headers["x-croli-signature"])
	if err != nil {
		t.Fatalf("signature base64: %v", err)
	}
	sum := sha256.Sum256([]byte(canonical))
	if !ecdsa.VerifyASN1(&device.key.PublicKey, sum[:], signature) {
		t.Fatal("signature does not verify")
	}
	if device.DeviceID != device.DeviceID || len(device.PublicKey) == 0 {
		t.Fatal("device identity incomplete")
	}
}

func TestOAuthBeginReturnsLoopbackPKCE(t *testing.T) {
	rt := testRuntime(t)
	result, err := rt.OAuthBegin(nil)
	if err != nil {
		t.Fatalf("OAuthBegin: %v", err)
	}
	loginURL, _ := result["login_url"].(string)
	if !strings.Contains(loginURL, "code_challenge_method=S256") || !strings.Contains(loginURL, "redirect_uri=http%3A%2F%2F127.0.0.1") {
		t.Fatalf("unexpected authorize URL: %s", loginURL)
	}
	loginID, _ := result["login_id"].(string)
	flow := rt.flows[loginID]
	defer rt.closeFlowListener(flow)
	if result["manual_callback"] != true {
		t.Fatal("manual callback hidden")
	}
	polled, err := rt.OAuthPoll(loginID)
	if err != nil || polled["status"] != "pending" {
		t.Fatalf("OAuthPoll = %v, %v", polled, err)
	}
	if err = rt.OAuthComplete(loginID, "http://127.0.0.1:1/callback?code=abc&state=wrong"); err == nil {
		t.Fatal("state mismatch must be rejected")
	}
	if rt.OAuthComplete(loginID, "http://127.0.0.1:1/callback?code=a&state="+flow.state) == nil {
		t.Fatal("wrong redirect accepted")
	}
	flow.created = time.Now().Add(-oauthFlowTTL)
	if _, err := rt.OAuthPoll(loginID); err == nil {
		t.Fatal("expired flow pending")
	}
	if rt.OAuthComplete(loginID, flow.redirectURL+"?code=a&state="+flow.state) == nil {
		t.Fatal("expired callback accepted")
	}
}

func TestRemoteOAuthCompletesOnce(t *testing.T) {
	rt := testRuntime(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "fixture" || r.FormValue("code_verifier") == "" {
			t.Error("missing PKCE exchange")
		}
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"remote_user","exp":4102444800}`))
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "header." + payload + ".sig", "refresh_token": "fixture"})
	}))
	defer server.Close()
	rt.tokenURL = server.URL
	result, err := rt.OAuthBegin(nil)
	if err != nil {
		t.Fatal(err)
	}
	id := result["login_id"].(string)
	flow := rt.flows[id]
	defer rt.closeFlowListener(flow)
	callback := flow.redirectURL + "?code=fixture&state=" + flow.state
	if err := rt.OAuthComplete(id, callback); err != nil {
		t.Fatal(err)
	}
	if rt.OAuthComplete(id, callback) == nil {
		t.Fatal("duplicate callback accepted")
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		got, err := rt.OAuthPoll(id)
		if err != nil || got["status"] == "error" {
			t.Fatal(got, err)
		}
		if got["status"] == "ready" && rt.Ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("authorization never completed")
}

func TestDispatchPinnedAndRechecked(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			rt := testRuntime(t)
			sends, checks := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/pool" {
					_ = json.NewEncoder(w).Encode(map[string]any{"resources": []any{map[string]any{"sk": "renewed", "url": "http://" + r.Host + "/v1"}}})
					return
				}
				sends++
				if r.Header.Get("Authorization") != "Bearer target" {
					t.Error("wrong account sent")
				}
				w.Header().Set("Retry-After", "71")
				w.WriteHeader(status)
				io.WriteString(w, `{"error":{"code":"model_denied","message":"rejected"}}`)
			}))
			defer srv.Close()
			rt.relayURL = srv.URL + "/pool"
			for _, id := range []string{"active", "target"} {
				a := testAuth(time.Now().Add(time.Hour))
				a.UID = id
				a.DeviceRegistered = true
				if err := rt.addAccount(a); err != nil {
					t.Fatal(err)
				}
				ac := rt.accounts[id]
				ac.pool = &relayPool{BaseURL: srv.URL + "/v1", APIKey: id}
				ac.poolAt = time.Now()
			}
			caller := provider.Caller{TestAccount: "target", AccountScope: map[string]bool{"target": true}}
			ctx := provider.WithInvocation(t.Context(), provider.Invocation{Provider: "croli", Caller: caller, Diagnostic: true, Check: func(_ context.Context, ref provider.AccountRef, model string) error {
				checks++
				if ref.LocalID != "target" || model != "croli/demo" {
					t.Fatal(ref, model)
				}
				if checks > 1 {
					return errors.New("revoked")
				}
				return nil
			}})
			req := provider.ServeRequest{Caller: caller, Protocol: provider.ProtocolChat, Writer: httptest.NewRecorder(), Payload: map[string]any{"model": "croli/demo", "messages": []any{map[string]any{"role": "user", "content": "ok"}}}}
			rep, err := rt.Serve(ctx, req)
			var api *provider.APIError
			want, n := status, 1
			if status == 401 {
				want, n = 403, 2
			}
			if !errors.As(err, &api) || api.Status != want || checks != n || rep.AccountUID != "target" || sends != 1 {
				t.Fatal(rep, err, checks, sends)
			}
			if status == 429 && api.RetryAfter != 71 {
				t.Fatal("retry hint lost")
			}
			if _, err = rt.Serve(ctx, req); err == nil || sends != 1 {
				t.Fatal("denied request sent")
			}
		})
	}
}

func TestSwitchDiscardsLateCatalog(t *testing.T) {
	rt := testRuntime(t)
	start, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer old" {
			close(start)
			<-release
			io.WriteString(w, `{"data":[{"id":"old"}]}`)
			return
		}
		w.WriteHeader(429)
	}))
	defer srv.Close()
	for _, id := range []string{"old", "new"} {
		a := testAuth(time.Now().Add(time.Hour))
		a.UID = id
		if err := rt.addAccount(a); err != nil {
			t.Fatal(err)
		}
		ac := rt.accounts[id]
		ac.pool = &relayPool{BaseURL: srv.URL + "/v1", APIKey: id}
		ac.poolAt = time.Now()
	}
	rt.catalog = []provider.CatalogModel{{ID: "croli/old"}}
	rt.catalogAt = time.Now()
	done := make(chan error, 1)
	go func() { done <- rt.RefreshModels(t.Context()) }()
	select {
	case <-start:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("catalog request missing")
	}
	err := rt.ActivateAccount("new")
	close(release)
	if err != nil || <-done == nil || len(rt.Models(t.Context())) != 0 {
		t.Fatal("stale catalog")
	}
	if rt.CheckAccount(t.Context(), "new", false).Status == "valid" {
		t.Fatal("429 reported valid")
	}
}

func TestServeRelaysChatAndVerifiesSignature(t *testing.T) {
	rt := testRuntime(t)
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/relay/api/relay/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resources": []map[string]any{{"url": "http://" + r.Host + "/v1", "sk": "csk_test", "models": []string{"DeepSeek-V4.1-Flash"}}},
			})
		case r.URL.Path == "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			if !verifySignature(t, rt.device, "csk_test", r.Method, r.URL.Path, raw, r) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"access_denied"}}`))
				return
			}
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"index\":0}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	rt.relayURL = server.URL + "/relay/api/relay/search"
	rt.cloudBaseURL = server.URL + "/v1"
	auth := testAuth(time.Now().Add(time.Hour))
	auth.DeviceRegistered = true
	if err := rt.addAccount(auth); err != nil {
		t.Fatalf("addAccount: %v", err)
	}

	recorder := httptest.NewRecorder()
	report, err := rt.Serve(context.Background(), provider.ServeRequest{
		Protocol: provider.ProtocolChat,
		Payload: map[string]any{
			"model":    "croli/DeepSeek-V4.1-Flash",
			"stream":   true,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		},
		Writer: recorder,
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if report.Status != "ok" || report.InputTokens != 3 || report.OutputTokens != 1 {
		t.Fatalf("report = %+v", report)
	}
	if !strings.Contains(recorder.Body.String(), `"content":"ok"`) {
		t.Fatalf("unexpected stream: %s", recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "/v1/chat/completions" {
		t.Fatalf("paths = %v", paths)
	}
}

func TestServeAnthropicUsesMessagesEndpoint(t *testing.T) {
	rt := testRuntime(t)
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/relay/api/relay/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"resources": []map[string]any{{"url": "http://" + r.Host + "/v1", "sk": "csk_test"}}})
		case "/v1/messages":
			raw, _ := io.ReadAll(r.Body)
			if !verifySignature(t, rt.device, "csk_test", r.Method, r.URL.Path, raw, r) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			path = r.URL.Path
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"DeepSeek-V4.1-Flash","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":4,"output_tokens":2}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	rt.relayURL = server.URL + "/relay/api/relay/search"
	rt.cloudBaseURL = server.URL + "/v1"
	auth := testAuth(time.Now().Add(time.Hour))
	auth.DeviceRegistered = true
	if err := rt.addAccount(auth); err != nil {
		t.Fatalf("addAccount: %v", err)
	}
	recorder := httptest.NewRecorder()
	report, err := rt.Serve(context.Background(), provider.ServeRequest{
		Protocol: provider.ProtocolAnthropic,
		Payload: map[string]any{
			"model":      "croli/DeepSeek-V4.1-Flash",
			"max_tokens": 16,
			"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		},
		Writer: recorder,
	})
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if path != "/v1/messages" {
		t.Fatalf("path = %q", path)
	}
	if report.InputTokens != 4 || report.OutputTokens != 2 {
		t.Fatalf("report = %+v", report)
	}
	var decoded map[string]any
	if err = json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("body: %v", err)
	}
	if decoded["type"] != "message" {
		t.Fatalf("body = %s", recorder.Body.String())
	}
}

func TestRegisterDeviceSignsChallenge(t *testing.T) {
	rt := testRuntime(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/relay/api/device/challenge":
			_ = json.NewEncoder(w).Encode(map[string]any{"challenge": "challenge_1"})
		case "/relay/api/device/register":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("register body: %v", err)
			}
			canonical := "croli-device-register\nchallenge_1\n" + str(body["machineHash"])
			signature, err := base64.RawURLEncoding.DecodeString(str(body["signature"]))
			if err != nil {
				t.Errorf("signature: %v", err)
			}
			sum := sha256.Sum256([]byte(canonical))
			if !ecdsa.VerifyASN1(&rt.device.key.PublicKey, sum[:], signature) {
				t.Errorf("registration signature does not verify")
			}
			if body["deviceId"] != rt.device.DeviceID {
				t.Errorf("deviceId = %v", body["deviceId"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	rt.deviceURL = server.URL + "/relay/api/device"
	auth := testAuth(time.Now().Add(time.Hour))
	if err := rt.addAccount(auth); err != nil {
		t.Fatalf("addAccount: %v", err)
	}
	if err := rt.registerDevice(context.Background(), rt.accounts["user_test"]); err != nil {
		t.Fatalf("registerDevice: %v", err)
	}
	stored, err := readAuth(authPath(rt.dir, "user_test"))
	if err != nil || !stored.DeviceRegistered {
		t.Fatalf("device flag not persisted: %+v, %v", stored, err)
	}
}

func TestRefreshRotatesAndPersists(t *testing.T) {
	rt := testRuntime(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt_test" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user_test","exp":` + strconv.FormatInt(time.Now().Add(24*time.Hour).Unix(), 10) + `}`))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "header." + payload + ".sig",
			"refresh_token": "rt_rotated",
		})
	}))
	defer server.Close()
	rt.tokenURL = server.URL
	auth := testAuth(time.Now().Add(-time.Minute))
	if err := rt.addAccount(auth); err != nil {
		t.Fatalf("addAccount: %v", err)
	}
	if err := rt.refresh(context.Background(), rt.accounts["user_test"]); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	stored, err := readAuth(authPath(rt.dir, "user_test"))
	if err != nil {
		t.Fatalf("readAuth: %v", err)
	}
	if stored.RefreshToken != "rt_rotated" || stored.AccessToken == auth.AccessToken {
		t.Fatalf("stored = %+v", stored)
	}
	if stored.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("expiry not updated: %d", stored.ExpiresAt)
	}
}

func TestAdminDataShowsCredits(t *testing.T) {
	rt := testRuntime(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/credits/v1/account/balance":
			_ = json.NewEncoder(w).Encode(map[string]any{"balance": 1300, "trial": map[string]any{"active": true, "dailyLimitCredits": 1000, "usedCredits": 0, "remainingCredits": 1000}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	rt.creditsBaseURL = server.URL + "/credits/v1"
	rt.deviceURL = server.URL
	if err := rt.addAccount(testAuth(time.Now().Add(time.Hour))); err != nil {
		t.Fatalf("addAccount: %v", err)
	}
	data := rt.AdminData(context.Background())
	if !data.Ready || data.DisplayName != "Croli" {
		t.Fatalf("admin data = %+v", data)
	}
	remaining, _ := data.Status["credits_remaining"].(float64)
	if remaining != 1300 {
		t.Fatalf("credits_remaining = %v", data.Status["credits_remaining"])
	}
	if len(data.Accounts) != 1 || data.Accounts[0]["label"] == "" {
		t.Fatalf("accounts = %+v", data.Accounts)
	}
	if len(data.Resources) != 1 || data.Resources[0].Status != "healthy" {
		t.Fatalf("resources = %+v", data.Resources)
	}
}

func TestAccountIsolationOnDelete(t *testing.T) {
	rt := testRuntime(t)
	if err := rt.addAccount(testAuth(time.Now().Add(time.Hour))); err != nil {
		t.Fatalf("addAccount: %v", err)
	}
	if !rt.Ready() {
		t.Fatal("runtime should be ready")
	}
	old := rt.accounts["user_test"]
	if err := rt.DeleteAccount("user_test"); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if rt.saveCurrent(old) == nil {
		t.Fatal("deleted credential restored by late write")
	}
	if rt.Ready() {
		t.Fatal("runtime should be inert after delete")
	}
	if _, err := os.Stat(filepath.Join(rt.dir, "user_test.json")); !os.IsNotExist(err) {
		t.Fatalf("credential file still present: %v", err)
	}
}

func TestLoadAccountsSkipsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	good := testAuth(time.Now().Add(time.Hour))
	raw, _ := json.Marshal(good)
	if err := os.WriteFile(filepath.Join(dir, "user_test.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	accounts, order, err := loadAccounts(dir)
	if err != nil {
		t.Fatalf("loadAccounts: %v", err)
	}
	if len(accounts) != 1 || len(order) != 1 {
		t.Fatalf("accounts = %v order = %v", accounts, order)
	}
}

func str(value any) string {
	text, _ := value.(string)
	return text
}

func verifySignature(t *testing.T, device *deviceIdentity, apiKey, method, path string, body []byte, r *http.Request) bool {
	t.Helper()
	bodySum := sha256.Sum256(body)
	keySum := sha256.Sum256([]byte(apiKey))
	canonical := strings.Join([]string{
		method, path, r.Header.Get("x-croli-timestamp"), r.Header.Get("x-croli-nonce"),
		hex.EncodeToString(bodySum[:]), hex.EncodeToString(keySum[:]),
	}, "\n")
	signature, err := base64.RawURLEncoding.DecodeString(r.Header.Get("x-croli-signature"))
	if err != nil {
		t.Logf("signature decode: %v", err)
		return false
	}
	sum := sha256.Sum256([]byte(canonical))
	return ecdsa.VerifyASN1(&device.key.PublicKey, sum[:], signature)
}
