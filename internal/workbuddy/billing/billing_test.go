package billing

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestModernCreditSummaryDoesNotDuplicateDetails(t *testing.T) {
	for _, groupsOnly := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload any = map[string]any{"Accounts": []any{}}
			switch r.URL.Path {
			case "/billing/meter/get-user-resource-summary":
				if groupsOnly {
					payload = map[string]any{"CreditGroups": []any{map[string]any{"Kind": "plan_base", "Name": "Plan", "CycleRemainCapacity": "0.5", "CycleTotalCapacity": "1"}, map[string]any{"Kind": "benefit", "Name": "Bonus", "CycleRemainCapacity": "0.25", "CycleTotalCapacity": "2"}}}
				} else {
					payload = map[string]any{"Packages": []any{map[string]any{"PackageCode": "base", "CycleRemainCapacity": "0.25", "CycleTotalCapacity": "1"}, map[string]any{"PackageCode": "prepaid", "CycleRemainCapacity": "2.25"}}, "CreditGroups": []any{map[string]any{"Kind": "plan_base", "CycleRemainCapacity": "999", "CycleTotalCapacity": "999"}}}
				}
			case "/billing/meter/get-user-resource-paid-packages":
				payload = map[string]any{"Accounts": []any{map[string]any{"PackageCode": "base", "CapacityRemain": 100, "CapacityRemainPrecise": "0.25", "CapacitySizePrecise": "1"}, map[string]any{"PackageCode": "bonus", "CapacityRemainPrecise": "0.125", "CapacitySizePrecise": "2.5"}}}
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": payload})
		}))
		defer srv.Close()
		result, err := FetchCredits(context.Background(), checkinCredential{srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if groupsOnly {
			if result.Remain != 0.75 || result.Total != 3 || result.UnknownTotal {
				t.Fatal("aggregate groups counted twice", result)
			}
			continue
		}
		if result.Remain != 2.625 || result.Total != 3.5 || !result.UnknownTotal || len(result.Packages) != 3 {
			t.Fatal("precision, summary supplement or dedup failed", result)
		}
		if result.Used != nil {
			t.Fatal("missing cumulative usage fabricated as zero", *result.Used)
		}
		unknown := 0
		for _, p := range result.Packages {
			if p["total"] == nil {
				unknown++
			}
		}
		if unknown != 1 {
			t.Fatal("unknown total fabricated", result.Packages)
		}
	}
	for _, v := range []any{"NaN", "Inf", math.Inf(1), "invalid", nil} {
		if knownCredit(v) != nil {
			t.Fatal("invalid receipt accepted")
		}
	}
	instant := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
	if BusinessTime(instant).Format("2006-01-02") != "2026-11-08" || BusinessTime(instant.In(time.FixedZone("other", -8*3600))) != BusinessTime(instant) {
		t.Fatal("business date depends on host")
	}
}

func TestCheckinReceiptsAndUnsupportedActivities(t *testing.T) {
	for _, tc := range []struct {
		body, outcome string
		already       bool
		credit        *float64
	}{
		{`{"code":0,"data":{"credit":"0.125","streak_days":3}}`, "claimed", false, ptr(0.125)},
		{`{"code":0,"data":{"credit":"invalid"}}`, "claimed", false, nil},
		{`{"code":1001}`, "done", true, nil}, {`{"code":1002}`, "ineligible", false, nil}, {`{"code":1003}`, "inactive", false, nil},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(tc.body)) }))
		res, err := DailyCheckin(context.Background(), checkinCredential{srv.URL})
		srv.Close()
		if err != nil || res.Outcome != tc.outcome || res.Already != tc.already || (res.Credit == nil) != (tc.credit == nil) || res.Credit != nil && *res.Credit != *tc.credit {
			t.Fatal(res, err)
		}
	}
	for _, valid := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/billing/meter/daily-checkin" {
				w.WriteHeader(401)
				w.Write([]byte(`{}`))
				return
			}
			if valid {
				w.Write([]byte(`{"code":0,"data":{"Packages":[]}}`))
			} else {
				w.WriteHeader(401)
				w.Write([]byte(`{}`))
			}
		}))
		res, err := DailyCheckin(context.Background(), checkinCredential{srv.URL})
		srv.Close()
		if valid && (err != nil || res.Outcome != "ineligible") || !valid && err == nil {
			t.Fatal("sign-in and activity rejection confused", res, err)
		}
	}
}

