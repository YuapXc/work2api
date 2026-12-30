package billing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCreditFailuresRetainSafeClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, kind string
	}{
		{"HTML bearer denial", 401, "<html>401 Authorization Required private-marker</html>", "unauthorized"},
		{"explicit expired session", 200, `{"code":12153}`, "login_expired"},
		{"provider outage", 503, `{"private":"private-marker"}`, "upstream"},
		{"access denied", 403, `{}`, "forbidden"},
		{"invalid success payload", 200, "<html>private-marker</html>", "invalid_response"},
		{"empty successful document", 200, `{"code":0,"data":{}}`, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); w.Write([]byte(tc.body)) }))
			defer s.Close()
			_, e := FetchCredits(context.Background(), checkinCredential{s.URL})
			var q *QueryError
			if !errors.As(e, &q) || q.Kind != tc.kind {
				t.Fatalf("got %v", e)
			}
			if strings.Contains(e.Error(), "private-marker") {
				t.Fatal("raw upstream response leaked")
			}
		})
	}
}

func TestCreditRefreshRejectsPartialLists(t *testing.T) {
	const summary = `{"code":0,"data":{"Packages":[{"PackageCode":"base","CycleRemainCapacity":"2","CycleTotalCapacity":"10"}]}}`
	const groups = `{"code":0,"data":{"CreditGroups":[{"Kind":"plan","CycleRemainCapacity":"7","CycleTotalCapacity":"15"}]}}`
	const empty = `{"code":0,"data":{"Accounts":[]}}`
	const extra = `{"code":0,"data":{"Accounts":[{"PackageCode":"extra","CapacityRemainPrecise":5,"CapacitySizePrecise":5}]}}`
	for _, tc := range []struct {
		name, summary, paid, free string
		status                    int
		kind                      string
		remain                    float64
	}{
		{"all rows", summary, extra, empty, 200, "", 7},
		{"empty list", summary, empty, empty, 200, "", 2},
		{"outage", summary, extra, empty, 503, "upstream", 0},
		{"unauthorized", summary, "", empty, 401, "unauthorized", 0},
		{"expired", summary, `{"code":12153}`, empty, 200, "login_expired", 0},
		{"expired string", summary, empty, `{"code":"12153","data":{"Accounts":[]}}`, 200, "login_expired", 0},
		{"business refusal", summary, `{"code":10000,"data":{"Accounts":[]}}`, empty, 200, "incomplete", 0},
		{"missing list", summary, extra, `{"code":0,"data":{}}`, 200, "incomplete", 0},
		{"invalid detail", summary, `{"data":{"Accounts":[null]}}`, empty, 200, "incomplete", 0},
		{"partial empty", empty, "", empty, 503, "upstream", 0},
		{"lost summary", `{"code":1}`, extra, empty, 200, "incomplete", 0},
		{"authoritative summary", groups, "", extra, 503, "", 7},
		{"auth overrides aggregate", groups, "", extra, 401, "unauthorized", 0},
		{"legacy only", "", "", "", 404, "", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body string
				switch {
				case strings.HasPrefix(r.URL.Path, "/v2/"):
					body = extra
				case tc.name == "legacy only":
					http.NotFound(w, r)
					return
				case strings.HasSuffix(r.URL.Path, "summary"):
					body = tc.summary
				case strings.HasSuffix(r.URL.Path, "paid-packages"):
					w.WriteHeader(tc.status)
					body = tc.paid
				default:
					body = tc.free
				}
				_, _ = w.Write([]byte(body))
			}))
			defer s.Close()
			got, err := FetchCredits(t.Context(), checkinCredential{s.URL})
			if tc.kind == "" {
				if err != nil || got == nil || got.Remain != tc.remain {
					t.Fatal(got, err)
				}
				if tc.summary == groups && (len(got.Packages) != 1 || got.Packages[0]["remain"] != tc.remain) {
					t.Fatal("partial detail leaked", got.Packages)
				}
				return
			}
			var q *QueryError
			if got != nil || !errors.As(err, &q) || q.Kind != tc.kind {
				t.Fatalf("partial refresh: %+v, %v (want %s)", got, err, tc.kind)
			}
		})
	}
}

