package qoder

import (
	"context"
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"work2api/internal/core/provider"
	"work2api/internal/qoder/account"
	"work2api/internal/qoder/bridge"
	"work2api/internal/qoder/checkin"
	"work2api/internal/qoder/localcred"
)

func TestGlobalAccountCheckinDoesNotSendTokenToCN(t *testing.T) {
	previous := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	defer account.SetDataRoot(previous)
	a := &account.Account{ID: "global-checkin-fixture", Region: account.RegionGlobal, Name: "global"}
	if err := account.Save(a); err != nil {
		t.Fatal(err)
	}
	if err := account.SaveSecret(a.ID, "dt-global-fixture"); err != nil {
		t.Fatal(err)
	}
	results := checkin.CheckinAllContext(context.Background())
	if len(results) != 1 || results[0].Status != "unsupported" {
		t.Fatal(results)
	}
}

func TestAutomaticCheckinTracksWaitingAndIneligibleSeparately(t *testing.T) {
	now := time.Now()
	future := now.Add(20 * time.Minute).Truncate(time.Second)
	var free, paid, waiting autoCheckinState
	free = free.after(map[string]any{"status": "ineligible"}, now)
	paid = paid.after(map[string]any{"status": "error"}, now)
	waiting = waiting.after(map[string]any{"status": "scheduled", "retry_at": future.Unix()}, now)
	if !free.settled || paid.settled || paid.attempts != 1 || !paid.next.Equal(now.Add(time.Hour)) ||
		waiting.settled || waiting.attempts != 0 || !waiting.next.Equal(future) {
		t.Fatal(free, paid, waiting)
	}
	paid = paid.after(map[string]any{"status": "error"}, now)
	paid = paid.after(map[string]any{"status": "error"}, now)
	if !paid.settled || paid.attempts != 3 {
		t.Fatal(paid)
	}
}

func TestUsageCreditsFollowBillableAndUpstreamOrder(t *testing.T) {
	for _, tc := range []struct {
		usage map[string]any
		want  float64
	}{
		{map[string]any{"credits": 0.0, "original_credits": 2.25}, 0},
		{map[string]any{"credits": 1.5, "original_credits": 2.25}, 1.5},
		{map[string]any{"credit": 0.0, "credits": 1.5}, 0},
		{map[string]any{"billable": false, "original_credits": 2.25}, 0},
	} {
		if got := billedCredits(tc.usage); got == nil || *got != tc.want {
			t.Fatal(tc, got)
		}
	}
	if got := billedCredits(map[string]any{"original_credits": 2.25, "billable": true}); got != nil {
		t.Fatal("unknown credits became zero")
	}
}

func TestAccountRowReflectsCredentialScopedCooldown(t *testing.T) {
	previous := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	t.Cleanup(func() { account.SetDataRoot(previous) })
	id := "health-fixture"
	acct := &account.Account{ID: id, Region: account.RegionCN}
	secret := `{"device_token":"token","refresh_token":"first"}`
	r := &Runtime{quotaInflight: map[string]bool{id: true}, accountCooldowns: map[[32]byte]time.Time{}}
	until := time.Now().Add(time.Minute)
	r.accountCooldowns[modelCatalogKey(acct, secret)] = until
	row := r.accountRow(id, "fixture", string(acct.Region), "native", "device", true, secret)
	if row["healthy"] != false || row["has_secret"] != true || row["cooldown_until"] != float64(until.UnixMilli())/1000 {
		t.Fatal("cooldown not reflected", row)
	}
	for _, current := range []string{`{"device_token":"token","refresh_token":"rotated"}`, ""} {
		row = r.accountRow(id, "fixture", string(acct.Region), "native", "device", true, current)
		if row["healthy"] != (current != "") || row["cooldown_until"] != nil {
			t.Fatal("stale credential cooldown leaked", row)
		}
	}
	r.accountCooldowns[modelCatalogKey(acct, secret)] = time.Now().Add(-time.Second)
	row = r.accountRow(id, "fixture", string(acct.Region), "native", "device", true, secret)
	if row["healthy"] != true || row["cooldown_until"] != nil {
		t.Fatal("expired cooldown remained unhealthy", row)
	}
	localID := "qoder-local-cn"
	r.quotaInflight[localID] = true
	r.accountCooldowns[modelCatalogKey(&account.Account{ID: localID, Region: account.NormalizeRegion("cn")}, "local-token")] = until
	row = r.accountRow(localID, "local", "cn", "local", "device", false, "local-token")
	if row["healthy"] != false {
		t.Fatal("local cooldown identity mismatch", row)
	}
}

