package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"work2api/internal/config"
	"work2api/internal/core/provider"
	"work2api/internal/store"
	"work2api/internal/workbuddy/billing"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/models"
	"work2api/internal/workbuddy/pool"
	"work2api/internal/workbuddy/upstream"
)

func TestModelFaultDoesNotCoolOtherModels(t *testing.T) {
	db, err := store.New(filepath.Join(t.TempDir(), "fault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		status int
		raw    string
		kind   ErrKind
	}{{500, `{"code":11134}`, ErrModelProvider}, {502, `{"error":{"code":"11134"}}`, ErrModelProvider}, {429, `{"code":6004,"msg":"switch models"}`, ErrModelRate}, {400, `{"code":11102}`, ErrModelBlocked}} {
		mgrPath := filepath.Join(t.TempDir(), "auth.info")
		if err := os.WriteFile(mgrPath, []byte(`{"auth":{"accessToken":"fixture","domain":"www.codebuddy.cn"},"account":{"uid":"fixture"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		mgr := credentials.NewManager(mgrPath)
		p := pool.New(map[string]pool.Credential{"fixture": mgr}, "")
		r := &Runtime{Pool: p, Managers: map[string]*credentials.Manager{"fixture": mgr}, db: db, Cooldowns: map[string]CooldownEntry{}}
		if got := ClassifyUpstream(tc.status, []byte(tc.raw), nil); got != tc.kind {
			t.Fatal(got, tc.kind)
		}
		act := r.PenalizeAccount(p.Get("fixture"), "m", &upstream.UpstreamError{StatusCode: tc.status, Raw: []byte(tc.raw)})
		if !act.ModelScoped || !act.Rotate || p.Get("fixture").CooldownUntil > nowSec() || !p.Get("fixture").Enabled || r.Cooldowns["fixture|m"].Until <= nowSec() {
			t.Fatal("account-wide penalty", act)
		}
		if r.ModelCooldownUntil("fixture", "another-model") > nowSec() {
			t.Fatal("model refusal cooled an unrelated model")
		}
		if tc.kind == ErrModelBlocked {
			r.SetManager("fixture", credentials.NewManager(mgrPath))
			late := r.penalizeAccount(p.Get("fixture"), "stale-after-reauth", &upstream.UpstreamError{StatusCode: tc.status, Raw: []byte(tc.raw)}, mgr, false)
			if !late.Rotate || r.ModelCooldownUntil("fixture", "stale-after-reauth") != 0 {
				t.Fatal("old model refusal affected the new authorization")
			}
			rows, err := db.ActiveModelCooldowns(0)
			if err != nil || len(rows) != 1 || rows[0]["model"] != "m" {
				t.Fatalf("unexpected persisted model cooldowns: %v, %v", rows, err)
			}
		}
	}
}

func TestProviderThrottleDoesNotDisableAccount(t *testing.T) {
	mgr := credentials.NewManager(filepath.Join(t.TempDir(), "account.info"))
	p := pool.New(map[string]pool.Credential{"u": mgr}, "")
	r := &Runtime{Pool: p, Managers: map[string]*credentials.Manager{"u": mgr}}
	a := p.Get("u")
	act := r.PenalizeAccount(a, "m", &upstream.UpstreamError{StatusCode: 403, Raw: []byte(`{"code":11140,"msg":"The model provider is rate-limiting requests."}`), Header: http.Header{"Retry-After": {"18"}}})
	if !a.Enabled || act.Disable || !act.Rotate || act.Cooldown != 18 || a.CooldownUntil <= nowSec() {
		t.Fatal("throttled account disabled or retry hint lost", act)
	}
}

func TestLateWorkBuddyFaultCannotPenalizeNewCredentials(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old, current := credentials.NewManager(filepath.Join(dir, "old.info")), credentials.NewManager(filepath.Join(dir, "new.info"))
	p := pool.New(map[string]pool.Credential{"u": current}, "")
	r := &Runtime{Pool: p, Managers: map[string]*credentials.Manager{"u": current}, db: db, Cooldowns: map[string]CooldownEntry{}}
	reset := time.Now().Add(time.Hour).In(time.FixedZone("UTC+8", 8*3600))
	daily := &upstream.UpstreamError{StatusCode: 429, Raw: []byte(`{"code":6004,"msg":"将在 ` + reset.Format("2006-01-02 15:04:05") + ` UTC+8 重置"}`)}
	acc := p.Get("u")
	for _, fault := range []*upstream.UpstreamError{daily,
		{StatusCode: 400, Raw: []byte(`{"code":11158}`)},
		{StatusCode: 401, Raw: []byte(`{"code":12153}`)},
		{StatusCode: 502},
		{StatusCode: 402},
	} {
		act := r.penalizeAccount(acc, "m", fault, old, false)
		if !act.Rotate || r.ModelCooldownUntil("u", "m") != 0 || !acc.Enabled || acc.FailureCount != 0 {
			t.Errorf("late HTTP %d contaminated new credentials", fault.StatusCode)
		}
	}
	if rows, err := db.ActiveModelCooldowns(0); err != nil || len(rows) > 0 {
		t.Fatal("late fault persisted", rows, err)
	}
	r.penalizeAccount(acc, "m", daily, current, false)
	r.penalizeAccount(acc, "m", &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"code":11158}`)}, current, false)
	if r.ModelCooldownUntil("u", "m") != float64(reset.Unix()) {
		t.Fatal("lost upstream reset time")
	}
}

func TestReauthorizationClearsOnlyModelAccessDenials(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "reauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := &Runtime{ProjectAuths: dir, Pool: pool.New(nil, "")}
	r.Configure(&config.Config{DataDir: dir}, db, NewSessionRouter())
	register := func(uid, token string) {
		t.Helper()
		data := fmt.Sprintf(`{"auth":{"accessToken":%q,"domain":"www.workbuddy.cn"},"account":{"uid":%q}}`, token, uid)
		if _, err := r.RegisterAuthUpload([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	for _, uid := range []string{"one", "two"} {
		register(uid, "before")
		r.PenalizeAccount(r.Pool.Get(uid), "denied", &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"code":11158}`)})
		r.PenalizeAccount(r.Pool.Get(uid), "missing", &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"code":11102}`)})
	}
	r.PenalizeAccount(r.Pool.Get("one"), "limited", &upstream.UpstreamError{StatusCode: 429, Raw: []byte(`{"code":6004,"msg":"switch models"}`)})
	register("one", "before")
	if r.ModelCooldownUntil("one", "missing") <= nowSec() || r.ModelCooldownUntil("one", "denied") <= nowSec() {
		t.Fatal("identical credentials reset the missing model cache")
	}
	register("one", "after")
	check := func(stage string) {
		t.Helper()
		if r.ModelCooldownUntil("one", "denied") != 0 || r.ModelCooldownUntil("two", "denied") <= nowSec() {
			t.Fatal("wrong permission cache", stage)
		}
		if r.ModelCooldownUntil("one", "missing") != 0 || r.ModelCooldownUntil("two", "missing") <= nowSec() || r.ModelCooldownUntil("one", "limited") <= nowSec() {
			t.Fatalf("wrong cooldowns %s: %v", stage, r.Cooldowns)
		}
	}
	check("after reauthorization")
	r.Configure(&config.Config{DataDir: dir}, db, NewSessionRouter())
	check("after reload")
}

func TestDisabledAccountEntersMaintenanceWithoutReenabling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	if err := os.WriteFile(path, []byte(`{"auth":{"accessToken":"fixture","refreshToken":"refresh","domain":"www.workbuddy.cn","expiresAt":1},"account":{"uid":"fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := credentials.NewManager(path)
	r := &Runtime{Managers: map[string]*credentials.Manager{"fixture": mgr}, Pool: pool.New(map[string]pool.Credential{"fixture": mgr}, "")}
	r.Pool.SetEnabled("fixture", false, "手动停用")
	acc := r.Pool.Get("fixture")
	if err := r.prepareBillingMaintenance(context.Background(), acc); err != nil {
		t.Fatalf("manual disable incorrectly pauses maintenance: %v", err)
	}
	identity, err := mgr.MaintenanceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	g := r.billingGuard()
	g.State(acc.UID, identity)
	g.Observe(acc.UID, identity, "authorization_expired", true)
	if _, err := r.checkinAccount(context.Background(), acc); !errors.Is(err, provider.ErrMaintenanceLogin) {
		t.Fatalf("known invalid auth still reached check-in: %v", err)
	}
	if r.Pool.Get("fixture").Enabled {
		t.Fatal("maintenance reenabled disabled account")
	}
}

type maintenanceTransport func(*http.Request) (*http.Response, error)

func (f maintenanceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func TestConfirmedExpiryCannotUseStickyScopedOrAdmissionSelection(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	managers := map[string]*credentials.Manager{}
	creds := map[string]pool.Credential{}
	for _, uid := range []string{"expired", "valid"} {
		path := filepath.Join(dir, uid+".info")
		body := `{"auth":{"accessToken":"fixture","refreshToken":"refresh","domain":"www.workbuddy.cn","expiresAt":` + fmt.Sprint(time.Now().Add(time.Hour).UnixMilli()) + `},"account":{"uid":"` + uid + `"}}`
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		managers[uid] = credentials.NewManager(path)
		creds[uid] = managers[uid]
	}
	r := &Runtime{Managers: managers, Pool: pool.New(creds, "")}
	r.Catalog = models.NewWithCatalogClient(r.Pool, db, &http.Client{Transport: maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"models":[{"id":"m","credits":1}],"agents":[{"name":"cli","models":["m"]}]}}`))}, nil
	})})
	r.Configure(&config.Config{DataDir: dir}, db, NewSessionRouter())
	if _, err := r.Catalog.RefreshWithStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Sessions.Bind("sticky", "expired")
	mgr := managers["expired"]
	identity, _ := mgr.MaintenanceIdentity()
	g := r.billingGuard()
	g.State("expired", identity)
	g.Observe("expired", identity, "authorization_expired", true)
	if r.ModelCallable(r.Pool.Get("expired"), "m") || r.ModelHealthy(r.Pool.Get("expired"), "m", nowSec()) || r.AccountHealthy(r.Pool.Get("expired"), nowSec()) {
		t.Fatal("invalid credential remains callable")
	}
	selected, e := r.PickAccount("m", "sticky")
	if e != nil || selected.UID != "valid" {
		t.Fatal("sticky selection kept invalid credential", e)
	}
	selector, e := r.AccountSelector("m", "expired", nil, map[string]bool{"expired": true, "valid": true})
	if e != nil {
		t.Fatal(e)
	}
	selected, e = selector(nil)
	if e != nil || selected.UID != "valid" {
		t.Fatal("admission preferred invalid credential", e)
	}
	if _, e = r.PickInScope("m", "sticky", nil, map[string]bool{"expired": true}); e == nil {
		t.Fatal("scoped selection bypassed auth exclusion")
	}
	if _, err := r.headers(context.Background(), r.Pool.Get("expired"), nil); err == nil {
		t.Fatal("send boundary accepted known-invalid credentials")
	}
	if !r.Pool.Get("expired").Enabled {
		t.Fatal("auth state changed manual enablement")
	}
}

