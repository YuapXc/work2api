package runtime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"work2api/internal/config"
	"work2api/internal/core/provider"
	"work2api/internal/requestdiag"
	"work2api/internal/store"
	"work2api/internal/workbuddy/credentials"
	"work2api/internal/workbuddy/models"
	"work2api/internal/workbuddy/pool"
	"work2api/internal/workbuddy/upstream"
)

func freeWindowFixture(t *testing.T) (*Runtime, *pool.Account, *int) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.New(filepath.Join(dir, "free.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	path := filepath.Join(dir, "intl.info")
	raw := fmt.Sprintf(`{"auth":{"accessToken":"fixture","domain":"www.workbuddy.ai","expiresAt":%d},"account":{"uid":"intl"}}`, time.Now().Add(14*24*time.Hour).UnixMilli())
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := credentials.NewManager(path)
	p := pool.New(map[string]pool.Credential{"intl": mgr}, "")
	price := 0
	r := &Runtime{Pool: p, Managers: map[string]*credentials.Manager{"intl": mgr}}
	r.Catalog = models.NewWithCatalogClient(p, db, &http.Client{Transport: maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"code":0,"data":{"models":[{"id":"deepseek-v4.1-flash","credits":%d},{"id":"kimi-k3.2-flash","credits":0.1},{"id":"other","credits":0}],"agents":[{"name":"cli","models":["deepseek-v4.1-flash","kimi-k3.2-flash","other"]}]}}`, price)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	r.Configure(&config.Config{DataDir: dir}, db, NewSessionRouter())
	r.Catalog.Refresh()
	a := p.Get("intl")
	if a.Profile != "intl-work" || !r.ModelFree(a, pool.FreeDeepSeek) || r.ModelFree(a, pool.FreeKimi) {
		t.Fatal("invalid fixture", a.Profile, r.Catalog.AccountCosts(a.Profile, a.UID))
	}
	return r, a, &price
}

func TestFreeWindowUsageAndRestart(t *testing.T) {
	r, a, price := freeWindowFixture(t)
	args := LogArgs{Ctx: t.Context(), Acc: a, Model: pool.FreeDeepSeek, T0: time.Now(), Status: "ok", Usage: map[string]any{"prompt_tokens": 100, "prompt_tokens_details": map[string]any{"cached_tokens": 80}, "completion_tokens": 20}}
	r.LogUsage(args)
	args.Status = "error"
	r.LogUsage(args)
	args.Status = "ok"
	args.Ctx = provider.WithInvocation(t.Context(), provider.Invocation{Diagnostic: true})
	r.LogUsage(args)
	args.Ctx = t.Context()
	args.Model = pool.FreeKimi
	r.LogUsage(args)
	args.Model = pool.FreeDeepSeek
	args.Usage = map[string]any{"prompt_tokens": 80}
	r.LogUsage(args)
	args.Usage = map[string]any{"prompt_tokens": 10, "completion_tokens": 20, "credit": 0.2}
	r.LogUsage(args)
	args.Usage = map[string]any{"input_tokens": 10, "cache_read_input_tokens": 30, "output_tokens": 20}
	args.Status = "incomplete"
	r.LogUsage(args)
	want := r.Pool.WindowEstimates(nowSec())[a.UID]
	if len(want) != 1 || want[0].Used != 180 {
		t.Fatal(want)
	}
	r.Pool = pool.New(map[string]pool.Credential{a.UID: a.Mgr}, "")
	r.restoreFreeWindows()
	got := r.Pool.WindowEstimates(nowSec())[a.UID]
	if len(got) != 1 || got[0] != want[0] {
		t.Fatal("restart", got, want)
	}
	if visible := r.AccountsForDisplay()[0]["free_windows"]; visible == nil {
		t.Fatal("missing estimate without credit packages")
	}
	*price = 1
	r.Catalog.Refresh()
	if visible := r.AccountsForDisplay()[0]["free_windows"]; visible != nil {
		t.Fatal("estimate despite paid quote", visible)
	}
}

func TestFreeWindowCreditIsolation(t *testing.T) {
	r, a, _ := freeWindowFixture(t)
	r.Pool.OnCreditExhaustion(a.UID, 3600)
	check := func(model string, want bool) {
		t.Helper()
		for _, scope := range []map[string]bool{nil, {a.UID: true}} {
			for _, session := range []string{"", "sticky"} {
				got, e := r.PickAccountExcludingIn(model, session, nil, scope)
				if (got == a && e == nil) != want {
					t.Fatalf("%s scope=%v session=%q want %v: %v", model, scope, session, want, e)
				}
			}
			choose, e := r.AccountSelector(model, a.UID, nil, scope)
			if e != nil {
				t.Fatal(e)
			}
			got, e := choose(nil)
			if (got == a && e == nil) != want {
				t.Fatalf("admission %s want %v: %v", model, want, e)
			}
		}
	}
	check(pool.FreeDeepSeek, true)
	check(pool.FreeKimi, false)
	check("auto", false)
	r.Pool.OnFailure(a.UID, 90)
	check(pool.FreeDeepSeek, false)
	r.Pool.ClearCooldown(a.UID)
	r.Pool.OnCreditExhaustion(a.UID, 3600)
	r.Pool.SetEnabled(a.UID, false, "disabled")
	check(pool.FreeDeepSeek, false)
	r.Pool.SetEnabled(a.UID, true, "")
	check(pool.FreeDeepSeek, true)
	data := r.AdminData(t.Context())
	row := data.Accounts[0]
	if row["healthy"] != true || row["cooldown_until"] != float64(0) || row["paid_cooldown_until"] != a.CooldownUntil || !data.Budgets[0].Deferred {
		t.Fatal("paid cooldown lost", row)
	}
	for _, m := range data.Models {
		s := m["accounts"].([]map[string]any)[0]
		free := m["id"] == pool.FreeDeepSeek || m["id"] == "other"
		if s["healthy"] != free || (s["cooldown_until"].(float64) > nowSec()) == free {
			t.Fatal(m)
		}
	}
	r.Pool.ObserveFree(a, pool.FreeDeepSeek, nowSec(), 23)
	reset := time.Now().Add(time.Hour).In(time.FixedZone("UTC+8", 8*3600))
	r.PenalizeAccount(a, pool.FreeDeepSeek, &upstream.UpstreamError{StatusCode: 429, Raw: []byte(`{"code":6004,"msg":"将在 ` + reset.Format("2006-01-02 15:04:05") + ` UTC+8 重置"}`)})
	check(pool.FreeDeepSeek, false)
	if got := r.AccountsForDisplay()[0]["free_windows"].([]pool.WindowEstimate)[0].LimitedUntil; got != float64(reset.Unix()) {
		t.Fatal("actual reset lost", got)
	}
	if w := r.Pool.WindowEstimates(float64(reset.Unix()))[a.UID][0]; w.Used != 0 || w.Reset != 0 {
		t.Fatal("estimated window outlasted the upstream reset", w)
	}
	check("other", true)
	r.PenalizeAccount(a, "other", &upstream.UpstreamError{StatusCode: 400, Raw: []byte(`{"code":11158}`)})
	check("other", false)
	if r.AccountHealthy(a, nowSec()) {
		t.Fatal("all free models are cooling")
	}
}

func TestFreeWindowLastDispatchCheck(t *testing.T) {
	r, a, price := freeWindowFixture(t)
	r.Pool.OnCreditExhaustion(a.UID, 3600)
	calls := 0
	r.UpstreamClient = signatureFixtureStream(func(context.Context, map[string]string, map[string]any, string, upstream.LineFunc) error {
		calls++
		return nil
	})
	ctx := provider.WithInvocation(t.Context(), provider.Invocation{Check: func(context.Context, provider.AccountRef, string) error {
		if *price == 0 {
			*price = 1
			r.Catalog.Refresh()
		}
		return nil
	}})
	_, err := r.OpenUpstream(ctx, a, map[string]any{"model": pool.FreeDeepSeek}, pool.FreeDeepSeek, "", func(string) error { return nil }, nil)
	if err == nil || calls != 0 || a.CooldownFor(true) > nowSec() {
		t.Fatal("price change reached transport or penalized account", err, calls)
	}
	r.Pool.ClearCooldown(a.UID)
	*price = 0
	r.Catalog.Refresh()
	_, err = r.OpenUpstream(ctx, a, map[string]any{"model": pool.FreeDeepSeek}, pool.FreeDeepSeek, "", func(string) error { return nil }, nil)
	if err == nil || calls != 0 {
		t.Fatal("free quote became paid before dispatch", err, calls)
	}
}

func TestFreeWindowDispatchPriceAndStartedRefusal(t *testing.T) {
	for _, started := range []bool{false, true} {
		r, a, price := freeWindowFixture(t)
		calls := 0
		r.UpstreamClient = signatureFixtureStream(func(ctx context.Context, h map[string]string, b map[string]any, url string, y upstream.LineFunc) error {
			calls++
			if started {
				if err := y(`data: {"choices":[{"delta":{"content":"first"}}]}`); err != nil {
					return err
				}
			}
			*price = 1
			r.Catalog.Refresh()
			if !started {
				return &upstream.UpstreamError{StatusCode: 402}
			}
			return &upstream.UpstreamError{StatusCode: 429, Raw: []byte(`{"code":14018}`)}
		})
		d := &requestdiag.RequestDiagnostics{}
		ctx := context.WithValue(t.Context(), requestdiag.RequestDiagnosticsKey{}, d)
		_, err := r.OpenUpstream(ctx, a, map[string]any{"model": pool.FreeDeepSeek}, pool.FreeDeepSeek, "", func(string) error { return nil }, nil)
		if err == nil || calls != 1 || a.CooldownUntil != 0 || r.ModelCooldownUntil(a.UID, pool.FreeDeepSeek) <= nowSec() || d.BillingCoefficient == nil || *d.BillingCoefficient != 0 {
			t.Fatal("rejection affected another model or retried", started, calls, err)
		}
	}
}
