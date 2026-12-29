package billing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
		{401, `{}`, true}, {200, `{"code":12153}`, true},
		{200, `{"code":0}`, false}, {403, `{}`, false}, {503, `{}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/billing/meter/get-user-resource-summary" || r.Header.Get("Authorization") != "Bearer original" {
				t.Error("probe did not use matching account credentials")
			}
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		got := MeterRejectsAuthorization(t.Context(), server.URL, map[string]string{"Authorization": "Bearer original"})
		server.Close()
		if got != tc.denied {
			t.Fatal(tc, got)
		}
	}
}