func TestCatalogEmptySnapshotAndAccountIsolation(t *testing.T) {
	previous := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	t.Cleanup(func() { account.SetDataRoot(previous) })
	a := &account.Account{ID: "catalog-one", Region: account.Region("cn")}
	if err := account.Save(a); err != nil {
		t.Fatal(err)
	}
	if err := account.SaveSecret(a.ID, "test-secret"); err != nil {
		t.Fatal(err)
	}
	if err := account.SetActive(a.ID); err != nil {
		t.Fatal(err)
	}
	r := &Runtime{modelCacheLoaded: true, modelCacheKey: modelCatalogKey(a, "test-secret")}
	if got := r.Models(context.Background()); len(got) != 0 {
		t.Fatal("empty live snapshot revived fallback", got)
	}
	r.modelCache = []provider.CatalogModel{{ID: "qoder/authorized", Extra: map[string]any{"enable": true}}}
	r.markCatalogStale(r.modelCacheKey)
	other := &account.Account{ID: "catalog-two", Region: account.Region("cn")}
	if err := account.Save(other); err != nil {
		t.Fatal(err)
	}
	if err := account.SaveSecret(other.ID, "other-secret"); err != nil {
		t.Fatal(err)
	}
	otherKey := modelCatalogKey(other, "other-secret")
	r.accountModels = map[[32]byte]accountModelSnapshot{otherKey: {
		accountID: other.ID, catalog: []provider.CatalogModel{{ID: "qoder/other"}},
	}}
	byAccount := map[string]map[string]provider.CatalogModel{}
	got := r.catalogModels(nil, byAccount)
	if len(got) != 2 || len(byAccount[a.ID]) != 1 || len(byAccount[other.ID]) != 1 ||
		byAccount[a.ID]["qoder/authorized"].ID == "" || byAccount[other.ID]["qoder/other"].ID == "" {
		t.Fatalf("account catalogs were merged into each other: %#v", byAccount)
	}
	delete(r.accountModels, otherKey)
	got = r.Models(context.Background())
	if len(got) != 1 || got[0].Extra["catalog_stale"] != true {
		t.Fatal("last trusted snapshot not retained as stale", got)
	}
	got[0].Extra["enable"] = false
	if r.modelCache[0].Extra["enable"] != true {
		t.Fatal("catalog caller mutated runtime cache")
	}
	local := &account.Account{ID: "qoder-local-cn", Region: account.RegionCN}
	r.localOnce.Do(func() {})
	r.localCreds = []localcred.Credential{{Region: "cn", DeviceToken: "desktop-secret"}}
	localKey := modelCatalogKey(local, "desktop-secret")
	r.accountModels[localKey] = accountModelSnapshot{accountID: local.ID, catalog: []provider.CatalogModel{{ID: "qoder/desktop"}}}
	got = r.Models(context.Background())
	if len(got) != 2 || got[1].ID != "qoder/desktop" {
		t.Fatal("non-active desktop account catalog was lost", got)
	}
	delete(r.accountModels, localKey)
	if err := account.SaveSecret(a.ID, "rotated-secret"); err != nil {
		t.Fatal(err)
	}
	got = r.Models(context.Background())
	if len(got) != 2 || got[0].ID == "qoder/authorized" || got[0].Extra["catalog_source"] != "fallback" {
		t.Fatal("credential rotation reused old catalog", got)
	}
}