func TestDiagnosticUsageDoesNotEnterUserStatistics(t *testing.T) {
	r := &Runtime{}
	ctx := provider.WithInvocation(context.Background(), provider.Invocation{Diagnostic: true})
	r.LogUsage(LogArgs{Ctx: ctx, Status: "ok", Usage: map[string]any{"prompt_tokens": 1, "completion_tokens": 1}})
	// No configured DB/usage sink: a diagnostic must return before persistence.
}

func TestReadOnlyCheckReusesFreshBillingWithoutEnablingAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "check.info")
	body := `{"auth":{"accessToken":"fixture","refreshToken":"refresh","domain":"www.workbuddy.cn","expiresAt":` + fmt.Sprint(time.Now().Add(time.Hour).UnixMilli()) + `},"account":{"uid":"fixture"}}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := credentials.NewManager(path)
	identity, _ := mgr.MaintenanceIdentity()
	r := &Runtime{Managers: map[string]*credentials.Manager{"fixture": mgr}, Pool: pool.New(map[string]pool.Credential{"fixture": mgr}, ""), creditStates: map[string]creditState{"fixture": {Manager: mgr, Identity: identity, Updated: nowSec()}}}
	r.Pool.SetEnabled("fixture", false, "手动停用")
	result := r.CheckAccount(context.Background(), "fixture", false)
	if result.Status != "valid" || r.Pool.Get("fixture").Enabled {
		t.Fatal("fresh check made extra requests or enabled account", result)
	}
}

func TestBatchCreditRefreshBoundsWorkAndPreservesLastBalance(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := &Runtime{ProjectAuths: dir, Pool: pool.New(nil, "")}
	r.Configure(&config.Config{DataDir: dir}, db, NewSessionRouter())
	defer r.Close()
	const n = 2*maxCreditRefreshes + 1
	for i := range n {
		uid := fmt.Sprintf("account%d", i)
		raw := fmt.Sprintf(`{"auth":{"accessToken":"fixture","domain":"www.workbuddy.cn","expiresAt":%d},"account":{"uid":%q}}`, time.Now().Add(time.Hour).UnixMilli(), uid)
		if _, e := r.RegisterAuthUpload([]byte(raw)); e != nil {
			t.Fatal(e)
		}
	}
	balance := 7.0
	r.Pool.SetCredits("account0", &balance, nil, nil, nil)
	r.Pool.OnCreditExhaustion("account0", 3600)
	if err := db.SetAccountState("account0", map[string]any{"credits_remaining": balance}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{}, n)
	r.creditQuery = func(ctx context.Context, _ billing.Credential) (*billing.Credit, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan struct{})
	go func() { defer close(done); r.RefreshAllCredits(ctx, db) }()
	for range maxCreditRefreshes {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("refreshes did not run concurrently")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled refresh blocked")
	}
	if len(started) != 0 || len(r.creditSlots) != 0 {
		t.Fatal("dispatched after cancellation or leaked a slot")
	}
	var calls atomic.Int32
	r.creditQuery = func(ctx context.Context, mgr billing.Credential) (*billing.Credit, error) {
		calls.Add(1)
		if mgr == r.Manager("account0") {
			return nil, &billing.QueryError{Kind: "incomplete"}
		}
		return &billing.Credit{Remain: 2, Total: 10}, nil
	}
	r.RefreshAllCredits(t.Context(), db)
	account := r.Pool.Get("account0")
	stored, err := db.GetAccount("account0")
	if err != nil || calls.Load() != n || account.CreditsRemain == nil || *account.CreditsRemain != balance || stored["credits_remaining"] != balance || account.CooldownUntil <= nowSec() || !r.creditStates["account0"].Failed {
		t.Fatal("partial refresh overwrote prior state or skipped an account", calls.Load(), err)
	}
}

func TestCreditRejectionQueuesOneFreshReadAfterOlderRefresh(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	managers := map[string]*credentials.Manager{}
	creds := map[string]pool.Credential{}
	for _, uid := range []string{"credit", "rate"} {
		path := filepath.Join(dir, uid+".info")
		body := fmt.Sprintf(`{"auth":{"accessToken":"fixture","refreshToken":"refresh","domain":"www.workbuddy.cn","expiresAt":%d},"account":{"uid":"%s"}}`, time.Now().Add(time.Hour).UnixMilli(), uid)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		managers[uid] = credentials.NewManager(path)
		creds[uid] = managers[uid]
	}
	r := &Runtime{Managers: managers, Pool: pool.New(creds, ""), db: db}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer func() { cancel(); _ = r.Close() }()
	firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
	var calls, other atomic.Int32
	r.creditQuery = func(ctx context.Context, mgr billing.Credential) (*billing.Credit, error) {
		if mgr != managers["credit"] {
			other.Add(1)
		}
		if calls.Add(1) == 1 {
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &billing.Credit{Remain: 15, Total: 20}, nil
	}
	rate, credit := r.Pool.Get("rate"), r.Pool.Get("credit")
	r.PenalizeAccount(rate, "test", &upstream.UpstreamError{StatusCode: 429})
	r.creditRechecks.mu.Lock()
	rateTriggered := r.creditRechecks.done != nil
	r.creditRechecks.mu.Unlock()
	if rateTriggered {
		t.Fatal("generic rate limit triggered a billing read")
	}
	manualDone := make(chan struct{})
	go func() {
		defer close(manualDone)
		r.RefreshCreditsFor(ctx, db, credit)
	}()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("manual read did not start")
	}
	for range 6 {
		if act := r.PenalizeAccount(credit, "test", &upstream.UpstreamError{StatusCode: 402}); !act.Rotate {
			t.Fatal("quota recheck prevented immediate failover")
		}
	}
	r.creditRechecks.mu.Lock()
	done := r.creditRechecks.done
	r.creditRechecks.mu.Unlock()
	if done == nil || calls.Load() != 1 {
		t.Fatal("recheck did not wait for the same account's ongoing read")
	}
	close(releaseFirst)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("queued quota recheck did not finish")
	}
	<-manualDone
	if calls.Load() != 2 || other.Load() != 0 || !r.Pool.Get("credit").Healthy(nowSec()) || r.Pool.Get("rate").Healthy(nowSec()) {
		t.Fatalf("reads=%d other=%d, cooldown state inconsistent", calls.Load(), other.Load())
	}
	r.recheckCredits(ctx, creditRecheck{account: credit, manager: credentials.NewManager("old"), requested: nowSec()})
	if calls.Load() != 2 {
		t.Fatal("stale credential scheduled an extra query")
	}
}

func TestMediaLostResponseIsNotReplayedAndDispatchIsRechecked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "media.info")
	raw := fmt.Sprintf(`{"auth":{"accessToken":"fixture","domain":"www.codebuddy.cn","expiresAt":%d},"account":{"uid":"media"}}`, time.Now().Add(time.Hour).UnixMilli())
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := credentials.NewManager(path)
	calls := 0
	r := &Runtime{Managers: map[string]*credentials.Manager{"media": mgr}, Pool: pool.New(map[string]pool.Credential{"media": mgr}, "")}
	r.MediaClient = &http.Client{Transport: maintenanceTransport(func(req *http.Request) (*http.Response, error) { calls++; return nil, io.ErrUnexpectedEOF })}
	request := provider.MediaRequest{Operation: "video", Model: "movie", AccountID: "media", Payload: map[string]any{"model": "movie", "prompt": "test"}}
	if _, err := r.CallMedia(context.Background(), request); err == nil || calls != 1 {
		t.Fatal("submission replayed", err, calls)
	}
	ctx := provider.WithInvocation(context.Background(), provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error { return errors.New("revoked") }})
	if _, err := r.CallMedia(ctx, request); err == nil || calls != 1 {
		t.Fatal("revoked request reached network", err, calls)
	}
}

func TestTranscriptionUploadSeparatesStorageAuthorization(t *testing.T) {
	r := &Runtime{}
	calls := []string{}
	r.MediaClient = &http.Client{Transport: maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Host+req.URL.Path)
		body := `{"code":0,"data":{"items":[{"upload_url":"https://bucket.cos.ap-beijing.myqcloud.com/upload","download_url":"https://bucket.cos.ap-beijing.myqcloud.com/audio.wav"}]}}`
		if req.Method == "PUT" {
			if req.Header.Get("Authorization") != "" || req.Header.Get("X-User-Id") != "" {
				t.Fatal("account credential leaked to object storage")
			}
			body = ""
		} else if req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("presign missing auth")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
	u, err := r.uploadMediaInput(context.Background(), "https://copilot.tencent.com", map[string]string{"Authorization": "Bearer fixture"}, map[string]any{"data": "UklGRg==", "mime": "audio/wav"})
	if err != nil || !strings.HasSuffix(u, "audio.wav") || len(calls) != 2 {
		t.Fatal(u, calls, err)
	}
	r.MediaClient = &http.Client{Transport: maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"items":[{"upload_url":"https://127.0.0.1/upload","download_url":"https://127.0.0.1/file"}]}}`))}, nil
	})}
	if _, err = r.uploadMediaInput(context.Background(), "https://copilot.tencent.com", nil, map[string]any{"data": "UklGRg==", "mime": "audio/wav"}); err == nil {
		t.Fatal("unsafe storage origin accepted")
	}
}

