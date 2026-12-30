// Package billing implements credit queries and daily check-in against
// WorkBuddy/CodeBuddy's billing endpoints. Ported from workbuddy_one/billing.py.
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"work2api/internal/workbuddy/httpclient"
	"work2api/internal/workbuddy/profiles"
)

// Credential is what billing needs from a credential manager.
type Credential interface {
	GetHeaders() (map[string]string, error)
	Endpoint() string
}

// Credit is the query result.
type Credit struct {
	Remain          float64          `json:"remain"`
	Total           float64          `json:"total"`
	ExpireAt        *float64         `json:"expire_at"`
	Packages        []map[string]any `json:"packages"`
	Granted, Used   *float64
	NoPersonalLimit bool `json:"-"`
	UnknownTotal    bool `json:"total_unknown,omitempty"`
}

// CheckinResult is the daily check-in outcome.
type CheckinResult struct {
	OK         bool     `json:"ok"`
	Message    string   `json:"message"`
	Already    bool     `json:"already"`
	Outcome    string   `json:"outcome,omitempty"`
	Credit     *float64 `json:"credit,omitempty"`
	StreakDays int      `json:"streak_days,omitempty"`
}

var paidPackageCodes = []string{
	"TCACA_code_002_AkiJS3ZHF5", "TCACA_code_005_maRGyrHhw1", "TCACA_code_003_FAnt7lcmRT",
	"TCACA_code_023_4xbGhMrE6q", "TCACA_code_026_BaESVICNoi", "TCACA_code_027_0FCGVA6vSa",
	"TCACA_code_009_0XmEQc2xOf", "TCACA_code_038_OhvqZtiPKr", "TCACA_code_036_lupO5WgNdG",
	"TCACA_code_043_6oIkxT7Z0S",
}

const dailyPackageCode = "TCACA_code_001_PqouKr6QWV"

var freePackageCodes = []string{
	dailyPackageCode, "TCACA_code_008_cfWoLwvjU4", "TCACA_code_035_ArVxJcGDsm",
	"TCACA_code_006_DbXS0lrypC", "TCACA_code_039_KRcQj7wUat", "TCACA_code_040_mi9rCYg46x",
	"TCACA_code_007_nzdH5h4Nl0", "TCACA_code_028_NtpWi0jzXs", "TCACA_code_029_6wCGEWquYy",
	"TCACA_code_030_BjSt89qTvr", "TCACA_code_037_WxOD3MpI2o",
}

// browserUA bypasses the gateway WAF which blocks non-browser UAs on billing.
const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"

// httpClient bypasses the system proxy (mirrors upstream trust_env=False): a
// running intl proxy would otherwise break domestic billing calls.
var httpClient = httpclient.New(20 * time.Second)
var errIncompleteBilling = errors.New("额度明细读取不完整")
var errMissingList = errors.New("额度响应缺少列表")
var billingTimezone = time.FixedZone("UTC+8", 8*60*60)

func BusinessTime(t time.Time) time.Time { return t.In(billingTimezone) }

func billingHeaders(ctx context.Context, mgr Credential) (map[string]string, error) {
	var h map[string]string
	var err error
	if contextual, ok := mgr.(interface {
		GetHeadersContext(context.Context) (map[string]string, error)
	}); ok {
		h, err = contextual.GetHeadersContext(ctx)
	} else {
		h, err = mgr.GetHeaders()
	}
	if err != nil {
		return nil, err
	}
	return withBillingIdentity(h), nil
}

func withBillingIdentity(h map[string]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = v
	}
	out["User-Agent"] = browserUA
	delete(out, "X-Private-Data")
	profiles.ApplyBillingIdentity(out)
	return out
}

func postJSON(ctx context.Context, mgr Credential, url string, body map[string]any) (map[string]any, error) {
	data, status, err := postJSONStatus(ctx, mgr, url, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("billing HTTP %d", status)
	}
	if code, exists := data["code"]; exists {
		if n := knownCredit(code); n == nil || *n != 0 {
			return nil, errIncompleteBilling
		}
	}
	return data, nil
}

func postJSONStatus(ctx context.Context, mgr Credential, url string, body map[string]any, detail ...*string) (map[string]any, int, error) {
	headers, err := billingHeaders(ctx, mgr)
	if err != nil {
		noteQuery(ctx, "credential", err)
		return nil, 0, err
	}
	return postWithBillingHeaders(ctx, headers, url, body, detail...)
}

func applyBillingHeaders(req *http.Request) {
	if req.URL.Scheme != "https" || req.URL.Host != "www.workbuddy.ai" {
		return
	}
	switch req.URL.Path {
	case "/v2/billing/meter/checkin-activity-status", "/v2/billing/meter/daily-checkin":
		req.Header.Set("User-Agent", profiles.WorkBuddyAICheckinAgent())
	case "/billing/meter/get-user-resource-summary", "/billing/meter/get-user-resource-paid-packages", "/billing/meter/get-user-resource-free-packages":
		req.Header.Set("Accept-Language", "en")
	}
}