func TestCatalogNameResolvesOnlyOneVisiblePhysicalModel(t *testing.T) {
	previous := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	t.Cleanup(func() { account.SetDataRoot(previous) })
	r := &Runtime{accountModels: map[[32]byte]accountModelSnapshot{}, bridgeGeneration: map[string]uint64{"old": 1}}
	add := func(id, key, name string) {
		r.accountModels[sha256.Sum256([]byte(id))] = accountModelSnapshot{accountID: id, models: map[string]bool{key: true}, names: catalogNames([]provider.CatalogModel{{ID: "qoder/" + key, Name: name}})}
	}
	add("one", "qmodel_latest", "Qwen4-Max-Preview")
	add("two", "jmodel", "Qwen4 Max Preview")
	add("old", "retired", "Old SKU")
	visible := func(id, uid string) bool { return id == "qoder/qmodel_latest" && uid == PortalAccountUID("one") }
	for _, name := range []string{"qoder/Qwen4_Max Preview", "qoder/qwen4maxpreview", "qoder/qmodel_latest"} {
		if key, ok, err := r.ResolveCatalogName(provider.ProtocolResponses, name, visible); err != nil || !ok || key != "qoder/qmodel_latest" {
			t.Fatal(name, key, err)
		}
	}
	if _, _, err := r.ResolveCatalogName(provider.ProtocolChat, "qoder/Qwen4-Max-Preview", nil); err == nil {
		t.Fatal("ambiguous name selected a SKU")
	}
	if key, _, _ := r.ResolveCatalogName(provider.ProtocolChat, "qoder/Old SKU", nil); key == "qoder/retired" {
		t.Fatal("stale credential used")
	}
	cold := &Runtime{}
	for _, tc := range []struct {
		name, target string
		known        bool
	}{
		{"Qwen4-Max-Preview", "qmodel_latest", true}, {"Qwen4 Max", "qmodel_latest", true},
		{"Step_5 Preview", "jmodel", true}, {"DeepSeek-V4-Pro", "dmodel", true}, {"Sonus", "sonus", false},
		{"Future-SKU", "future-sku", false}, {"Qwen4-Max-Unlisted", "qwen4-max-unlisted", false},
	} {
		if key, known, err := cold.ResolveCatalogName(provider.ProtocolChat, "qoder/"+tc.name, nil); err != nil || known != tc.known || key != "qoder/"+tc.target || bridge.MapModel("codex", tc.name) != tc.target {
			t.Fatal(tc, key, known, err)
		}
	}
	if err := account.SaveSettings(&account.Settings{ModelMappings: map[string]map[string]string{"claude": {"Qwen4-Max-Preview": "manual"}}}); err != nil {
		t.Fatal(err)
	}
	if key, _, err := r.ResolveCatalogName(provider.ProtocolAnthropic, "qoder/Qwen4-Max-Preview", nil); err != nil || key != "qoder/manual" {
		t.Fatal(key, err)
	}
	add("fresh-step", "jmodel", "Step-5")
	if key, known, err := r.ResolveCatalogName(provider.ProtocolResponses, "qoder/hmodel", visible); err != nil || known || key != "qoder/hmodel" {
		t.Fatal("replacement escaped scope", key, known, err)
	}
	if key, known, err := r.ResolveCatalogName(provider.ProtocolResponses, "qoder/hmodel", nil); err != nil || !known || key != "qoder/jmodel" {
		t.Fatal("old physical key did not follow Step-5", key, known, err)
	}
	add("old-step", "hmodel", "HungerG")
	if key, known, err := r.ResolveCatalogName(provider.ProtocolResponses, "qoder/hmodel", nil); err != nil || !known || key != "qoder/hmodel" {
		t.Fatal("live old key lost to the alias", key, known, err)
	}
}