func TestMeterProbeConfirmsOnlyAuthorizationRefusal(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		denied bool
	}{
		{401, `{}`, true}, {401, `{"code":12153}`, true}, {401, `{"error":"invalid_token"}`, true}, {200, `{"code":12153}`, true},
		{200, `{"code":0}`, false}, {403, `{}`, false}, {503, `{}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/billing/meter/get-user-resource-summary" || r.Header.Get("Authorization") != "Bearer original" {
				t.Error("probe did not use matching account credentials")
			}
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		got, bare := MeterRejectsAuthorization(t.Context(), server.URL, map[string]string{"Authorization": "Bearer original"})
		server.Close()
		if got != tc.denied || bare != (tc.status == 401 && tc.body == "{}") {
			t.Fatal(tc, got)
		}
	}
}

type tenantCredential struct{ checkinCredential }

func (tenantCredential) GetHeaders() (map[string]string, error) {
	return map[string]string{"X-Enterprise-Id": "e1"}, nil
}

func TestTenantMeter(t *testing.T) {
	for _, tc := range []struct {
		name               string
		status             int
		body               string
		remain             float64
		unlimited, invalid bool
	}{
		{"measured", 200, `{"code":0,"data":{"limitNum":100,"credit":"22.5","cycleResetTime":"2027-01-01 00:00:00"}}`, 77.5, false, false},
		{"no limit", 200, `{"data":{"limitNum":0,"credit":10}}`, 0, true, false},
		{"exhausted", 200, `{"data":{"limitNum":10,"credit":12}}`, 0, false, false},
		{"missing usage", 200, `{"data":{"limitNum":100}}`, 0, false, true},
		{"missing quota", 200, `{"data":{"credit":22}}`, 0, false, true},
		{"rejected", 401, `{}`, 0, false, true},
		{"business error", 200, `{"code":12153,"data":{"limitNum":100,"credit":1}}`, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Enterprise-Id") != "e1" {
					t.Error("tenant header missing")
				}
				if n.Add(1) == 1 && strings.HasSuffix(r.URL.Path, "/get-user-resource-summary") {
					http.NotFound(w, r)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/get-enterprise-user-usage") {
					t.Error(r.URL.Path)
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer s.Close()
			cr, err := FetchCredits(t.Context(), tenantCredential{checkinCredential{s.URL}})
			if n.Load() != 2 || (err != nil) != tc.invalid || (cr == nil) != tc.invalid {
				t.Fatal(n.Load(), cr, err)
			}
			if cr != nil && (cr.Remain != tc.remain || cr.NoPersonalLimit != tc.unlimited || cr.UnknownTotal != tc.unlimited) {
				t.Fatal(cr)
			}
			if tc.name == "measured" && (*cr.Used != 22.5 || cr.Packages[0]["reset_time"] != "2027-01-01 00:00 UTC+8") {
				t.Fatal(cr)
			}
		})
	}
	for _, status := range []int{401, 403, 404, 500} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/get-enterprise-user-usage") {
				t.Error("unexpected fallback")
			}
			w.WriteHeader(status)
		}))
		var c Credential = tenantCredential{checkinCredential{s.URL}}
		if status == 404 {
			c = checkinCredential{s.URL}
		}
		FetchCredits(t.Context(), c)
		s.Close()
	}
}

func TestTenantCheckinConfirmation(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/v2/billing/meter/daily-checkin":
			w.WriteHeader(401)
		case "/billing/meter/get-user-resource-summary":
			w.WriteHeader(404)
		case "/billing/meter/get-enterprise-user-usage":
			w.Write([]byte(`{"data":{"credit":1,"limitNum":3}}`))
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer s.Close()
	result, err := DailyCheckin(t.Context(), tenantCredential{checkinCredential{s.URL}})
	if err != nil || result.Outcome != "ineligible" || calls.Load() != 3 {
		t.Fatal(err, result, calls.Load())
	}
}