func postWithBillingHeaders(ctx context.Context, headers map[string]string, url string, body map[string]any, detail ...*string) (map[string]any, int, error) {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	applyBillingHeaders(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		noteQuery(ctx, "network", err)
		return nil, 0, &QueryError{Kind: "network", cause: err}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 401:
		noteQuery(ctx, "unauthorized", nil)
		if q, ok := ctx.Value(queryKey{}).(*QueryError); ok {
			q.InvalidToken = strings.Contains(strings.ToLower(resp.Header.Get("WWW-Authenticate")), "invalid_token")
			q.Bare401 = !q.InvalidToken
		}
	case resp.StatusCode == 403:
		noteQuery(ctx, "forbidden", nil)
	case resp.StatusCode >= 500:
		noteQuery(ctx, "upstream", nil)
	}
	var data map[string]any
	var decodeErr error
	if len(detail) > 0 {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		decodeErr = readErr
		if decodeErr == nil {
			decodeErr = json.Unmarshal(raw, &data)
		}
		message := str(data["msg"])
		if message == "" {
			message = str(data["message"])
		}
		if message == "" {
			nested, _ := data["error"].(map[string]any)
			message = str(nested["message"])
		}
		if message == "" && decodeErr != nil {
			message = string(raw[:min(len(raw), 16384)])
		}
		*detail[0] = queryReason(message, headers)
	} else {
		decodeErr = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&data)
	}
	if decodeErr != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			noteQuery(ctx, "invalid_response", nil)
		}
		return map[string]any{}, resp.StatusCode, nil
	}
	if resp.StatusCode == 401 {
		if q, ok := ctx.Value(queryKey{}).(*QueryError); ok {
			nested, _ := data["error"].(map[string]any)
			q.InvalidToken = q.InvalidToken || data["error"] == "invalid_token" || nested["code"] == "invalid_token"
			if num(data["code"]) != 0 || num(nested["code"]) != 0 || q.InvalidToken {
				q.Bare401 = false
			}
		}
	}
	if code := data["code"]; code == float64(12153) || code == "12153" {
		noteQuery(ctx, "login_expired", nil)
	}
	return data, resp.StatusCode, nil
}

func extractAccounts(data map[string]any) []any {
	if data == nil {
		return nil
	}
	paths := [][]string{{"data", "Accounts"}, {"data", "Response", "Data", "Accounts"}}
	for _, path := range paths {
		var node any = data
		ok := true
		for _, key := range path {
			m, isMap := node.(map[string]any)
			if !isMap {
				ok = false
				break
			}
			node = m[key]
		}
		if ok {
			if list, isList := node.([]any); isList {
				return list
			}
		}
	}
	node := billingData(data)
	if packages, ok := node["Packages"].([]any); ok && len(packages) > 0 {
		return normalizeSummaryAccounts(packages, false)
	}
	if groups, ok := node["CreditGroups"].([]any); ok {
		return normalizeSummaryAccounts(groups, true)
	}
	if packages, ok := node["Packages"].([]any); ok && len(packages) == 0 {
		return packages
	}
	return nil
}

func billingData(data map[string]any) map[string]any {
	for i := 0; i < 4; i++ {
		found := false
		for _, key := range []string{"data", "Response", "Data"} {
			if next, ok := data[key].(map[string]any); ok {
				data = next
				found = true
				break
			}
		}
		if !found {
			break
		}
	}
	return data
}

func normalizeSummaryAccounts(rows []any, group bool) []any {
	out := make([]any, 0, len(rows))
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		if !ok || row["CycleRemainCapacity"] == nil {
			return nil
		}
		next := make(map[string]any, len(row)+4)
		for key, value := range row {
			next[key] = value
		}
		for _, pair := range [][2]string{{"CycleRemainCapacity", "CycleCapacityRemainPrecise"}, {"CycleTotalCapacity", "CycleCapacitySizePrecise"}, {"CycleUsedCapacity", "CycleCapacityUsedPrecise"}} {
			if value, exists := row[pair[0]]; exists {
				next[pair[1]] = value
			}
		}
		if group {
			next["_summary_group"] = true
			next["PackageName"] = row["Name"]
			next["PackageCode"] = "group:" + str(row["Kind"])
		}
		out = append(out, next)
	}
	return out
}

func aggregateSummary(summary []any) bool {
	if len(summary) == 0 {
		return false
	}
	row, _ := summary[0].(map[string]any)
	return row["_summary_group"] == true
}