func TestQuotaEntryIncludesEveryCreditBucket(t *testing.T) {
	for _, value := range []int64{1800000000000, 1800000000} {
		e := buildQuotaEntry(&account.QuotaInfo{ExpiresAt: value, DedicatedPackages: []account.QuotaPackage{{Remaining: 1, ExpireAt: value}}})
		if e.expiresAt != 1800000000 || e.packages[0]["expire_at"] != float64(1800000000) {
			t.Fatal("expiry units disagree", value, e)
		}
	}
	for _, value := range []int64{0, -1, 253402214400000} {
		e := buildQuotaEntry(&account.QuotaInfo{ExpiresAt: value, DedicatedPackages: []account.QuotaPackage{{Remaining: 1, ExpireAt: value}}})
		if e.expiresAt != 0 || e.packages[0]["expire_at"] != nil {
			t.Fatal("unknown/sentinel expiry exposed", value, e)
		}
	}
	q := &account.QuotaInfo{
		UserQuota:         &account.QuotaBucket{Used: 100, Total: 2000, Remaining: 1900, ResetTime: "2026-11-01T00:00:00Z"},
		AddonQuota:        &account.QuotaBucket{Used: 50, Total: 300, Remaining: 250},
		DedicatedPackages: []account.QuotaPackage{{Label: "Qwen 专属积分", Used: 258, Total: 2000, Remaining: 1742, ExpireAt: 1800000000000}},
	}
	e := buildQuotaEntry(q)
	if e.total != 4300 || e.remaining != 3892 || len(e.packages) != 3 {
		t.Fatalf("incomplete aggregate: %+v", e)
	}
	var total, remaining float64
	for _, p := range e.packages {
		total += p["total"].(float64)
		remaining += p["remain"].(float64)
	}
	if total != e.total || remaining != e.remaining {
		t.Fatal("details do not reconcile with account total")
	}
	if e.packages[0]["reset_time"] != q.UserQuota.ResetTime {
		t.Fatal("subscription reset was lost")
	}
	if _, ok := e.packages[0]["expire_at"]; ok {
		t.Fatal("reset mislabeled as expiry")
	}
	if e.packages[2]["expire_at"] != float64(1800000000) {
		t.Fatal("package expiry not converted from milliseconds")
	}
	if empty := buildQuotaEntry(&account.QuotaInfo{}); len(empty.packages) != 0 || empty.remaining != 0 {
		t.Fatal("absent buckets created phantom credits")
	}
	q.UserQuota.Unit, q.AddonQuota.Unit = "tokens", "Credits"
	mixed := buildQuotaEntry(q)
	if !mixed.mixed || mixed.unit != "" || mixed.remaining != 0 || mixed.total != 0 ||
		mixed.packages[0]["unit"] != "tokens" || mixed.packages[1]["unit"] != "Credits" {
		t.Fatalf("mixed quota units were summed or dropped: %+v", mixed)
	}
}

type patExchangeTransport struct {
	body   string
	status int
}

func (f patExchangeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: f.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(f.body)), Request: r}, nil
}
func TestPATRejectsInvalidExchangeWithoutChangingActiveAccount(t *testing.T) {
	root := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	defer account.SetDataRoot(root)
	a := &account.Account{ID: "old", Name: "old", Active: true}
	if err := account.Save(a); err != nil {
		t.Fatal(err)
	}
	account.SaveSecret(a.ID, "original")
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	for _, body := range []string{`{}`, `{"id":"new"}`, `{"securityOauthToken":"session"}`, `{"code":401,"id":"new","securityOauthToken":"session"}`} {
		http.DefaultTransport = patExchangeTransport{body, 200}
		if _, err := New("error").AddAccountByToken(context.Background(), "fake-pat", map[string]any{"region": "cn"}); err == nil {
			t.Fatal("invalid exchange accepted", body)
		}
		list, _ := account.List()
		if len(list) != 1 || !list[0].Active || list[0].ID != "old" {
			t.Fatal("invalid import changed active state")
		}
	}
}
func TestPATReimportPreservesMetadataAndFailurePreservesSecret(t *testing.T) {
	root := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	defer account.SetDataRoot(root)
	created := time.Now().Add(-time.Hour).UTC()
	a := &account.Account{ID: "123User", Name: "Alias", Region: account.RegionCN, AuthMode: "pat", APIMode: "anthropic", Tags: []string{"tag"}, SortOrder: 4, CreatedAt: created}
	if err := account.Save(a); err != nil {
		t.Fatal(err)
	}
	account.SaveSecret(a.ID, "old-pat")
	transport := http.DefaultTransport
	http.DefaultTransport = patExchangeTransport{`{"id":"123","name":"User","securityOauthToken":"session"}`, 200}
	defer func() { http.DefaultTransport = transport }()
	if _, err := New("error").AddAccountByToken(context.Background(), "new-pat", map[string]any{"region": "cn"}); err != nil {
		t.Fatal(err)
	}
	got, _ := account.Get(a.ID)
	if got.Name != "Alias" || got.APIMode != "anthropic" || got.SortOrder != 4 || !got.CreatedAt.Equal(created) || len(got.Tags) != 1 || !got.Active {
		t.Fatal("reimport erased metadata", got)
	}
	// Prevent saving the account before any credential is overwritten.
	path := filepath.Join(account.DataRoot(), "accounts", a.ID+".json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := New("error").AddAccountByToken(context.Background(), "bad-replacement", map[string]any{"region": "cn"}); err == nil {
		t.Fatal("filesystem failure ignored")
	}
	secret, _ := account.GetSecret(a.ID)
	if secret != "new-pat" {
		t.Fatal("failed reimport destroyed previous credential")
	}
}