type checkinCredential struct{ endpoint string }

func (c checkinCredential) Endpoint() string                       { return c.endpoint }
func (c checkinCredential) GetHeaders() (map[string]string, error) { return map[string]string{}, nil }

func TestBlockedCheckinStopsRetry(t *testing.T) {
	for _, check := range []func(context.Context, Credential) (CheckinResult, error){CheckinStatus, DailyCheckin} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(503)
			w.Write([]byte(`{"code":10000,"message":"This check-in was blocked for security reasons."}`))
		}))
		got, err := check(t.Context(), checkinCredential{endpoint: srv.URL})
		srv.Close()
		if err != nil || got.OK || got.Already || got.Outcome != "blocked" {
			t.Fatal(got, err)
		}
	}
}
func TestCheckinFailureReason(t *testing.T) {
	for _, raw := range []string{`{"error":{"message":"busy Bearer sample-hidden"}}`, `{"message":"busy eyJ123456.123456.abcdef"}`, `<html><script>hidden</script><p> busy  </p></html>`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503); w.Write([]byte(raw)) }))
		for _, fn := range []func(context.Context, Credential) (CheckinResult, error){DailyCheckin, CheckinStatus} {
			_, err := fn(t.Context(), checkinCredential{srv.URL})
			var q *QueryError
			if !errors.As(err, &q) || q.Kind != "checkin_pending" || !strings.Contains(err.Error(), "busy") || strings.Contains(err.Error(), "hidden") || strings.Contains(err.Error(), "eyJ") {
				t.Fatal(err)
			}
		}
		srv.Close()
	}
	s := queryReason("sample-auth-value "+strings.Repeat("测", 250), map[string]string{"Authorization": "Bearer sample-auth-value"})
	if strings.Contains(s, "sample-auth") || len([]rune(s)) != 201 {
		t.Fatal("unexpected masking or length")
	}
}

func TestDailyCheckinBoundaries(t *testing.T) {
	for _, tc := range []struct {
		body        string
		status      int
		ok, already bool
	}{
		{`{"code":0}`, 200, true, false}, {`{"code":0}`, 503, false, false},
		{`{"code":null}`, 200, false, false}, {`{"code":"bad"}`, 200, false, false},
		{`{"code":1,"msg":"checkin failed"}`, 200, false, false},
		{`{"code":1,"msg":"Already checked in today"}`, 200, false, true},
		{`{"code":1,"msg":"rate limited"}`, 429, false, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			res, err := DailyCheckin(context.Background(), checkinCredential{srv.URL})
			wantErr := tc.status >= 500 || tc.status == 429
			if (err != nil) != wantErr || res.OK != tc.ok || res.Already != tc.already || calls != 1 {
				t.Fatal(res, err, calls)
			}
		})
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"code":1,"msg":"请求处理中"}`))
	}))
	defer srv.Close()
	var query *QueryError
	if _, err := DailyCheckin(t.Context(), checkinCredential{srv.URL}); !errors.As(err, &query) || query.Kind != "checkin_pending" || calls != 1 {
		t.Fatal("processing response retried claim", err, calls)
	}
}

func TestCheckinTransportStatusAndReadOnlyConfirmation(t *testing.T) {
	const claimPath = "/v2/billing/meter/daily-checkin"
	const statusPath = "/v2/billing/meter/checkin-activity-status"
	test := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case claimPath:
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		case statusPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"active":true,"today_checked_in":true}}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer test.Close()
	var query *QueryError
	if _, err := DailyCheckin(t.Context(), checkinCredential{test.URL}); !errors.As(err, &query) || query.Kind != "checkin_pending" {
		t.Fatal("lost response was treated as no dispatch", err)
	}
	status, err := CheckinStatus(t.Context(), checkinCredential{test.URL})
	if err != nil || !status.Already || status.OK || status.Credit != nil {
		t.Fatal("status query invented a new claim", status, err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	if _, err := DailyCheckin(t.Context(), checkinCredential{"http://" + addr}); !errors.As(err, &query) || query.Kind != "checkin_offline" {
		t.Fatal("dial failure was treated as transmitted", err)
	}
}

func TestBillingRejectsHTTPFailureEvenWithSuccessPayload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"code":0,"data":{"remain":0}}`))
	}))
	defer srv.Close()
	if _, err := postJSON(context.Background(), checkinCredential{srv.URL}, srv.URL, map[string]any{}); err == nil {
		t.Fatal("HTTP failure became valid billing data")
	}
}