type signatureFixtureStream func(context.Context, map[string]string, map[string]any, string, upstream.LineFunc) error

func (f signatureFixtureStream) StreamUpstream(ctx context.Context, h map[string]string, b map[string]any, u string, y upstream.LineFunc) error {
	return f(ctx, h, b, u, y)
}
func TestChatSignaturesRestoreOnlyTheirOwnTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.info")
	os.WriteFile(path, []byte(fmt.Sprintf(`{"auth":{"accessToken":"fixture","domain":"www.workbuddy.cn","expiresAt":%d},"account":{"uid":"fixture"}}`, time.Now().Add(time.Hour).UnixMilli())), 0600)
	mgr := credentials.NewManager(path)
	p := pool.New(map[string]pool.Credential{"fixture": mgr}, "")
	r := &Runtime{Managers: map[string]*credentials.Manager{"fixture": mgr}, Pool: p}
	acc := p.Get("fixture")
	body := map[string]any{"model": "test", "messages": []any{map[string]any{"role": "user", "content": "question"}}}
	req, _ := http.NewRequest("POST", "http://example.invalid", nil)
	req.Header.Set("Authorization", "Bearer caller-a")
	req = WithRequestSessionIdentity(req, body)
	ctx := req.Context()
	r.UpstreamClient = signatureFixtureStream(func(ctx context.Context, h map[string]string, b map[string]any, u string, y upstream.LineFunc) error {
		for _, line := range []string{`{"choices":[{"index":0,"delta":{"reasoning_content":"thought","extra_fields":{"reasoning_detail":{"content_signature":"signature"},"_meta":{"a":1}}}}]}`, `{"choices":[{"index":0,"delta":{"content":"answer","extra_fields":{"reasoning_detail":{"text":"thought"},"_meta":{"b":2}}}}]}`, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`} {
			if err := y("data: " + line); err != nil {
				return err
			}
		}
		return y("data: [DONE]")
	})
	if _, err := r.Stream(ctx, acc, body, func(string) error { return nil }, AttemptOptions{}); err != nil {
		t.Fatal(err)
	}
	second := map[string]any{"model": "test", "messages": []any{map[string]any{"role": "assistant", "content": "answer"}, map[string]any{"role": "user", "content": "next"}}}
	scope := r.chatSignatureScope(ctx, acc, "test")
	restored, marks := r.chatSignatures.restore(scope, second)
	m := restored["messages"].([]any)[0].(map[string]any)
	extra, _ := m["extra_fields"].(map[string]any)
	detail, _ := extra["reasoning_detail"].(map[string]any)
	meta, _ := extra["_meta"].(map[string]any)
	if len(marks) != 1 || m["reasoning"] != "thought" || detail["content_signature"] != "signature" || detail["text"] != "thought" || len(meta) != 2 {
		t.Fatal("signature merge lost fields", m)
	}
	for _, messages := range [][]any{{map[string]any{"role": "assistant", "content": "answer", "reasoning": "different thought", "extra_fields": nil}}, {map[string]any{"role": "assistant", "content": "answer"}, map[string]any{"role": "assistant", "content": "answer"}}} {
		restored, marks := r.chatSignatures.restore(scope, map[string]any{"messages": messages})
		if len(marks) != 1 || marks[len(messages)-1] == nil {
			t.Fatal("duplicate text must only restore the latest matching turn")
		}
		if len(messages) == 1 && restored["messages"].([]any)[0].(map[string]any)["reasoning"] != "different thought" {
			t.Fatal("client reasoning changed")
		}
	}
	clientOwned := map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": "answer", "reasoning": "own thought", "extra_fields": map[string]any{"own": true}}}}
	if _, marks := r.chatSignatures.restore(scope, clientOwned); len(marks) != 0 {
		t.Fatal("client fields overwritten")
	}
	if _, exists := second["messages"].([]any)[0].(map[string]any)["extra_fields"]; exists {
		t.Fatal("caller input mutated")
	}
	for _, foreign := range []string{scope + "other-key", r.chatSignatureScope(ctx, acc, "other-model")} {
		if _, found := r.chatSignatures.restore(foreign, second); len(found) > 0 {
			t.Fatal("scope crossed")
		}
	}
	mixed := map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": []any{"ans", map[string]any{"type": "text", "text": "wer"}}}}}
	if _, marks := r.chatSignatures.restore(scope, mixed); len(marks) != 1 {
		t.Fatal("mixed text blocks lost their signature")
	}
	for _, partial := range []bool{false, true} {
		sends := 0
		r.UpstreamClient = signatureFixtureStream(func(ctx context.Context, h map[string]string, b map[string]any, u string, y upstream.LineFunc) error {
			sends++
			if partial {
				if err := y(`data: {"choices":[{"delta":{"content":"first"}}]}`); err != nil {
					return err
				}
				return &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"code":11159}`)}
			}
			return &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"error":{"message":"invalid request"},"request":{"messages":[{"content":"thinking_signature_invalid"}]}}`)}
		})
		started, err := r.Stream(ctx, acc, second, func(string) error { return nil }, AttemptOptions{})
		if err == nil || sends != 1 || started != partial {
			t.Fatal("unexpected signature replay", partial, sends, started, err)
		}
	}
	var attempts int
	r.UpstreamClient = signatureFixtureStream(func(ctx context.Context, h map[string]string, b map[string]any, u string, y upstream.LineFunc) error {
		attempts++
		m := b["messages"].([]any)[0].(map[string]any)
		if attempts == 1 {
			if m["extra_fields"] == nil {
				t.Fatal("not restored")
			}
			return &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"code":11159,"message":"BAD_SIGNATURE"}`)}
		}
		if m["extra_fields"] != nil {
			t.Fatal("rejected local signature retained")
		}
		return y(`data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
	})
	if _, err := r.Stream(ctx, acc, second, func(string) error { return nil }, AttemptOptions{}); err != nil || attempts != 2 {
		t.Fatal("bounded recovery failed", err, attempts)
	}
	if _, marks := r.chatSignatures.restore(scope, second); len(marks) > 0 {
		t.Fatal("refused signature not evicted")
	}
}
func TestSpeechWireFormatsAndRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "speech.info")
	os.WriteFile(path, []byte(fmt.Sprintf(`{"auth":{"accessToken":"fixture","domain":"www.workbuddy.cn","expiresAt":%d},"account":{"uid":"fixture"}}`, time.Now().Add(time.Hour).UnixMilli())), 0600)
	mgr := credentials.NewManager(path)
	r := &Runtime{Managers: map[string]*credentials.Manager{"fixture": mgr}, Pool: pool.New(map[string]pool.Credential{"fixture": mgr}, "")}
	var calls int
	refuse := false
	asrFailure := false
	r.MediaClient = &http.Client{Transport: maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Header.Get("User-Agent") != "node" || req.Header.Get("Authorization") != "Bearer fixture" || req.Header.Get("X-User-Id") != "fixture" {
			t.Fatal("wrong app headers")
		}
		if refuse {
			return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("refused"))}, nil
		}
		if req.URL.Path == "/agenttool/v1/tts" {
			var b map[string]string
			json.NewDecoder(req.Body).Decode(&b)
			if len([]byte(b["text"])) > 1000 {
				t.Fatal("chunk too large")
			}
			pcm := []byte{0, 0, 1, 0}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("event: audio\ndata: " + base64.StdEncoding.EncodeToString(pcm) + "\n\nevent: done\ndata: {}\n\n"))}, nil
		}
		if req.URL.Path != "/agenttool/v1/asr" {
			t.Fatal("unexpected route")
		}
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		part, err := reader.NextPart()
		if err != nil || part.FormName() != "audio" || part.Header.Get("Content-Type") != "audio/wav" || part.FileName() != "voice.wav" {
			t.Fatal("wrong audio form")
		}
		data, _ := io.ReadAll(part)
		if !bytes.Equal(data, []byte("wave")) {
			t.Fatal("audio changed")
		}
		body := `{"code":0,"text":"hello"}`
		if asrFailure {
			body = `{"code":15053,"msg":"ASR recognition failed"}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	text := strings.Repeat("你好。", 500)
	parts := spokenParts(text)
	for _, part := range parts {
		if len(part) > 1000 {
			t.Fatal("UTF8 split oversized")
		}
	}
	for _, format := range []string{"wav", "pcm"} {
		payload, err := audioBody("speech", speechModel, map[string]any{"input": "你好", "response_format": format})
		if err != nil {
			t.Fatal(err)
		}
		result, err := r.CallAudio(t.Context(), provider.MediaRequest{Operation: "speech", Model: speechModel, AccountID: "fixture", Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		if format == "wav" {
			if string(result.Data[:4]) != "RIFF" || binary.LittleEndian.Uint32(result.Data[24:]) != 16000 || len(result.Data) != 48 {
				t.Fatal("WAV invalid")
			}
		} else if result.ContentType != "audio/pcm" || len(result.Data) != 6 {
			t.Fatal("PCM not 24kHz")
		}
	}
	for _, tc := range []struct {
		format string
		limit  int64
		size   int
		ok     bool
	}{{"wav", 100, 92, true}, {"pcm", 80, 72, true}, {"wav", 80, 0, false}} {
		r.cfg = &config.Config{MaxResponseBytes: tc.limit}
		payload, _ := audioBody("speech", speechModel, map[string]any{"input": strings.Repeat("x", 12000), "response_format": tc.format})
		result, err := r.CallAudio(t.Context(), provider.MediaRequest{Operation: "speech", Model: speechModel, AccountID: "fixture", Payload: payload})
		if (err == nil) != tc.ok || err == nil && len(result.Data) != tc.size {
			t.Fatal("audio output limit", tc, err, len(result.Data))
		}
	}
	r.cfg = nil
	for _, tc := range []struct {
		format string
		size   int64
	}{{"wav", 48}, {"pcm", 6}} {
		p, _ := audioBody("speech", speechModel, map[string]any{"input": "x", "response_format": tc.format})
		for _, limit := range []int64{tc.size, tc.size - 1} {
			r.cfg = &config.Config{MaxResponseBytes: limit}
			got, err := r.CallAudio(t.Context(), provider.MediaRequest{Operation: "speech", Model: speechModel, AccountID: "fixture", Payload: p})
			if (err == nil) != (limit == tc.size) || err == nil && int64(len(got.Data)) != tc.size {
				t.Fatal(tc, limit, err)
			}
		}
	}
	r.cfg = nil
	if _, err := audioBody("speech", speechModel, map[string]any{"input": "text", "response_format": "mp3"}); err == nil {
		t.Fatal("MP3 mislabeled")
	}
	payload, err := audioBody("transcription", transcribeModel, map[string]any{"audio_data": map[string]any{"raw": []byte("wave"), "mime": "audio/wav", "name": "voice.wav"}})
	if err != nil {
		t.Fatal(err)
	}
	request := provider.MediaRequest{Operation: "transcription", Model: transcribeModel, AccountID: "fixture", Payload: payload}
	result, err := r.CallAudio(t.Context(), request)
	if err != nil || string(result.Data) != `{"text":"hello"}` {
		t.Fatal("ASR result invalid", err, string(result.Data))
	}
	asrFailure = true
	if _, err = r.CallAudio(t.Context(), request); err == nil {
		t.Fatal("ASR business error ignored")
	}
	refuse = true
	before := calls
	if _, err = r.CallAudio(t.Context(), request); err == nil || calls != before+1 {
		t.Fatal("bare401 renewed or replayed")
	}
	before = calls
	ctx := provider.WithInvocation(t.Context(), provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error { return errors.New("revoked") }})
	if _, err = r.CallAudio(ctx, request); err == nil || calls != before {
		t.Fatal("revocation bypassed")
	}
	ctx = provider.WithInvocation(t.Context(), provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error {
		next := credentials.NewManager(path)
		r.Pool.AddAccount("fixture", next)
		r.SetManager("fixture", next)
		return nil
	}})
	if _, err = r.CallAudio(ctx, request); err == nil || calls != before {
		t.Fatal("dispatched with replaced credentials")
	}
}