func TestPrivateFailoverEligibilityAndAffinityInvalidation(t *testing.T) {
	oldRoot := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	defer account.SetDataRoot(oldRoot)
	r := &Runtime{saltSet: true, bridges: map[string]*bridge.Bridge{}, bridgeKeys: map[string][32]byte{}, accountModels: map[[32]byte]accountModelSnapshot{}}
	r.localOnce.Do(func() {})
	save := func(id string, region account.Region, model string) *account.Account {
		a := &account.Account{ID: id, Region: region}
		if e := account.Save(a); e != nil {
			t.Fatal(e)
		}
		secret := "secret-" + id
		if e := account.SaveSecret(id, secret); e != nil {
			t.Fatal(e)
		}
		r.bridges[id] = &bridge.Bridge{}
		r.bridgeKeys[id] = sha256.Sum256([]byte(string(region) + "\x00" + secret))
		r.accountModels[modelCatalogKey(a, secret)] = accountModelSnapshot{models: map[string]bool{model: true}, expires: time.Now().Add(time.Minute)}
		return a
	}
	primary := save("primary", account.RegionCN, "qfmodel")
	save("a-global", account.RegionGlobal, "qfmodel")
	save("b-other-model", account.RegionCN, "other")
	backup := save("c-backup", account.RegionCN, "qfmodel")
	w := httptest.NewRecorder()
	_, missing := r.Serve(t.Context(), provider.ServeRequest{Writer: w, Protocol: provider.ProtocolChat, CatalogModelResolved: true, Payload: map[string]any{"model": "qoder/absent"}})
	if missing == nil || w.Code != 503 || !strings.Contains(w.Body.String(), `"type":"model_unavailable"`) {
		t.Fatal(w.Code, w.Body.String(), missing)
	}
	candidate, e := r.nextAccountBridge(context.Background(), account.RegionCN, "qfmodel", map[string]bool{primary.ID: true})
	if e != nil || candidate == nil || candidate.account.ID != backup.ID {
		t.Fatal(candidate, e)
	}
	req := provider.ServeRequest{Headers: http.Header{"Authorization": []string{"Bearer key1"}, "X-Session-Id": []string{"session"}}, Payload: map[string]any{"model": "qoder/qfmodel"}}
	key, ok := requestAffinityKey(req)
	preferred := modelCatalogKey(primary, "secret-primary")
	r.rememberAffinity(key, ok, preferred, backup, "secret-c-backup")
	if a, _ := r.affinityAccount(key, ok, preferred); a == nil || a.ID != backup.ID {
		t.Fatal("affinity missing")
	}
	req.Headers.Set("Authorization", "Bearer key2")
	other, _ := requestAffinityKey(req)
	if key == other {
		t.Fatal("affinity crosses authenticated keys")
	}
	if a, _ := r.affinityAccount(key, ok, [32]byte{}); a != nil {
		t.Fatal("active change did not invalidate affinity")
	}
	if e := account.SetGatewayHidden(backup.ID, true); e != nil {
		t.Fatal(e)
	}
	if a, _ := r.affinityAccount(key, ok, preferred); a != nil {
		t.Fatal("hidden account revived")
	}
	if c, e := r.nextAccountBridge(context.Background(), account.RegionCN, "qfmodel", map[string]bool{primary.ID: true}); e != nil || c != nil {
		t.Fatal("hidden account selected", c, e)
	}
	if e := account.SetGatewayHidden(backup.ID, false); e != nil {
		t.Fatal(e)
	}
	if e := account.SaveSecret(backup.ID, "reimported"); e != nil {
		t.Fatal(e)
	}
	if a, _ := r.affinityAccount(key, ok, preferred); a != nil {
		t.Fatal("old identity revived")
	}
	r.coolAccount(primary, "secret-primary", &bridge.UpstreamError{Status: 429, RetryAfter: 2 * time.Minute})
	if time.Until(r.accountCooldowns[preferred]) < 119*time.Second {
		t.Fatal("Retry-After ignored")
	}
	for _, cause := range []error{&bridge.ClientDeliveryError{Err: io.ErrUnexpectedEOF}, context.Canceled, &net.DNSError{Err: "DNS failed"}, bridge.WrapTransportError(&net.DNSError{Err: "DNS timeout", IsTimeout: true}), &bridge.UpstreamError{Status: 401}, &bridge.UpstreamError{Status: 400, Detail: "invalid_parameter_error"}, &bridge.UpstreamError{Status: 503, Detail: "DataInspectionFailed"}} {
		if canFailover(cause) {
			t.Fatal("nonretryable switched", cause)
		}
	}
	for _, cause := range []error{&bridge.UpstreamError{Status: 429}, &bridge.UpstreamError{Status: 503}, io.ErrUnexpectedEOF} {
		if !canFailover(cause) {
			t.Fatal("retryable did not switch", cause)
		}
	}
}