func mergeResourceAccounts(summary, details []any) []any {
	if len(details) == 0 || aggregateSummary(summary) {
		return summary
	}
	if len(summary) == 0 {
		return details
	}
	out := append([]any(nil), details...)
	codes := map[string]bool{}
	for _, raw := range details {
		row, _ := raw.(map[string]any)
		code := str(row["PackageCode"])
		if code == "" {
			code = str(row["SubProductCode"])
		}
		codes[code] = true
	}
	for _, raw := range summary {
		row, _ := raw.(map[string]any)
		code := str(row["PackageCode"])
		if code == "" {
			code = str(row["SubProductCode"])
		}
		if code == "" || codes[code] {
			continue
		}
		out = append(out, raw)
	}
	return out
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return x
		}
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
	}
	return 0
}

func knownCredit(value any) *float64 {
	var n float64
	var err error
	switch v := value.(type) {
	case float64:
		n = v
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		n, err = strconv.ParseFloat(v, 64)
	default:
		return nil
	}
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return nil
	}
	return &n
}

func parseTS(raw any, isMs bool) *float64 {
	if raw == nil || raw == "" {
		return nil
	}
	if isMs {
		f := num(raw) / 1000.0
		if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return &f
	}
	s, ok := raw.(string)
	if !ok {
		return nil
	}
	s = strings.TrimSpace(s)
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, billingTimezone)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return nil
		}
	}
	f := float64(t.Unix())
	if f <= 0 {
		return nil
	}
	return &f
}

func unavailablePackage(row map[string]any) bool {
	if status, ok := row["Status"]; ok && status != nil && status != "" && num(status) != 0 {
		return true
	}
	for _, field := range []string{"DeductionEndTime", "ExpiredTime", "CycleEndTime"} {
		if ts := parseTS(row[field], field == "DeductionEndTime"); ts != nil {
			return *ts <= float64(time.Now().Unix())
		}
	}
	return false
}

func summarize(accounts []any) (remain, total float64) {
	for _, a := range accounts {
		acct, ok := a.(map[string]any)
		if !ok {
			continue
		}
		if unavailablePackage(acct) {
			continue
		}
		cycleRemain := precise(acct, "CycleCapacityRemain")
		cycleSize := precise(acct, "CycleCapacitySize")
		capRemain := precise(acct, "CapacityRemain")
		capSize := precise(acct, "CapacitySize")
		cycleUsed := precise(acct, "CycleCapacityUsed")
		if cycleSize > 0 {
			remain += math.Max(cycleRemain, 0)
			total += cycleSize
		} else if cycleRemain > 0 || cycleUsed > 0 {
			remain += math.Max(cycleRemain, 0)
			total += cycleSize
		} else {
			remain += math.Max(capRemain, 0)
			total += capSize
		}
	}
	return remain, total
}

func precise(row map[string]any, key string) float64 {
	if value, ok := row[key+"Precise"]; ok && value != nil && value != "" {
		return num(value)
	}
	return num(row[key])
}

func creditFromAccounts(accounts, packageRows []any) *Credit {
	remain, total := summarize(accounts)
	pkgs := summarizePackages(packageRows)
	if len(pkgs) == 0 && aggregateSummary(accounts) {
		pkgs = summarizePackages(accounts)
	}
	unknown := false
	for _, raw := range accounts {
		row, _ := raw.(map[string]any)
		if precise(row, "CycleCapacitySize") <= 0 && precise(row, "CapacitySize") <= 0 && (precise(row, "CycleCapacityRemain") > 0 || precise(row, "CapacityRemain") > 0) {
			unknown = true
		}
	}
	return &Credit{Remain: remain, Total: total, ExpireAt: earliestPackageExpiry(pkgs), Packages: pkgs, UnknownTotal: unknown}
}

type dailyPack struct {
	end, size  float64
	left, used *float64
}

func dailyPackOf(row map[string]any, end float64) dailyPack {
	value := func(key string) *float64 {
		if v := row[key+"Precise"]; v != nil && v != "" {
			return knownCredit(v)
		}
		return knownCredit(row[key])
	}
	size := precise(row, "CycleCapacitySize")
	prefix := "CycleCapacity"
	if size <= 0 {
		size = num(row["CycleTotalCapacity"])
	}
	if size <= 0 {
		size = precise(row, "CapacitySize")
		prefix = "Capacity"
	}
	left, used := value(prefix+"Remain"), value(prefix+"Used")
	if left != nil && size > 0 && *left <= size && used == nil && num(row["Status"]) == 0 {
		n := size - *left
		used = &n
	}
	return dailyPack{end, size, left, used}
}