func TestChatSignatureConcurrentReplacement(t *testing.T) {
	text := strings.Repeat("跨分块的正文", 1025)
	if signatureDigest(text) != sha256.Sum256([]byte(text)) {
		t.Fatal("long history anchor changed")
	}
	var s chatSignatureStore
	keep := func(version string) {
		tap := &chatSignatureTap{extra: map[string]any{"signature": version}}
		tap.text.WriteString(text)
		tap.reasoning.WriteString(version)
		s.keep("scope", tap)
	}
	keep("first")
	message := map[string]any{"role": "assistant", "content": text}
	body := map[string]any{"messages": []any{message, message}}
	old, marks := s.restore("scope", body)
	keep("new")
	s.unsigned(old, marks)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 80 {
			keep(fmt.Sprint(i))
		}
	})
	for range 40 {
		out, restored := s.restore("scope", body)
		messages := out["messages"].([]any)
		if len(restored) != 1 || restored[1] == nil || messages[0].(map[string]any)["extra_fields"] != nil {
			t.Fatal("inconsistent signature snapshot")
		}
		m := messages[1].(map[string]any)
		if m["reasoning"] != m["extra_fields"].(map[string]any)["signature"] || m["reasoning"] == "first" {
			t.Fatal("stale or mixed signature")
		}
	}
	wg.Wait()
}

