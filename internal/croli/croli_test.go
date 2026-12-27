package croli

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	if device.DeviceID != deviceIDFor(device.key) || len(device.PublicKey) == 0 {
		t.Fatal("device identity incomplete")
	}
	if len(headers) != 4 || headers["x-croli-device-id"] != device.DeviceID || headers["x-croli-device-model"] != "" {
		t.Fatal("unexpected inference signature headers")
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
			rt.cloudBaseURL = srv.URL + "/v1"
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
	rt.cloudBaseURL = srv.URL + "/v1"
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

func TestBrokenForbiddenKeepsRegistration(t *testing.T) {
	rt := testRuntime(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/relay":
			io.WriteString(w, `{"resources":[{"url":"http://`+r.Host+`/v1","sk":"csk_test","models":["m"]}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":"access_denied"}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	rt.relayURL = server.URL + "/relay"
	rt.cloudBaseURL = server.URL + "/v1"
	a := testAuth(time.Now().Add(time.Hour))
	a.DeviceRegistered = true
	if err := rt.addAccount(a); err != nil {
		t.Fatal(err)
	}
	acct := rt.accounts[a.UID]
	_, err := rt.signedDo(t.Context(), acct, http.MethodPost, "/v1/chat/completions", []byte("{}"), "m")
	if err != io.ErrUnexpectedEOF || !acct.auth.DeviceRegistered {
		t.Fatal(err, acct.auth.DeviceRegistered)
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

func TestCollapseFailureRetainsUsage(t *testing.T) {
	rt := testRuntime(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/relay" {
			fmt.Fprintf(w, `{"resources":[{"url":"http://%s/v1","sk":"csk_test","models":["m"]}]}`, r.Host)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n")
	}))
	defer server.Close()
	rt.relayURL, rt.cloudBaseURL = server.URL+"/relay", server.URL+"/v1"
	a := testAuth(time.Now().Add(time.Hour))
	a.DeviceRegistered = true
	if err := rt.addAccount(a); err != nil {
		t.Fatal(err)
	}
	report, err := rt.Serve(t.Context(), provider.ServeRequest{Protocol: provider.ProtocolChat, Writer: httptest.NewRecorder(), Payload: map[string]any{"model": "croli/m", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}})
	if err == nil || report.Status != "error" || report.InputTokens != 3 || report.OutputTokens != 1 {
		t.Fatal(report, err)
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
			host, _ := os.Hostname()
			if host == "" {
				host = "work2api"
			}
			expected := sha256.Sum256([]byte("work2api|" + host + "|" + rt.device.PublicKey))
			if body["machineHash"] != hex.EncodeToString(expected[:]) || body["deviceName"] != host+" · work2api" || body["keyStorage"] != "keychain" || body["privateKey"] != nil {
				t.Error("unexpected device registration fields")
			}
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
	if _, err := os.Stat(authPath(rt.dir, "user_test")); !os.IsNotExist(err) {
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

func TestPoolTrustAndRedirects(t *testing.T) {
	t.Setenv("CROLI_TRUSTED_BASE_URLS", "https://partner.example:8443/gateway/v1/")
	rt := testRuntime(t)
	for _, raw := range []string{"", cloudBase, "https://node.CROLI.net:443/v1/", "https://a.b.croli.net/v1", "https://partner.example:8443/gateway/v1"} {
		if _, ok := rt.trustedPool(raw); !ok {
			t.Errorf("unexpected rejection %q", raw)
		}
	}
	for _, raw := range []string{"http://ds.croli.net/v1", "https://ds.croli.net:8443/v1", "https://croli.net.example/v1", "https://notcroli.net/v1", "https://partner.example:8443/v1", "https://name@ds.croli.net/v1", "https://ds.croli.net/v1?x", "https://ds.croli.net/v1#x", "https://ds.croli.net/other", "https://ds.croli.net/a/../v1", "https://ds.croli.net/%76%31", "https://example.org/sub.croli.net/v1"} {
		if _, ok := rt.trustedPool(raw); ok {
			t.Errorf("unexpected trust %q", raw)
		}
	}
	if _, err := parseTrustedBases("http://partner.example/v1"); err == nil {
		t.Fatal("invalid config accepted")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pool":
			io.WriteString(w, `{"resources":[{"sk":"no","url":"https://unknown.example/v1"},{"sk":"yes","url":"https://node.croli.net/v1"}]}`)
		case "/only":
			io.WriteString(w, `{"resources":[{"sk":"no","url":"https://unknown.example/v1"}]}`)
		case "/v1/chat/completions":
			http.Redirect(w, r, "/unexpected", 307)
		default:
			t.Error("followed redirect")
		}
	}))
	defer srv.Close()
	a := testAuth(time.Now().Add(time.Hour))
	a.DeviceRegistered = true
	ac := &account{auth: a}
	rt.relayURL = srv.URL + "/pool"
	pool, err := rt.connection(t.Context(), ac, false)
	if err != nil || pool.APIKey != "yes" {
		t.Fatal("trusted pool not selected", err)
	}
	rt.relayURL = srv.URL + "/only"
	if _, err = rt.connection(t.Context(), ac, true); !errors.Is(err, errUntrustedPool) {
		t.Fatal(err)
	}
	rt.cloudBaseURL = srv.URL + "/v1"
	resp, err := rt.send(t.Context(), ac, &relayPool{BaseURL: rt.cloudBaseURL, APIKey: "test"}, "POST", "/v1/chat/completions", []byte("{}"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 307 {
		t.Fatal(resp.StatusCode)
	}
}

func TestCredentialLayoutAndDeviceContinuity(t *testing.T) {
	rt := testRuntime(t)
	old := testAuth(time.Now().Add(time.Hour))
	legacy := filepath.Join(rt.dir, "user_test.json")
	if err := writeAuth(legacy, old); err != nil {
		t.Fatal(err)
	}
	devicePath := filepath.Join(rt.dir, deviceFileName)
	rt.device.Name = "old-host"
	if err := writeJSONFile(devicePath, rt.device); err != nil {
		t.Fatal(err)
	}
	reloaded, err := New(filepath.Dir(rt.dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.device.Name != rt.device.Name || reloaded.device.DeviceID != rt.device.DeviceID || reloaded.device.MachineHash != rt.device.MachineHash {
		t.Fatal("device changed")
	}
	if _, err = os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy credential left behind")
	}
	if reloaded.accounts[old.UID] == nil {
		t.Fatal("legacy credential not loaded")
	}
	for _, uid := range []string{"device", "state", "A", "a", "x/y", "x_y", "x\\y"} {
		old.UID = uid
		if err := reloaded.addAccount(old); err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(authPath(rt.dir, uid)) != filepath.Join(rt.dir, "accounts") {
			t.Fatal("wrong directory")
		}
	}
	accounts, _, err := loadAccounts(rt.dir)
	if err != nil || len(accounts) != 8 {
		t.Fatal("account collision", err, len(accounts))
	}
	if err := os.WriteFile(devicePath, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadOrCreateDevice(rt.dir); err == nil {
		t.Fatal("replaced invalid key")
	}
	if b, err := os.ReadFile(devicePath); err != nil || string(b) != "broken" {
		t.Fatal("lost old device")
	}
}

func TestCheckinRequiresEvidence(t *testing.T) {
	rt := testRuntime(t)
	ac := &account{auth: testAuth(time.Now().Add(time.Hour))}
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{200, "invalid", ""}, {200, "{}", ""}, {200, `{"success":false,"creditsAwarded":99}`, ""},
		{200, `{"data":{"error":"unknown"}}`, ""}, {409, `{"error":"conflict"}`, ""},
		{409, `{"data":{"alreadyCheckedIn":true}}`, "done"}, {200, `{"success":true,"data":{"creditsAwarded":0}}`, "claimed"},
		{200, `{"creditsAwarded":10}`, "claimed"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ops/home" {
				io.WriteString(w, `{"programs":[{"tasks":[{"key":"daily-checkin","id":"today"}]}]}`)
				return
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		rt.creditsBaseURL = srv.URL
		out, err := rt.adminCheckin(t.Context(), ac)
		srv.Close()
		if (err != nil) != (tc.want == "") || out.Outcome != tc.want {
			t.Errorf("%s: %v %v", tc.body, out, err)
		}
	}
}

func TestAlreadyCheckedInReadback(t *testing.T) {
	for _, status := range []int{409, 204} {
		rt := testRuntime(t)
		ac := &account{auth: testAuth(time.Now().Add(time.Hour))}
		reads, claims := 0, 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ops/home" && r.Method == "GET" {
				reads++
				state := "active"
				if reads > 1 {
					state = "claimed"
				}
				io.WriteString(w, `{"programs":[{"tasks":[{"key":"daily-checkin","id":"today","status":"`+state+`"}]}]}`)
				return
			}
			if r.URL.Path != "/ops/checkin" || r.Method != "POST" {
				t.Error("unexpected operation")
			}
			claims++
			w.WriteHeader(status)
		}))
		rt.creditsBaseURL = srv.URL
		out, err := rt.adminCheckin(t.Context(), ac)
		srv.Close()
		if err != nil || out.Outcome != "done" || claims != 1 || reads != 2 {
			t.Fatal(status, out, err, claims, reads)
		}
	}
}

func TestDeviceRecoveryPreservesRequest(t *testing.T) {
	for _, denial := range []string{"", `{"error":{"code":"access_denied"}}`} {
		rt := testRuntime(t)
		a := testAuth(time.Now().Add(time.Hour))
		a.DeviceRegistered = true
		if err := rt.addAccount(a); err != nil {
			t.Fatal(err)
		}
		ac := rt.accounts[a.UID]
		calls, registered, pools := 0, 0, 0
		var sent string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/challenge":
				io.WriteString(w, `{"challenge":"test"}`)
			case "/register":
				registered++
				io.WriteString(w, `{"success":true}`)
			case "/pool":
				pools++
				io.WriteString(w, `{"resources":[{"sk":"renewed"}]}`)
			case "/v1/responses":
				key := "old"
				if calls > 0 {
					key = "renewed"
				}
				calls++
				raw, _ := io.ReadAll(r.Body)
				if calls == 1 {
					sent = string(raw)
					var request map[string]string
					if json.Unmarshal(raw, &request) != nil || request["model"] != "sample" || request["input"] != "ok" {
						t.Error("wrong initial body")
					}
				}
				if string(raw) != sent || r.Header.Get("Authorization") != "Bearer "+key || !verifySignature(t, rt.device, key, r.Method, r.URL.Path, raw, r) || r.Header.Get("x-croli-device-model") != "" {
					t.Error("request or signature changed")
				}
				if calls == 1 {
					w.WriteHeader(403)
					io.WriteString(w, denial)
					return
				}
				io.WriteString(w, `{"id":"resp_ok","status":"completed","output":[],"error":false}`)
			default:
				t.Error("unexpected request")
			}
		}))
		rt.cloudBaseURL, rt.relayURL, rt.deviceURL = srv.URL+"/v1", srv.URL+"/pool", srv.URL
		ac.pool = &relayPool{BaseURL: rt.cloudBaseURL, APIKey: "old"}
		ac.poolAt = time.Now()
		w := httptest.NewRecorder()
		_, err := rt.Serve(t.Context(), provider.ServeRequest{Protocol: provider.ProtocolResponses, InputNormalized: true, Writer: w, Payload: map[string]any{"model": "croli/sample", "input": "ok"}})
		srv.Close()
		if err != nil || calls != 2 || registered != 1 || pools != 1 || !strings.Contains(w.Body.String(), "resp_ok") {
			t.Fatal(err, calls, registered, pools)
		}
	}
}

func TestCroliErrorsDoNotEchoDetails(t *testing.T) {
	rt := testRuntime(t)
	a := testAuth(time.Now().Add(time.Hour))
	if err := rt.addAccount(a); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		p           provider.Protocol
		status      int
		event, body string
	}{
		{provider.ProtocolChat, 429, "", `{"error":{"message":"hidden-marker","code":"hidden-marker"}}`},
		{provider.ProtocolChat, 200, "", `{"error":{"message":"hidden-marker"}}`},
		{provider.ProtocolChat, 200, "data: ", `{"error":{"message":"hidden-marker"}}`},
		{provider.ProtocolAnthropic, 200, "event: error\ndata: ", `{"type":"error","error":{"type":"api_error","message":"hidden-marker"}}`},
		{provider.ProtocolResponses, 200, "event: response.failed\ndata: ", `{"type":"response.failed","response":{"error":{"message":"hidden-marker"}}}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.event+tc.body+"\n\n")
		}))
		rt.cloudBaseURL = srv.URL + "/v1"
		ac := rt.accounts[a.UID]
		ac.pool = &relayPool{BaseURL: rt.cloudBaseURL, APIKey: "test"}
		ac.poolAt = time.Now()
		w := httptest.NewRecorder()
		rep, err := rt.Serve(t.Context(), provider.ServeRequest{InputNormalized: true, Protocol: tc.p, Writer: w, Payload: map[string]any{"model": "croli/demo", "stream": tc.event != ""}})
		srv.Close()
		var api *provider.APIError
		var body []byte
		if errors.As(err, &api) {
			body, _ = json.Marshal(api.Body)
		}
		if err == nil || strings.Contains(rep.Error+w.Body.String()+string(body)+err.Error(), "hidden-marker") || (tc.event != "" && !strings.Contains(w.Body.String(), "error")) {
			t.Errorf("unsafe error %v %v %s", tc.p, err, w.Body.String())
		}
	}
}

func TestStaleBalanceAndAuthorizationErrors(t *testing.T) {
	rt := testRuntime(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"invalid_grant","error_description":"hidden-marker"}`)
			return
		}
		io.WriteString(w, `{"success":false,"balance":0}`)
	}))
	defer srv.Close()
	rt.creditsBaseURL = srv.URL
	if err := rt.addAccount(testAuth(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	ac := rt.accounts["user_test"]
	ac.credits = &balanceInfo{Balance: 50}
	row := rt.AdminData(t.Context()).Accounts[0]
	if row["quota_stale"] != true || row["credits_remaining"] != float64(50) {
		t.Fatal("invalid balance replaced previous result")
	}
	_, err := exchangeToken(t.Context(), rt.client, srv.URL+"/token", nil)
	var auth *authError
	if !errors.As(err, &auth) || !auth.needsLogin() || strings.Contains(err.Error(), "hidden-marker") {
		t.Fatal("auth error classification")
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