func appendDailyPacks(out []map[string]any, packs []dailyPack) []map[string]any {
	if len(packs) == 0 {
		return out
	}
	sort.SliceStable(packs, func(i, j int) bool {
		if packs[i].end == packs[j].end {
			return packs[i].size > packs[j].size
		}
		return packs[i].end < packs[j].end
	})
	seen := make(map[string]int)
	for i, p := range packs {
		name := "每日积分包 " + time.Unix(int64(p.end), 0).In(billingTimezone).Format("01-02 15:04")
		if i > 0 && packs[i-1].end == p.end || i+1 < len(packs) && packs[i+1].end == p.end {
			name += " · " + strconv.FormatFloat(p.size, 'f', -1, 64)
		}
		seen[name]++
		if n := seen[name]; n > 1 {
			name += " #" + strconv.Itoa(n)
		}
		row := map[string]any{"name": name, "remain": nil, "used": nil, "total": nil, "expire_at": nil}
		if p.size > 0 {
			row["total"] = p.size
		}
		if p.used != nil {
			row["used"] = *p.used
		}
		if p.left != nil {
			row["remain"] = *p.left
			if *p.left > 0 {
				row["expire_at"] = p.end
			}
		}
		out = append(out, row)
	}
	return out
}

func summarizePackages(accounts []any) []map[string]any {
	type packageKey struct {
		code   string
		expiry float64
	}
	groups := map[packageKey]map[string]any{}
	var order []packageKey
	var daily []dailyPack
	now := float64(time.Now().UnixMilli()) / 1000
	for _, a := range accounts {
		acct, ok := a.(map[string]any)
		if !ok {
			continue
		}
		code := str(acct["PackageCode"])
		if code == "" {
			code = str(acct["SubProductCode"])
		}
		if code == "" {
			code = "other"
		}
		expiry := parseTS(acct["DeductionEndTime"], true)
		if expiry == nil {
			expiry = parseTS(acct["ExpiredTime"], false)
		}
		if expiry == nil {
			expiry = parseTS(acct["CycleEndTime"], false)
		}
		if code == dailyPackageCode && expiry != nil {
			if *expiry > now {
				pack := dailyPackOf(acct, *expiry)
				if pack.size > 0 || pack.left != nil && *pack.left > 0 {
					daily = append(daily, pack)
				}
			}
			continue
		}
		remain, used, tot := precise(acct, "CycleCapacityRemain"), precise(acct, "CycleCapacityUsed"), precise(acct, "CycleCapacitySize")
		if tot <= 0 && remain <= 0 && used <= 0 {
			remain, used, tot = precise(acct, "CapacityRemain"), precise(acct, "CapacityUsed"), precise(acct, "CapacitySize")
		}
		key := packageKey{code: code}
		if expiry != nil {
			key.expiry = *expiry
		}
		g, exists := groups[key]
		if !exists {
			name := str(acct["PackageName"])
			if name == "" {
				name = code
			}
			g = map[string]any{"name": name, "remain": 0.0, "used": 0.0, "total": 0.0, "expire_at": nil}
			if expiry != nil {
				g["expire_at"] = *expiry
			}
			groups[key] = g
			order = append(order, key)
		}
		g["remain"] = g["remain"].(float64) + math.Max(remain, 0)
		g["used"] = g["used"].(float64) + math.Max(used, 0)
		g["total"] = g["total"].(float64) + math.Max(tot, 0)
	}
	var out []map[string]any
	for _, k := range order {
		g := groups[k]
		if g["total"].(float64) > 0 || g["remain"].(float64) > 0 {
			if g["total"].(float64) <= 0 {
				g["total"] = nil
			}
			out = append(out, g)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["remain"].(float64) > out[j]["remain"].(float64) })
	return appendDailyPacks(out, daily)
}

// earliestPackageExpiry returns the soonest real per-package expiry among
// packages that still hold a positive balance — the truthful "credits will
// actually vanish" time. This is used for the account-level ExpireAt instead of
// a rolling boundary from an account summary. Returns nil when no package
// with a balance carries a known expiry.
func earliestPackageExpiry(pkgs []map[string]any) *float64 {
	var best *float64
	for _, g := range pkgs {
		if rem, _ := g["remain"].(float64); rem <= 0 {
			continue
		}
		ea, ok := g["expire_at"].(float64)
		if !ok {
			continue
		}
		if best == nil || ea < *best {
			e := ea
			best = &e
		}
	}
	return best
}

func readMeter(ctx context.Context, endpoint string, headers map[string]string) (map[string]any, int, bool, error) {
	base := endpoint + "/billing/meter/"
	data, status, err := postWithBillingHeaders(ctx, headers, base+"get-user-resource-summary", map[string]any{})
	if err != nil || status != http.StatusNotFound || strings.TrimSpace(headers["X-Enterprise-Id"]) == "" {
		return data, status, false, err
	}
	data, status, err = postWithBillingHeaders(ctx, headers, base+"get-enterprise-user-usage", map[string]any{})
	return data, status, true, err
}