func TestChatSignatureTapOwnsExtraAndDropsOverBudgetTurn(t *testing.T) {
	first := map[string]any{"thought": "signed"}
	var tap chatSignatureTap
	tap.readDelta(map[string]any{"content": "text", "extra_fields": map[string]any{"vendor": first}})
	tap.readDelta(map[string]any{"extra_fields": map[string]any{"vendor": map[string]any{"next": "more"}}, "tool_calls": []any{map[string]any{"id": "c1"}}})
	if len(first) != 1 || len(tap.extra["vendor"].(map[string]any)) != 2 || tap.text.Len() != 0 {
		t.Fatal("signature merge mutated a decoded frame or kept unneeded text")
	}
	for _, delta := range []map[string]any{
		{"tool_calls": []any{map[string]any{"id": "c2"}}},
		{"extra_fields": map[string]any{"nested": []any{map[string]any{"sig": "x"}}}},
		{"reasoning": "over budget"},
	} {
		tap.metadataBytes = chatSignatureBytes - 1
		tap.readDelta(delta)
		tap.readDelta(map[string]any{"content": "next", "extra_fields": first})
		if !tap.failed || tap.extra != nil || tap.idsSeen != nil || tap.ids != nil || tap.text.Len()+tap.reasoning.Len() != 0 {
			t.Fatal("partial capture retained")
		}
		tap = chatSignatureTap{}
	}
}