// TestEarliestPackageExpiry: the account-level expiry is the soonest expiry
// among packages that still hold a balance; zero-balance packages and packages
// without a known expiry are ignored, and an all-empty/unknown set yields nil.
func TestEarliestPackageExpiry(t *testing.T) {
	f := func(v float64) float64 { return v }
	cases := []struct {
		name string
		pkgs []map[string]any
		want *float64
	}{
		{"nil when empty", nil, nil},
		{
			"soonest among funded",
			[]map[string]any{
				{"remain": 1000.0, "expire_at": f(2000)},
				{"remain": 500.0, "expire_at": f(1500)},
			},
			ptr(1500),
		},
		{
			"skips zero-balance even if it expires sooner",
			[]map[string]any{
				{"remain": 0.0, "expire_at": f(1000)},
				{"remain": 300.0, "expire_at": f(1800)},
			},
			ptr(1800),
		},
		{
			"skips packages with no known expiry (nil)",
			[]map[string]any{
				{"remain": 900.0, "expire_at": nil},
				{"remain": 200.0, "expire_at": f(2500)},
			},
			ptr(2500),
		},
		{
			"nil when nothing funded carries an expiry",
			[]map[string]any{
				{"remain": 0.0, "expire_at": f(1000)},
				{"remain": 700.0, "expire_at": nil},
			},
			nil,
		},
	}
	for _, c := range cases {
		got := earliestPackageExpiry(c.pkgs)
		switch {
		case got == nil && c.want == nil:
		case got == nil || c.want == nil:
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		case *got != *c.want:
			t.Errorf("%s: got %v, want %v", c.name, *got, *c.want)
		}
	}
}

func TestPackagesKeepSeparateBalancesAndUseBillingTimezone(t *testing.T) {
	first := time.Date(2026, 11, 7, 16, 0, 0, 0, time.UTC)
	later := first.Add(24 * time.Hour)
	packages := summarizePackages([]any{
		map[string]any{"PackageCode": "bonus", "CapacityRemain": 10.0, "CapacitySize": 10.0, "ExpiredTime": "2026-11-08 00:00:00"},
		map[string]any{"PackageCode": "bonus", "CapacityRemain": 30.0, "CapacitySize": 30.0, "CycleEndTime": "2026-11-08 00:00:00", "DeductionEndTime": float64(later.UnixMilli())},
	})
	if len(packages) != 2 || packages[0]["remain"] != 30.0 || packages[0]["expire_at"] != float64(later.Unix()) ||
		packages[1]["remain"] != 10.0 || packages[1]["expire_at"] != float64(first.Unix()) {
		t.Fatalf("packages: %#v", packages)
	}
}

func ptr(v float64) *float64 { return &v }

func TestHistoricalCreditsKeepCurrentBalanceAndOfficialCumulative(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		var result map[string]any
		switch r.URL.Path {
		case "/billing/meter/get-user-resource-summary":
			result = map[string]any{"Packages": []any{map[string]any{"PackageCode": "bonus", "CycleRemainCapacity": "25.5", "CycleTotalCapacity": "1000", "CycleUsedCapacity": "974.5"}}}
		case "/billing/meter/get-user-resource-free-packages":
			status, _ := req["Status"].([]any)
			if len(status) != 4 || req["SlicePeriodStartTime"] != nil {
				t.Error("history constrained to current slice", req)
			}
			result = map[string]any{"Accounts": []any{map[string]any{"PackageCode": "bonus", "Status": 0, "CapacityRemainPrecise": "25.5", "CapacitySizePrecise": "100", "CapacityUsedPrecise": "74.5", "ExpiredTime": "2030-01-01 00:00:00"}, map[string]any{"PackageCode": "bonus", "Status": 3, "CapacityRemainPrecise": "9", "CapacitySizePrecise": "100", "CapacityUsedPrecise": "100", "ExpiredTime": "2020-01-01 00:00:00"}}}
		default:
			result = map[string]any{"Accounts": []any{}}
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": result})
	}))
	defer srv.Close()
	result, err := FetchCredits(context.Background(), checkinCredential{srv.URL})
	if err != nil || result.Remain != 25.5 || result.Total != 100 || result.Granted == nil || *result.Granted != 1000 || result.Used == nil || *result.Used != 974.5 || len(result.Packages) != 2 {
		t.Fatal("history/cumulative changed current balance", result, err)
	}
	for _, pkg := range result.Packages {
		if expiry, _ := pkg["expire_at"].(float64); expiry < float64(time.Now().Unix()) && pkg["remain"] != 0.0 {
			t.Fatal("expired credit reused", pkg)
		}
	}
}