func meterSuccess(data map[string]any) bool {
	raw, exists := data["code"]
	code := knownCredit(raw)
	return !exists || code != nil && *code == 0
}

func enterpriseCredit(data map[string]any) *Credit {
	u := billingData(data)
	limit, used := knownCredit(u["limitNum"]), knownCredit(u["credit"])
	if limit == nil {
		return nil
	}
	if *limit == 0 {
		return &Credit{UnknownTotal: true, NoPersonalLimit: true, Packages: []map[string]any{}}
	}
	if used == nil {
		return nil
	}
	left := max(0, *limit-*used)
	row := map[string]any{"name": "企业积分", "total": *limit, "used": *used, "remain": left}
	if reset, err := time.ParseInLocation(time.DateTime, str(u["cycleResetTime"]), billingTimezone); err == nil {
		row["reset_time"] = reset.Format("2006-01-02 15:04") + " UTC+8"
	}
	return &Credit{Total: *limit, Remain: left, Used: used, Packages: []map[string]any{row}}
}

func fetchNewCredits(ctx context.Context, mgr Credential, observation *QueryError) (*Credit, error) {
	base := mgr.Endpoint() + "/billing/meter"
	headers, err := billingHeaders(ctx, mgr)
	if err != nil {
		return nil, &QueryError{Kind: "credential", cause: err}
	}
	data, status, enterprise, err := readMeter(ctx, mgr.Endpoint(), headers)
	success := err == nil && status/100 == 2 && meterSuccess(data)
	if enterprise {
		if success {
			if cr := enterpriseCredit(data); cr != nil {
				return cr, nil
			}
			noteQuery(ctx, "invalid_response", nil)
		}
		return nil, observation
	}
	if observation.Kind == "unauthorized" || observation.Kind == "login_expired" {
		return nil, observation
	}
	var details, summary []any
	if success {
		summary = extractAccounts(data)
		for _, item := range summary {
			if row, ok := item.(map[string]any); !ok || len(row) == 0 {
				summary = nil
				noteQuery(ctx, "incomplete", nil)
				break
			}
		}
		if len(summary) == 0 && billingTotalCount(data) > 0 {
			summary = nil
			noteQuery(ctx, "incomplete", nil)
		}
	} else if err == nil && status/100 == 2 {
		noteQuery(ctx, "incomplete", nil)
	}
	failed, received := summary == nil, summary != nil
	endpoints := []struct {
		url  string
		body map[string]any
	}{
		{base + "/get-user-resource-paid-packages", map[string]any{
			"PageNumber": 1, "PageSize": 100, "PackageCodes": paidPackageCodes,
			"Status": []int{0, 1, 2, 3}, "NeedRenewInfo": true, "IsDisplayTotalInfo": true,
		}},
		{base + "/get-user-resource-free-packages", map[string]any{
			"PageNumber": 1, "PageSize": 100, "PackageCodes": freePackageCodes,
			"Status":             []int{0, 1, 2, 3},
			"IsDisplayTotalInfo": true,
		}},
	}
	for _, e := range endpoints {
		rows, err := pagedAccounts(ctx, mgr, e.url, e.body)
		if err != nil {
			switch observation.Kind {
			case "unauthorized", "login_expired", "credential":
				return nil, observation
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			failed = true
			if errors.Is(err, errIncompleteBilling) {
				noteQuery(ctx, "incomplete", nil)
			}
			continue
		}
		received = true
		details = append(details, rows...)
	}
	if failed && received {
		if !aggregateSummary(summary) {
			noteQuery(ctx, "incomplete", nil)
			return nil, observation
		}
		// CreditGroups covers the full balance; discard all partial package detail.
		details = nil
	}
	if len(summary)+len(details) == 0 {
		return nil, nil
	}
	accounts := mergeResourceAccounts(summary, details)
	packageRows := accounts
	if aggregateSummary(summary) && len(details) > 0 {
		packageRows = details
	}
	visibleRows := make([]any, 0, len(packageRows))
	for _, raw := range packageRows {
		row, _ := raw.(map[string]any)
		if unavailablePackage(row) {
			copy := make(map[string]any, len(row)+4)
			for k, v := range row {
				copy[k] = v
			}
			for _, k := range []string{"CycleCapacityRemain", "CycleCapacityRemainPrecise", "CapacityRemain", "CapacityRemainPrecise"} {
				copy[k] = 0.0
			}
			visibleRows = append(visibleRows, copy)
		} else {
			visibleRows = append(visibleRows, row)
		}
	}
	result := creditFromAccounts(accounts, visibleRows)
	cumulative := summary
	if len(cumulative) == 0 {
		cumulative = details
	}
	granted, used := 0.0, 0.0
	grantedKnown, usedKnown := len(cumulative) > 0, len(cumulative) > 0
	for _, raw := range cumulative {
		row, _ := raw.(map[string]any)
		value := func(key string) *float64 {
			if v := knownCredit(row[key+"Precise"]); v != nil {
				return v
			}
			return knownCredit(row[key])
		}
		capacity, spent := value("CycleCapacitySize"), value("CycleCapacityUsed")
		if capacity == nil || *capacity <= 0 {
			capacity, spent = value("CapacitySize"), value("CapacityUsed")
		}
		if capacity == nil {
			grantedKnown = false
		} else {
			granted += *capacity
		}
		if spent == nil {
			usedKnown = false
		} else {
			used += *spent
		}
	}
	if grantedKnown {
		result.Granted = &granted
	}
	if usedKnown {
		result.Used = &used
	}

	return result, nil
}

func fetchOldCredits(ctx context.Context, mgr Credential) *Credit {
	url := mgr.Endpoint() + "/v2/billing/meter/get-user-resource"
	now := time.Now().In(billingTimezone)
	body := map[string]any{
		"PageNumber": 1, "PageSize": 100, "ProductCode": "p_tcaca", "Status": []int{0, 1, 2, 3},
		"PackageEndTimeRangeBegin": now.Format("2006-01-02 15:04:05"),
		"PackageEndTimeRangeEnd":   now.AddDate(10, 0, 0).Format("2006-01-02 15:04:05"),
	}
	accounts, err := pagedAccounts(ctx, mgr, url, body)
	if err != nil {
		if errors.Is(err, errIncompleteBilling) {
			noteQuery(ctx, "incomplete", nil)
		}
		return nil
	}
	if len(accounts) == 0 {
		return nil
	}
	return creditFromAccounts(accounts, accounts)
}

// Only read-only billing lists are paged. Incomplete lists must not replace a
// last-known balance. Summary endpoints without paging stay single-request.
func pagedAccounts(ctx context.Context, mgr Credential, url string, body map[string]any) ([]any, error) {
	_, paged := body["PageSize"]
	query := make(map[string]any, len(body))
	for k, v := range body {
		query[k] = v
	}
	var result []any
	var previous []any
	var total int
	for page := 1; page <= 100; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if paged {
			query["PageNumber"] = page
		}
		data, err := postJSON(ctx, mgr, url, query)
		if err != nil {
			if page > 1 {
				return nil, fmt.Errorf("%w: %v", errIncompleteBilling, err)
			}
			return nil, err
		}
		rows := extractAccounts(data)
		for _, raw := range rows {
			if row, ok := raw.(map[string]any); !ok || len(row) == 0 {
				return nil, errIncompleteBilling
			}
		}
		if rows == nil {
			if page > 1 {
				return nil, errIncompleteBilling
			}
			return nil, errMissingList
		}
		total = max(total, billingTotalCount(data))
		if page > 1 && len(rows) > 0 && reflect.DeepEqual(rows, previous) {
			return nil, errIncompleteBilling
		}
		previous = rows
		result = append(result, rows...)
		if len(rows) == 0 && total > len(result) {
			return nil, errIncompleteBilling
		}
		if !paged || total > 0 && len(result) >= total || total <= 0 && len(rows) < 100 {
			return result, nil
		}
	}
	return nil, errIncompleteBilling
}