func TestChatSignatureStorageIsBoundedAndSkipsOversizedCapture(t *testing.T) {
	var cache chatSignatureStore
	for i := 0; i < 2050; i++ {
		tap := &chatSignatureTap{extra: map[string]any{"signature": "value"}, ids: []string{fmt.Sprint(i)}}
		cache.keep("scope", tap)
	}
	if cache.order.Len() != 2048 || cache.used <= 0 || cache.used > chatSignatureBytes {
		t.Fatal("signature budget exceeded")
	}
	if _, marks := cache.restore("scope", map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "0"}}}}}); len(marks) != 0 {
		t.Fatal("oldest signature retained")
	}
	tap := &chatSignatureTap{extra: map[string]any{"signature": "value"}, failed: true}
	before := cache.order.Len()
	cache.keep("scope", tap)
	if cache.order.Len() != before || !tap.failed {
		t.Fatal("oversized response cached")
	}
}

func TestWorkBuddyModelStatePreservesSafeErrorDetails(t *testing.T) {
	raw := []byte(`{"code":11133,"msg":"参数错误","requestId":"fixture-id","extError":{"message":"缺少工具 ID","param":"call_id","code":400001,"Request":{"body":"private request"},"Response":{"body":"private response"}}}`)
	if kind := ClassifyUpstream(400, raw, nil); kind != ErrModelState {
		t.Fatal(kind)
	}
	result := SafeErr(raw, 400)["error"].(map[string]any)
	msg, _ := result["message"].(string)
	if result["code"] != 11133 || result["request_id"] != "fixture-id" || !strings.Contains(msg, "缺少工具 ID") || !strings.Contains(msg, "call_id") || !strings.Contains(msg, "400001") || strings.Contains(msg, "private") {
		t.Fatal(result)
	}
	if msg := UpstreamErrorText(400, raw); strings.Contains(msg, "private") || !strings.Contains(msg, "11133") || !strings.Contains(msg, "缺少工具 ID") {
		t.Fatal(msg)
	}
}