func TestCheckinOnlyWhenActiveAndUnchecked(t *testing.T) {
	for _, tc := range []struct {
		body  string
		claim bool
	}{
		{`{"code":0,"data":{"active":true,"today_checked_in":false}}`, true},
		{`{"code":0,"data":{"active":true,"today_checked_in":true}}`, false},
		{`{"code":0,"data":{"active":false}}`, false},
		{`{"code":0,"data":{"active":true}}`, false},
	} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/checkin-activity-status") {
				w.Write([]byte(tc.body))
				return
			}
			n++
			w.Write([]byte(`{"code":0}`))
		}))
		res, _ := CheckinIfAvailable(t.Context(), checkinCredential{srv.URL})
		srv.Close()
		if (n == 1) != tc.claim || n > 1 || res.OK != tc.claim {
			t.Fatal(tc, n, res)
		}
	}
}

func TestWorkBuddyAIBillingHeaders(t *testing.T) {
	for _, host := range []string{"www.workbuddy.ai", "www.workbuddy.cn", "www.codebuddy.cn"} {
		for _, path := range []string{"/v2/billing/meter/checkin-activity-status", "/v2/billing/meter/daily-checkin", "/billing/meter/get-user-resource-summary", "/billing/meter/get-user-resource-paid-packages", "/billing/meter/get-user-resource-free-packages", "/other"} {
			req := httptest.NewRequest("POST", "https://"+host+path, nil)
			req.Header.Set("User-Agent", browserUA)
			applyBillingHeaders(req)
			ai := host == "www.workbuddy.ai"
			if strings.Contains(req.UserAgent(), "WorkBuddyAI/5.13.4 workbuddy-ai/5.13.4") != (ai && strings.Contains(path, "checkin")) || (req.Header.Get("Accept-Language") == "en") != (ai && strings.Contains(path, "get-user-resource")) {
				t.Fatal(host, path, req.Header)
			}
		}
	}
}

func TestDailyPacksSeparateWindows(t *testing.T) {
	now := time.Now()
	at := func(h int) float64 { return float64(now.Add(time.Duration(h) * time.Hour).UnixMilli()) }
	pack := func(size, left string, h int) map[string]any {
		return map[string]any{"PackageCode": dailyPackageCode, "PackageName": "每日签到", "CycleCapacitySizePrecise": size, "CycleCapacityRemainPrecise": left, "DeductionEndTime": at(h), "Status": 0.0}
	}
	rows := []any{pack("9", "7", 9), pack("5", "5", -1), pack("100", "100", 9), pack("40", "0", 3)}
	cr := creditFromAccounts(rows, rows)
	if cr.Remain != 107 || cr.Total != 149 || len(cr.Packages) != 3 || cr.ExpireAt == nil || *cr.ExpireAt != at(9)/1000 {
		t.Fatal(cr)
	}
	for i, want := range []float64{40, 0, 2} {
		row := cr.Packages[i]
		if row["used"] != want || (row["expire_at"] == nil) != (i == 0) {
			t.Fatal(row)
		}
	}
	if !strings.HasSuffix(str(cr.Packages[1]["name"]), " · 100") || !strings.HasSuffix(str(cr.Packages[2]["name"]), " · 9") {
		t.Fatal(cr.Packages)
	}
	a, b := pack("100", "30", 3), pack("100", "30", 3)
	a["CycleCapacityUsedPrecise"] = "60"
	c := pack("100", "", 4)
	d := pack("100", "20", 5)
	d["Status"] = 3.0
	packs := summarizePackages([]any{a, b, c, d})
	if len(packs) != 4 || packs[0]["used"] != 60.0 || packs[1]["used"] != 70.0 || packs[0]["name"] == packs[1]["name"] || packs[2]["used"] != nil || packs[2]["remain"] != nil || packs[3]["used"] != nil {
		t.Fatal(packs)
	}
}