func billingTotalCount(data map[string]any) int {
	for _, path := range [][]string{{"data", "Response", "Data"}, {"data"}, {}} {
		m := data
		for _, k := range path {
			next, _ := m[k].(map[string]any)
			m = next
		}
		if n := num(m["TotalCount"]); n > 0 && n < 1<<30 {
			return int(n)
		}
	}
	return 0
}

// FetchCredits queries the account's spendable credit balance.
func FetchCredits(ctx context.Context, mgr Credential) (*Credit, error) {
	observation := &QueryError{Kind: "unavailable"}
	ctx = context.WithValue(ctx, queryKey{}, observation)
	if res, err := fetchNewCredits(ctx, mgr, observation); res != nil || err != nil {
		return res, err
	}
	if res := fetchOldCredits(ctx, mgr); res != nil {
		return res, nil
	}
	return nil, observation
}

type queryKey struct{}
type QueryError struct {
	Bare401      bool
	InvalidToken bool
	Kind         string
	Reason       string
	cause        error
}

func (e *QueryError) Unwrap() error { return e.cause }
func (e *QueryError) Error() string {
	message := e.message()
	if e.Reason != "" {
		message += "：" + e.Reason
	}
	return message
}
func (e *QueryError) message() string {
	switch e.Kind {
	case "login_expired":
		return "登录授权已失效，请重新授权"
	case "incomplete":
		return "额度明细读取不完整，保留上次额度"
	case "unauthorized":
		if e.Bare401 {
			return "额度接口暂未通过鉴权，已保留登录状态，请稍后重试"
		}
		return "额度接口鉴权失败，请重新授权"
	case "credential":
		return "无法获取有效授权，请核实登录状态"
	case "network":
		return "额度查询网络异常，请稍后重试"
	case "checkin_offline":
		return "签到服务连接失败，请稍后重试"
	case "checkin_pending":
		return "签到结果待上游确认，下次先查询状态"
	case "forbidden":
		return "额度接口访问被拒绝，请核实上游权限或防护"
	case "upstream":
		return "上游额度服务暂时异常"
	case "invalid_response":
		return "额度响应格式异常"
	default:
		return "未能获取完整额度数据，请稍后重试"
	}
}