func TestSpeechAndSignatureUpstreamEdges(t *testing.T) {
	for _, tc := range []struct{ line, reasoning string }{
		{`{"choices":[{"delta":{"reasoning":"a"},"message":{"reasoning":"b","extra_fields":{"signature":"s"}}}]}`, "ab"},
		{`{"choices":[{"delta":{"reasoning":"a","extra_fields":{"signature":"s"}},"message":{"reasoning":"a","extra_fields":{"signature":"s"}}}]}`, "a"},
	} {
		var tap chatSignatureTap
		tap.observe(t.Context(), "data: "+tc.line)
		if tap.reasoning.String() != tc.reasoning || tap.extra["signature"] != "s" {
			t.Fatal("signed reply fields changed", tap.reasoning.String(), tap.extra)
		}
	}
	if _, err := audioBody("speech", speechModel, map[string]any{"input": "\ufeff\u2003"}); err == nil {
		t.Fatal("blank spoken text accepted")
	}
	if parts := spokenParts("\ufeff\u2003hello\ufeff"); len(parts) != 1 || parts[0] != "hello" {
		t.Fatal("unexpected spoken text", parts)
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer secret")
	headers.Set("X-API-Key", "private-value")
	for _, raw := range []string{`{"code":15053,"msg":"speech failed"}`, `{"error":{"message":"token secret and private-value must not leak"}}`, `{"debug":{"account":"hidden"}}`, "plain refusal"} {
		err := speechFailure(502, []byte(raw), "upstream", headers)
		body, _ := json.Marshal(err.(*provider.APIError).Body)
		if strings.Contains(string(body), "secret") || strings.Contains(string(body), "private-value") || strings.Contains(string(body), "hidden") {
			t.Fatal("credential leaked")
		}
	}
	var got bytes.Buffer
	err := readSpoken(t.Context(), io.NopCloser(strings.NewReader("event: error\ndata: recognition unavailable\n\n")), &got, "wav", 1024, nil)
	var errorBody []byte
	if ae, ok := err.(*provider.APIError); ok {
		errorBody, _ = json.Marshal(ae.Body)
	}
	if err == nil || got.Len() != 0 || !strings.Contains(string(errorBody), "recognition unavailable") {
		t.Fatal("error event message lost", err)
	}
	for _, raw := range []string{"thinking_signature_invalid", `{"error":{"message":"Invalid signature in thinking"}}`, `{"error":{"details":"{\"internal_code\":11159}"}}`, "block is bound to a different conversation"} {
		if !rejectsChatSignature([]byte(raw)) {
			t.Fatal("signature recovery missing", raw)
		}
	}
	for _, raw := range []string{"rate limit", "unknown error", `{"error":{"message":"invalid request"},"request":{"messages":[{"content":"thinking_signature_invalid"}]}}`} {
		if rejectsChatSignature([]byte(raw)) {
			t.Fatal("unrelated recovery")
		}
	}
}

func TestSignatureRestoredOnceAcrossAliases(t *testing.T) {
	var cache chatSignatureStore
	tap := &chatSignatureTap{ids: []string{"call1", "call2"}, extra: map[string]any{"signature": "fixture"}}
	tap.reasoning.WriteString(strings.Repeat("x", 4096))
	cache.keep("s", tap)
	var messages []any
	for i := range 64 {
		messages = append(messages, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": []string{"call1", "call2"}[i%2]}}})
	}
	body := map[string]any{"messages": messages}
	out, marks := cache.restore("s", body)
	b, _ := json.Marshal(out)
	if len(marks) != 1 || marks[63] == nil || bytes.Count(b, []byte("fixture")) != 1 || messages[63].(map[string]any)["reasoning"] != nil {
		t.Fatal(len(marks), len(b))
	}
}

func TestCloudAccountDisplay(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	file := filepath.Join(dir, "auth.info")
	data := []byte(`{"auth":{"accessToken":"test","domain":"acme.copilot.qq.com","enterpriseId":"e"},"account":{"uid":"test","nickname":"admin","displayName":"Example","enterpriseId":"e"}}`)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if _, err := PersistAccountFor(db, "test", doc); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetAccount("test")
	if err != nil || row["nickname"] != "Example" {
		t.Fatal(err, row["nickname"])
	}
	m := credentials.NewManager(file)
	p := pool.New(map[string]pool.Credential{"test": m}, dir)
	for range 2 {
		row := p.AllAccounts()[0]
		if row["nickname"] != "Example" || row["enterprise_host"] != "acme.copilot.qq.com" {
			t.Fatal(row)
		}
		p.AddAccount("test", m)
	}
}

func TestModelCooldownStatusSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "model-status.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mgr := credentials.NewManager(filepath.Join(dir, "a.info"))
	p := pool.New(map[string]pool.Credential{"a": mgr, "b": mgr}, "")
	rt := &Runtime{Managers: map[string]*credentials.Manager{"a": mgr, "b": mgr}, Pool: p}
	rt.Configure(&config.Config{}, db, NewSessionRouter())
	scope := map[string]bool{"a": true}
	for _, tc := range []struct {
		model, raw   string
		status, want int
	}{
		{"denied", `{"code":11158}`, 400, 403},
		{"blocked", `{"code":11102}`, 400, 404},
		{"service", `{"code":11134}`, 500, 503},
		{"rate", `{"code":6004}`, 429, 429},
		{"hint", `{"msg":"service info not found","requestId":"11102"}`, 400, 503},
	} {
		rt.PenalizeAccount(p.Get("a"), tc.model, &upstream.UpstreamError{StatusCode: tc.status, Raw: []byte(tc.raw)})
		rt.Configure(&config.Config{}, db, NewSessionRouter())
		e := rt.accountUnavailable(tc.model, scope, nil)
		if e.Status != tc.want || (e.RetryAfter > 0) != (tc.want == 429) {
			t.Fatal(tc.model, e.Status, e.RetryAfter)
		}
	}
	rt.PenalizeAccount(p.Get("b"), "denied", &upstream.UpstreamError{StatusCode: 429, Raw: []byte(`{"code":6004}`)})
	if e := rt.accountUnavailable("denied", map[string]bool{"a": true, "b": true}, nil); e.Status != 503 || e.RetryAfter != 0 {
		t.Fatal("mixed reasons", e)
	}
	for _, status := range []int{500, 404, 403} {
		p.ClearCooldown("a")
		rt.PenalizeAccount(p.Get("a"), "other", &upstream.UpstreamError{StatusCode: status, Raw: []byte("upstream failure")})
		if e := rt.accountUnavailable("other", scope, nil); e.Status != 503 || e.RetryAfter != 0 {
			t.Fatal("fault advertised as rate limit", status, e)
		}
	}
}