func TestQoderImportSeparatesRegionsWithSameLocalID(t *testing.T) {
	root := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	defer account.SetDataRoot(root)
	first := &account.Account{ID: "same", UpstreamID: "uid", Email: "fixture@example.invalid", Region: account.RegionGlobal}
	if err := account.ImportAndActivate(first, "global-secret"); err != nil {
		t.Fatal(err)
	}
	second := *first
	second.Region = account.RegionCN
	if err := account.ImportAndActivate(&second, "cn-secret"); err == nil {
		t.Fatal("direct import replaced an account from another region")
	}
	if err := account.CanonicalIdentity(&second); err != nil || second.ID == first.ID {
		t.Fatal("canonical import did not separate the regions", err)
	}
	if err := account.ImportAndActivate(&second, "cn-secret"); err != nil {
		t.Fatal(err)
	}
	reimport := *first
	reimport.Region = account.RegionCN
	if err := account.CanonicalIdentity(&reimport); err != nil || reimport.ID != second.ID {
		t.Fatal("reimport did not reuse the regional account", err)
	}
	global, _ := account.GetSecret(first.ID)
	cn, _ := account.GetSecret(second.ID)
	if global != "global-secret" || cn != "cn-secret" {
		t.Fatal("cross-region import overwrote a stored credential")
	}
}

func TestClaudeSessionAffinityUsesCallerScope(t *testing.T) {
	h := http.Header{}
	h.Set("X-Claude-Code-Session-Id", "cc-session")
	req := provider.ServeRequest{Caller: provider.Caller{AppID: 1, AppName: "same-name"}, Headers: h, Payload: map[string]any{"model": "qoder/qfmodel"}}
	first, ok := requestAffinityKey(req)
	if !ok {
		t.Fatal("CC session ignored")
	}
	h.Set("X-Request-Id", "new-request")
	h.Set("X-Claude-Code-Agent-Id", "child-agent")
	if next, _ := requestAffinityKey(req); next != first {
		t.Fatal("request/agent ID changed conversation")
	}
	req.Caller.AppID = 2
	if next, _ := requestAffinityKey(req); next == first {
		t.Fatal("conversation crosses authenticated keys")
	}
	req.Caller.AppID = 1
	req.Payload["model"] = "qoder/other"
	if next, _ := requestAffinityKey(req); next == first {
		t.Fatal("conversation crosses models")
	}
}