var queryHTML = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(?:script|style)>|<[^>]*>`)
var queryJWT = regexp.MustCompile(`\beyJ[\w-]{6,}\.[\w-]{6,}\.[\w-]*`)
var queryBearer = regexp.MustCompile(`(?i)\bbearer\s+[^\s"',;<>]+`)

func queryReason(message string, headers map[string]string) string {
	for name, value := range headers {
		if !strings.EqualFold(name, "Authorization") {
			continue
		}
		token := strings.TrimSpace(strings.TrimPrefix(value, "Bearer "))
		if len(token) >= 8 {
			message = strings.ReplaceAll(message, token, "…")
		}
	}
	message = queryJWT.ReplaceAllString(message, "…")
	message = queryBearer.ReplaceAllString(message, "Bearer …")
	if strings.HasPrefix(strings.TrimSpace(message), "<") {
		message = queryHTML.ReplaceAllString(message, " ")
	}
	message = strings.Join(strings.Fields(message), " ")
	runes := []rune(message)
	if len(runes) > 200 {
		message = string(runes[:200]) + "…"
	}
	return message
}
func noteQuery(ctx context.Context, kind string, cause error) {
	if q, ok := ctx.Value(queryKey{}).(*QueryError); ok {
		rank := map[string]int{"unavailable": 0, "invalid_response": 1, "incomplete": 1, "upstream": 2, "network": 3, "forbidden": 4, "unauthorized": 5, "credential": 6, "login_expired": 7}
		if rank[kind] >= rank[q.Kind] {
			q.Kind, q.cause = kind, cause
		}
	}
}

func checkinBlocked(data map[string]any) bool {
	nested, _ := data["error"].(map[string]any)
	return strings.Contains(strings.ToLower(str(data["msg"])+" "+str(data["message"])+" "+str(nested["message"])), "blocked for security")
}

func CheckinStatus(ctx context.Context, mgr Credential) (CheckinResult, error) {
	var reason string
	data, status, err := postJSONStatus(ctx, mgr, mgr.Endpoint()+"/v2/billing/meter/checkin-activity-status", map[string]any{}, &reason)
	if err != nil {
		return CheckinResult{}, err
	}
	if checkinBlocked(data) {
		return CheckinResult{Outcome: "blocked", Message: "上游安全检查拒绝签到，今日停止自动重试"}, nil
	}
	code := knownCredit(data["code"])
	activity, ok := data["data"].(map[string]any)
	active, activeKnown := activity["active"].(bool)
	checked, checkedKnown := activity["today_checked_in"].(bool)
	if status < 200 || status >= 300 || code == nil || *code != 0 || !ok || !activeKnown || active && !checkedKnown {
		return CheckinResult{}, &QueryError{Kind: "checkin_pending", Reason: reason}
	}
	if checked {
		return CheckinResult{Already: true, Outcome: "done", Message: "上游确认今日已签到"}, nil
	}
	if !active {
		return CheckinResult{Outcome: "inactive", Message: "签到活动未开启"}, nil
	}
	return CheckinResult{Outcome: "available"}, nil
}

func MeterRejectsAuthorization(ctx context.Context, endpoint string, headers map[string]string) (denied, bare bool) {
	observation := &QueryError{}
	ctx = context.WithValue(ctx, queryKey{}, observation)
	data, status, _, err := readMeter(ctx, endpoint, withBillingIdentity(headers))
	code := knownCredit(data["code"])
	return err == nil && (status == http.StatusUnauthorized || code != nil && *code == 12153), observation.Bare401
}

func CheckinIfAvailable(ctx context.Context, mgr Credential) (CheckinResult, error) {
	status, err := CheckinStatus(ctx, mgr)
	if err != nil || status.Outcome != "available" {
		return status, err
	}
	return DailyCheckin(ctx, mgr)
}

func DailyCheckin(ctx context.Context, mgr Credential) (CheckinResult, error) {
	url := mgr.Endpoint() + "/v2/billing/meter/daily-checkin"
	var connected atomic.Bool
	claimCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	var reason string
	data, status, err := postJSONStatus(claimCtx, mgr, url, map[string]any{}, &reason)
	if err != nil {
		var query *QueryError
		if errors.As(err, &query) && query.Kind == "network" {
			kind := "checkin_offline"
			if connected.Load() {
				kind = "checkin_pending"
			}
			return CheckinResult{}, &QueryError{Kind: kind, cause: err}
		}
		return CheckinResult{}, err
	}
	if checkinBlocked(data) {
		return CheckinResult{Outcome: "blocked", Message: "上游安全检查拒绝签到，今日停止自动重试"}, nil
	}
	// 必须存在明确的 code 字段才判成功——否则非 JSON / 网关 404 / WAF 拦截等
	// 会被 num(nil)==0 误判为「签到成功」。
	if status == http.StatusUnauthorized {
		headers, err := billingHeaders(ctx, mgr)
		if err != nil {
			return CheckinResult{}, err
		}
		probe, probeStatus, enterprise, err := readMeter(ctx, mgr.Endpoint(), headers)
		code := knownCredit(probe["code"])
		summary := billingData(probe)
		_, packages := summary["Packages"].([]any)
		_, groups := summary["CreditGroups"].([]any)
		_, accounts := summary["Accounts"].([]any)
		if err == nil && probeStatus >= 200 && probeStatus < 300 && (code != nil && *code == 0 && (packages || groups || accounts) || enterprise && meterSuccess(probe) && enterpriseCredit(probe) != nil) {
			return CheckinResult{Outcome: "ineligible", Message: "账号额度授权有效，但签到接口不接受当前客户端，请在官方客户端签到"}, nil
		}
		if err == nil && (probeStatus == http.StatusUnauthorized || code != nil && *code == 12153) {
			return CheckinResult{}, &QueryError{Kind: "login_expired"}
		}
		return CheckinResult{}, &QueryError{Kind: "unauthorized", Reason: reason}
	}
	lower := strings.ToLower(str(data["msg"]) + " " + str(data["message"]))
	processing := status == http.StatusTooManyRequests && (strings.Contains(lower, "请求处理中") || strings.Contains(lower, "request is being processed") || strings.Contains(lower, "request processing"))
	if processing || status >= 500 {
		return CheckinResult{}, &QueryError{Kind: "checkin_pending", Reason: reason}
	}
	if status == http.StatusTooManyRequests {
		return CheckinResult{}, &QueryError{Kind: "upstream", Reason: reason}
	}
	codeRaw, hasCode := data["code"]
	msg := reason
	if !hasCode {
		if status >= 200 && status < 300 {
			return CheckinResult{}, &QueryError{Kind: "checkin_pending"}
		}
		if msg == "" {
			msg = "签到接口无有效响应（该站点可能不支持签到）"
		}
		return CheckinResult{OK: false, Message: msg}, nil
	}
	validCode := false
	switch v := codeRaw.(type) {
	case float64:
		validCode = !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v
	case string:
		_, e := strconv.Atoi(v)
		validCode = e == nil
	case int:
		validCode = true
	}
	code := num(codeRaw)
	if validCode && code == 12153 {
		return CheckinResult{}, &QueryError{Kind: "login_expired"}
	}
	if validCode && code == 0 && status >= 200 && status < 300 {
		result := CheckinResult{OK: true, Message: "签到成功", Outcome: "claimed"}
		payload := billingData(data)
		result.Credit = knownCredit(payload["credit"])
		result.StreakDays = int(num(payload["streak_days"]))
		if result.Credit != nil {
			result.Message += "，获得 " + strconv.FormatFloat(*result.Credit, 'f', -1, 64) + " 积分"
		}
		if result.StreakDays > 0 {
			result.Message += fmt.Sprintf("，连续 %d 天", result.StreakDays)
		}
		return result, nil
	}
	if status >= 200 && status < 300 && validCode {
		switch int(code) {
		case 1001:
			return CheckinResult{Already: true, Outcome: "done", Message: "今日已签到"}, nil
		case 1002:
			return CheckinResult{Outcome: "ineligible", Message: "该账号暂不符合签到条件"}, nil
		case 1003:
			return CheckinResult{Outcome: "inactive", Message: "签到活动未开启"}, nil
		}
	}
	for _, k := range []string{"已签到", "already checked in", "already checked-in", "already signed in"} {
		if strings.Contains(strings.ToLower(msg), k) {
			return CheckinResult{OK: false, Message: msg, Already: true, Outcome: "done"}, nil
		}
	}
	if msg == "" {
		msg = fmt.Sprintf("签到未完成（HTTP %d）", status)
	}
	return CheckinResult{OK: false, Message: msg}, nil
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