func TestPortalQoderSelectionAndLoginIsolation(t *testing.T) {
	oldRoot := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	defer account.SetDataRoot(oldRoot)
	for _, id := range []string{"foreign", "own"} {
		a := &account.Account{ID: id, Name: id, Region: account.RegionCN, Active: id == "foreign"}
		if e := account.Save(a); e != nil {
			t.Fatal(e)
		}
		if e := account.SaveSecret(id, "test-"+id); e != nil {
			t.Fatal(e)
		}
	}
	rt := New("error")
	uid := PortalAccountUID("own")
	ctx := provider.WithInvocation(context.Background(), provider.Invocation{Caller: provider.Caller{UserID: 1, AccountScope: map[string]bool{uid: true}}, Check: func(_ context.Context, a provider.AccountRef, m string) error {
		if a.LocalID != uid || m != "qoder/model" {
			t.Fatal("invalid scope", a, m)
		}
		return nil
	}})
	a, _, e := rt.pickServingAccount(ctx, "qoder/model")
	if e != nil || a == nil || a.ID != "own" {
		t.Fatal("preferred foreign identity bypassed owner scope", a, e)
	}
	first, e := account.StartLogin(account.RegionCN)
	if e != nil {
		t.Fatal(e)
	}
	second, e := account.StartLogin(account.RegionCN)
	if e != nil {
		t.Fatal(e)
	}
	account.CancelLogin(first.LoginID)
	done := make(chan error, 1)
	go func() { _, e := account.WaitLogin(second.LoginID); done <- e }()
	select {
	case e := <-done:
		t.Fatal("second login was replaced by first cancellation", e)
	case <-time.After(20 * time.Millisecond):
	}
	account.CancelLogin(second.LoginID)
	select {
	case e := <-done:
		if e == nil || !strings.Contains(e.Error(), "cancelled") {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("own cancellation did not release login")
	}
}

func TestAccountCheckReusesCredentialScopedReadOnlyCatalog(t *testing.T) {
	previous := account.DataRoot()
	account.SetDataRoot(t.TempDir())
	t.Cleanup(func() { account.SetDataRoot(previous) })
	a := &account.Account{ID: "readonly-check", Region: account.RegionCN}
	if err := account.Save(a); err != nil {
		t.Fatal(err)
	}
	secret := "fixture"
	if err := account.SaveSecret(a.ID, secret); err != nil {
		t.Fatal(err)
	}
	key := modelCatalogKey(a, secret)
	r := &Runtime{accountModels: map[[32]byte]accountModelSnapshot{key: {expires: time.Now().Add(5 * time.Minute)}}}
	revision := r.CheckAccountIdentity(a.ID)
	result := r.CheckAccount(context.Background(), a.ID, false)
	if result.Status != "valid" || revision == "" || len(r.bridges) != 0 {
		t.Fatal("fresh evidence did not avoid session initialization", result)
	}
	if err := account.SaveSecret(a.ID, "rotated"); err != nil {
		t.Fatal(err)
	}
	if r.CheckAccountIdentity(a.ID) == revision {
		t.Fatal("new credential reused old check generation")
	}
}

func TestCatalogRefreshWaitsOnlyForMatchingCredential(t *testing.T) {
	a := &account.Account{ID: "a", Region: account.RegionCN}
	key := modelCatalogKey(a, "secret-a")
	otherKey := modelCatalogKey(&account.Account{ID: "b", Region: account.RegionCN}, "secret-b")
	r := &Runtime{
		accountModels: map[[32]byte]accountModelSnapshot{otherKey: {expires: time.Now().Add(time.Minute)}},
		modelRefresh:  map[[32]byte]*modelCatalogFlight{key: {done: make(chan struct{})}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := r.refreshAccountCatalog(ctx, nil, "", otherKey, false); err != nil {
		t.Fatalf("another account blocked a cached catalog: %v", err)
	}
	if err := r.refreshAccountCatalog(ctx, a, "secret-a", key, true); err != context.DeadlineExceeded {
		t.Fatalf("matching catalog refresh was not shared: %v", err)
	}
}

func TestQuotaResetSummaryDoesNotBecomeExpiry(t *testing.T) {
	next := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	e := buildQuotaEntry(&account.QuotaInfo{UserQuota: &account.QuotaBucket{Total: 100, Remaining: 50, ResetTime: next.Format(time.RFC3339)}, AddonQuota: &account.QuotaBucket{Total: 10, Remaining: 0, ResetTime: time.Now().Add(time.Hour).Format(time.RFC3339)}})
	if e.resetAt != next.Unix() || e.expiresAt != 0 || e.remaining != 50 {
		t.Fatal("reset or balance corrupted", e)
	}
}
