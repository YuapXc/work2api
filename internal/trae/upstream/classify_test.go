package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"work2api/internal/trae/auth"
)

func TestClassifyLongContext5xxAsInputTooLarge(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{502, `{"error":"input too large"}`},
		{500, `{"message":"context length exceeds limit"}`},
		{503, `{"message":"上下文过长，请压缩后重试"}`},
		{413, `too large`},
	} {
		if got := Classify(tc.status, tc.body); got != ErrInputTooLarge {
			t.Fatalf("status=%d body=%q: got %v, want ErrInputTooLarge", tc.status, tc.body, got)
		}
	}
	if got := Classify(502, `{"error":"bad gateway"}`); got != ErrServer {
		t.Fatalf("plain 502: got %v, want ErrServer", got)
	}
}

func TestPersonalCatalogUsesBuilderAndPreservesWireFunction(t *testing.T) {
	const entry = `{"config_name":"kuka","display_config":{"display_name":"Kuka"},"model_detail_list":[{"model_name":"kuka__dev","max_tokens":2048}]}`
	for _, mode := range []string{"batch", "fallback", "empty", "expired"} {
		t.Run(mode, func(t *testing.T) {
			var individual atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Function  string   `json:"function"`
					Functions []string `json:"functions"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				if strings.HasSuffix(r.URL.Path, "/batch_get_detail_param") {
					if !slices.Equal(request.Functions, modelFunctions) {
						t.Error("batch function order mismatch", request.Functions)
					}
					switch mode {
					case "batch":
						fmt.Fprint(w, `{"data":{"function_configs":[{"function":"builder_v3","config_info_list":[`+entry+`]}]}}`)
					case "expired":
						fmt.Fprint(w, `{"code":1001}`)
					default:
						fmt.Fprint(w, `{"function_configs":[{"function":"builder","config_info_list":[]}]}`)
					}
					return
				}
				individual.Add(1)
				if mode == "fallback" && request.Function == "builder" {
					fmt.Fprint(w, `{"config_info_list":[`+entry+`]}`)
					return
				}
				fmt.Fprint(w, `{"config_info_list":[]}`)
			}))
			defer srv.Close()
			c := New()
			c.AgentHost = srv.URL
			models, err := c.FetchModels(&auth.Auth{Variant: "cn", AccessToken: "fixture"})
			if mode == "empty" || mode == "expired" {
				if err == nil || len(models) != 0 || mode == "expired" && individual.Load() != 0 {
					t.Fatal("empty/expired catalog accepted", models, err, individual.Load())
				}
				return
			}
			function := "builder_v3"
			if mode == "fallback" {
				function = "builder"
			}
			if err != nil || len(models) != 1 || models[0].Function != function || models[0].NativeModel != "kuka__dev" {
				t.Fatal(models, err)
			}
			body, _ := PrepareBodyResolvedWithLimits([]byte(`{"model":"kuka","max_tokens":4096,"messages":[]}`), "cn", "kuka", models[0])
			var wire map[string]any
			if json.Unmarshal(body, &wire) != nil || wire["function"] != function || wire["model_name"] != "kuka__dev" || wire["config_name"] != "kuka" || wire["max_tokens"] != float64(2048) {
				t.Fatal("catalog function or native model lost", string(body))
			}
		})
	}
}

func TestPersonalMaxUsesFunctionFromMaxEntry(t *testing.T) {
	const catalog = `{"function_configs":[
		{"function":"chat_v3","config_info_list":[{"config_name":"kuka","display_config":{"display_name":"Kuka"},"context_window_tokens":{"dev":16000,"max":32000},"model_detail_list":[{"model_name":"kuka__dev","max_tokens":2048}]}]},
		{"function":"builder_v3","config_info_list":[{"config_name":"kuka","display_config":{"display_name":"Kuka"},"model_detail_list":[{"model_name":"kuka__max","max_tokens":4096}]}]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, catalog)
	}))
	defer srv.Close()
	c := New()
	c.AgentHost = srv.URL
	models, err := c.FetchModels(&auth.Auth{Variant: "cn", AccessToken: "fixture"})
	if err != nil || len(models) != 1 {
		t.Fatal(models, err)
	}
	for _, enabled := range []bool{false, true} {
		m := models[0].WithMaxMode(enabled)
		fn, native, window, tokens := "chat_v3", "kuka__dev", int64(16000), float64(2048)
		if enabled {
			fn, native, window, tokens = "builder_v3", "kuka__max", 32000, 4096
		}
		body, _ := PrepareBodyResolvedWithLimits([]byte(`{"model":"kuka","messages":[]}`), "cn", "kuka", m)
		var wire map[string]any
		if json.Unmarshal(body, &wire) != nil || wire["function"] != fn || wire["model_name"] != native ||
			wire["config_name"] != "kuka" || wire["max_tokens"] != tokens || (wire["is_max_mode"] == true) != enabled ||
			m.EffectiveContextWindow() != window {
			t.Fatal(enabled, string(body), m.EffectiveContextWindow())
		}
	}
}

func TestClassifyPreservesExplicitStatusAndParameterErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   ErrKind
	}{
		{429, `{"message":"token limit per minute exceeded"}`, ErrSoftRate},
		{429, `{"message":"context window rate limit"}`, ErrSoftRate},
		{401, `{"message":"maximum context token invalid"}`, ErrSessionDead},
		{503, `{"message":"queue exceeds capacity"}`, ErrServer},
		{400, `{"message":"max_tokens must be positive"}`, ErrClient},
		{400, `{"message":"queue wait too long"}`, ErrClient},
		{404, `{"message":"context length model not found"}`, ErrNotFound},
		{402, `{"message":"token limit reached"}`, ErrPlanLimit},
		{500, `{"message":"maximum context length exceeded"}`, ErrInputTooLarge},
	}
	for _, tc := range cases {
		if got := Classify(tc.status, tc.body); got != tc.want {
			t.Fatalf("%d %s: %v != %v", tc.status, tc.body, got, tc.want)
		}
	}
	for _, code := range []int64{401, 429} {
		e := &SOLOStreamError{Code: code, Msg: "context length exceeded"}
		want := ErrSessionDead
		if code == 429 {
			want = ErrSoftRate
		}
		if e.Kind() != want {
			t.Fatal("stream status lost", e.Kind())
		}
	}
}

func TestDynamicReasoningNativeMapping(t *testing.T) {
	model := ModelInfo{ReasoningOptions: []string{"light", "high", "extra_high"}, DefaultReasoning: "high"}
	for _, tc := range []struct{ effort, want string }{{"low", "light"}, {"high", "high"}, {"xhigh", "extra_high"}, {"max", "extra_high"}, {"medium", ""}, {"unknown", ""}, {"", ""}} {
		raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		if tc.effort != "" {
			obj["reasoning_effort"] = tc.effort
		}
		raw, _ = json.Marshal(obj)
		result, _ := PrepareBodyResolvedWithLimits(raw, "cn", "m", model)
		var body map[string]any
		_ = json.Unmarshal(result, &body)
		got, _ := body["reasoning_effort"].(string)
		if got != tc.want {
			t.Fatalf("%s -> %s want %s, body=%s", tc.effort, got, tc.want, result)
		}
	}
	model.ReasoningOptions = append(model.ReasoningOptions, "max")
	if got, ok := model.NativeEffort("max"); !ok || got != "max" {
		t.Fatal("native max overwritten", got, ok)
	}
}

func TestEnterpriseSeatUsageUsesOnlyOwnSeat(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Cloud-IDE-JWT fixture" {
			t.Error("missing identity")
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "get_personal_quota"):
			w.Write([]byte(`{"code":0,"data":{"user_model_quota":{"user_id":"me","seat_pool_currency_quota":"100"}}}`))
		case strings.HasSuffix(r.URL.Path, "get_user_model_usage"):
			w.Write([]byte(`{"data":{"user_usage_list":[{"user_id":"other","in_seat_detail":{"chat_usage_details":[{"total_cost_currency":99}]}},{"user_id":"me","in_seat_detail":{"chat_usage_details":[{"total_cost_currency":"1.25"},{"total_cost_currency":2}]}}]}}`))
		case strings.HasSuffix(r.URL.Path, "get_personal_core_data"):
			w.Write([]byte(`{"Data":{"ResetTime":1800000000000}}`))
		}
	}))
	defer srv.Close()
	c := New()
	c.EnterpriseHost = srv.URL
	q, err := c.EnterpriseUsage(context.Background(), &auth.Auth{AccessToken: "fixture", Variant: "cn"})
	if err != nil || q.Used == nil || *q.Used != 3.25 || q.Limit == nil || *q.Limit != 100 || q.Reset == nil || *q.Reset != 1800000000 || q.Partial || q.Unit != "CNY" || calls != 4 {
		t.Fatal("incorrect seat usage", q, err, calls)
	}
	quota := map[string]any{"user_model_quota": map[string]any{"seat_pool_currency_quota": 100.0}}
	spent := map[string]any{"user_usage_list": []any{map[string]any{"user_id": "a"}, map[string]any{"user_id": "b"}}}
	q, err = parseEnterpriseQuota(quota, spent, nil, nil)
	if err != nil || q.Used != nil {
		t.Fatal("ambiguous seats guessed", q, err)
	}
	q, err = parseEnterpriseQuota(quota, nil, nil, nil)
	if err != nil || q.Used != nil {
		t.Fatal("missing spend became zero", q, err)
	}
	quota["user_model_quota"].(map[string]any)["seat_pool_currency_quota"] = 9999999999.0
	q, err = parseEnterpriseQuota(quota, nil, nil, nil)
	if err != nil || !q.Unlimited || q.Limit != nil {
		t.Fatal("unlimited became budget", q, err)
	}
}

func TestEnterpriseTokenSeatUsesTenantProduct(t *testing.T) {
	var quota, spent, core map[string]any
	for target, raw := range map[*map[string]any]string{
		&quota: `{"user_model_quota":{"user_id":"me","seat_pool_token_quota":"5000","seat_pool_currency_quota":800}}`,
		&spent: `{"user_usage_list":[{"user_id":"other","in_seat_detail":{"chat_usage_details":[{"total_token_usage":9999}]}},{"user_id":"me","in_seat_detail":{"chat_usage_details":[{"total_token_usage":"512000","total_cost_currency":1.25},{"total_token_usage":191112,"total_cost_currency":2}]}}]}`,
		&core:  `{"Data":{"ResetTime":1800000000000}}`,
	} {
		if err := json.Unmarshal([]byte(raw), target); err != nil {
			t.Fatal(err)
		}
	}
	for _, product := range []any{float64(210), "220", float64(230), "310", float64(102), nil} {
		user := map[string]any{"Data": map[string]any{"TenantInfoBase": map[string]any{"ProductType": product}}}
		got, err := parseEnterpriseQuota(quota, spent, core, user)
		wantUnit, wantLimit, wantUsed := "tokens", 50_000_000.0, 703_112.0
		if product == float64(102) || product == nil {
			wantUnit, wantLimit, wantUsed = "CNY", 800, 3.25
		}
		if err != nil || got.Unit != wantUnit || got.Limit == nil || *got.Limit != wantLimit || got.Used == nil || *got.Used != wantUsed ||
			got.Reset == nil || *got.Reset != 1800000000 {
			t.Fatal(product, got, err)
		}
	}
	user := map[string]any{"Data": map[string]any{"TenantInfoBase": map[string]any{"ProductType": 220}}}
	for _, limit := range []float64{0, 9999999999} {
		quota["user_model_quota"].(map[string]any)["seat_pool_token_quota"] = limit
		got, err := parseEnterpriseQuota(quota, nil, core, user)
		if err != nil || (limit == 0 && (got.Unit != "CNY" || got.Unlimited)) ||
			(limit > 0 && (got.Unit != "tokens" || !got.Unlimited || got.Limit != nil)) || got.Used != nil {
			t.Fatal(limit, got, err)
		}
	}
}

func TestEnterpriseAgentRequestsUseConsoleGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "get_model") || strings.Contains(r.URL.Path, "get_config") {
			w.Write([]byte(`{"config_info_list":[]}`))
			return
		}
		w.Write([]byte(`{"config_info_list":[]}`))
	}))
	defer srv.Close()
	c := New()
	c.EnterpriseHost = srv.URL
	c.AgentHost = "http://127.0.0.1:1"
	a := &auth.Auth{AccessToken: "fixture", Variant: "cn", EnterpriseConsole: true}
	if _, err := c.FetchModels(a); err != nil {
		t.Fatal("enterprise catalog did not use console gateway", err)
	}
	rc, status, _, _, err := c.ChatPreparedStreamWithHeaders(a, []byte(`{}`), a.UsesEnterpriseConsole())
	if err != nil || status != 200 {
		t.Fatal("enterprise chat did not use console gateway", status, err)
	}
	if rc != nil {
		rc.Close()
	}
}

func TestEnterpriseCatalogControlsWireIdentityAndLimits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"config_info_list":[
		{"config_name":"personal","display_config":{"display_name":"Personal"}},
		{"config_name":"seat","config_source":"2","is_custom_model":true,"display_name":"Seat","multimodal":false,"display_config":{"multimodal":true},"model_detail_list":[{"model_name":"variant","max_tokens":128},{"model_name":"native__dev","provider":"vendor","max_tokens":8192,"prompt_max_tokens":90000}]},
		{"config_name":"disabled","config_source":2,"status":false}, {"config_name":"off","config_source":2,"config_switch":false},
		{"config_name":"internal","config_source":2,"is_invisible_to_user":true},{"config_name":"embedding","config_source":2,"usage":"embed"},
		{"config_name":"local","config_source":3,"display_config":{"display_name":"local"}}]}`)
	}))
	defer server.Close()
	c := New()
	c.AgentHost, c.EnterpriseHost = server.URL, server.URL
	for _, enterprise := range []bool{false, true} {
		models, err := c.FetchModels(&auth.Auth{AccessToken: "fixture", Variant: "cn", EnterpriseConsole: enterprise})
		if err != nil {
			t.Fatal(err)
		}
		if len(models) == 0 || models[0].ID != "personal" || models[0].Enterprise != nil {
			t.Fatal(models)
		}
		if !enterprise {
			if len(models) != 1 {
				t.Fatal("personal catalog includes seat", models)
			}
			continue
		}
		if len(models) != 2 || models[1].ID != "seat" || models[1].Name != "Seat" || models[1].MaxTokens != 8192 {
			t.Fatal(models)
		}
		for _, tc := range []struct {
			request string
			want    int
		}{{`{}`, 8192}, {`{"max_tokens":256}`, 256}, {`{"max_tokens":32,"max_completion_tokens":40000}`, 8192}} {
			raw, limits := PrepareBodyResolvedWithLimits([]byte(tc.request), "cn", "seat", models[1])
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			hyper, _ := body["enterprise_custom_hyper_params"].(map[string]any)
			if body["model_name"] != "native__dev" || body["provider"] != "vendor" || body["config_source"] != 2.0 || body["is_custom_model"] != true || limits["max_tokens"] != tc.want || body["max_tokens"] != float64(tc.want) || hyper["max_tokens"] != body["max_tokens"] || hyper["prompt_max_tokens"] != 90000.0 || hyper["multimodal"] != false {
				t.Fatal(body, limits)
			}
		}
		raw, _ := PrepareBodyResolvedWithLimits([]byte(`{"provider":"client","config_source":2,"enterprise_custom_hyper_params":{"max_tokens":7}}`), "cn", "personal", models[0])
		if strings.Contains(string(raw), "provider") || strings.Contains(string(raw), "config_source") || strings.Contains(string(raw), "hyper_params") {
			t.Fatal(string(raw))
		}
	}
}

func TestPreparedEnterpriseRequestKeepsItsEndpoint(t *testing.T) {
	consoleCalls, consumerCalls := 0, 0
	console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		consoleCalls++
		body, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(body), `"config_source":2`) {
			t.Error("enterprise parameters missing")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: done\ndata: {}\n\n")
	}))
	defer console.Close()
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		consumerCalls++
		w.WriteHeader(400)
	}))
	defer consumer.Close()
	client := New()
	client.EnterpriseHost, client.AgentHost = console.URL, consumer.URL
	a := &auth.Auth{Variant: "cn", AccessToken: "fixture", EnterpriseConsole: true}
	body, _ := PrepareBodyResolvedWithLimits([]byte(`{}`), "cn", "seat", ModelInfo{ID: "seat", ConsoleRoute: true, Enterprise: &EnterpriseModel{ModelName: "native"}, MaxTokens: 128})
	if changed, err := a.FallbackToConsumer(); !changed || err != nil {
		t.Fatal(changed, err)
	}
	rc, status, _, _, err := client.ChatPreparedStreamWithHeaders(a, body, true)
	if rc != nil {
		rc.Close()
	}
	if err != nil || status != 200 || consoleCalls != 1 || consumerCalls != 0 {
		t.Fatal("prepared request changed billing endpoint", consoleCalls, consumerCalls, status, err)
	}
}

func TestEnterpriseDirectory4245Fallback(t *testing.T) {
	for _, status := range []int{200, 400} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					w.WriteHeader(status)
					io.WriteString(w, `{"code":4245}`)
					return
				}
				io.WriteString(w, `{"config_info_list":[]}`)
			}))
			defer server.Close()
			c := New()
			c.EnterpriseHost = server.URL
			c.AgentHost = server.URL
			a := &auth.Auth{AccessToken: "fixture", Variant: "cn", EnterpriseConsole: true}
			if _, err := c.FetchModels(a); err != nil || calls != 2 || a.UsesEnterpriseConsole() {
				t.Fatal("directory fallback", calls, err)
			}
			if _, err := c.FetchModels(a); err != nil || calls != 3 {
				t.Fatal("repeated console request", calls, err)
			}
		})
	}
}

func TestModelPlanRejectionAndMaxModeCatalog(t *testing.T) {
	for _, raw := range []string{`{"code":1005,"extra":{"plan":2}}`, `{"code":1005,"extra":"{\"plan\":0}"}`} {
		if Classify(400, raw) != ErrModelPlan || Classify(401, raw) != ErrSessionDead {
			t.Fatal(raw)
		}
		event, err := ParseSOLOLine("error", raw)
		if err != nil || (&SOLOStreamError{Code: event.ErrorCode, PlanPresent: event.PlanPresent}).Kind() != ErrModelPlan {
			t.Fatal(event, err)
		}
	}
	if Classify(400, `{"code":1005,"extra":{"plan":null}}`) != ErrPlanLimit {
		t.Fatal("unreported plan invented")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"config_info_list":[{"config_name":"wide","display_config":{"display_name":"Wide","max_mode":true},"context_window_tokens":{"dev":116000,"max":1000000},"model_detail_list":[{"max_tokens":64000}]}]}`)
	}))
	defer srv.Close()
	client := New()
	client.AgentHost = srv.URL
	models, err := client.FetchModels(&auth.Auth{Variant: "cn", AccessToken: "fixture"})
	if err != nil || len(models) != 1 {
		t.Fatal(models, err)
	}
	for _, enabled := range []bool{false, true} {
		m := models[0].WithMaxMode(enabled)
		want := int64(116000)
		if enabled {
			want = 1000000
		}
		if m.EffectiveContextWindow() != want {
			t.Fatal(m)
		}
		raw, _ := PrepareBodyResolvedWithLimits([]byte(`{"messages":[]}`), "cn", "wide", m)
		var body map[string]any
		json.Unmarshal(raw, &body)
		if (body["is_max_mode"] == true) != enabled {
			t.Fatal(string(raw))
		}
	}
	cfg := directConfig("custom_openai_compatible", []byte(`{"status":true,"auth_type":"0","ak":"private-key","base_url":"https://model.example/v1/chat/completions"}`))
	if cfg == nil {
		t.Fatal("valid direct catalog discarded")
	}
	secretModel := ModelInfo{Enterprise: &EnterpriseModel{ModelName: "custom", Direct: cfg}}
	raw, _ := json.Marshal(secretModel)
	if strings.Contains(string(raw), "private-key") || strings.Contains(string(raw), "model.example") {
		t.Fatal("direct secret escaped catalog", string(raw))
	}
	for _, raw := range []string{`{"status":false,"auth_type":0,"ak":"key","base_url":"https://model.example/chat/completions"}`, `{"status":true,"auth_type":1,"ak":"key","base_url":"https://model.example/chat/completions"}`, `{"status":true,"auth_type":0,"ak":"key","base_url":"https://user:pass@model.example/chat/completions"}`} {
		if directConfig("custom_openai_compatible", []byte(raw)) != nil {
			t.Fatal(raw)
		}
	}
}

func TestRejectionHintBoundaries(t *testing.T) {
	ev, err := ParseSOLOLine("", `{"code":200}`)
	if err != nil || ev.Event == "error" {
		t.Fatal(ev, err)
	}
	for body, want := range map[string]string{
		`{"message":"known","extra":{"type":"bad"}}`:            "",
		`{"extra":{"reason":"Bearer private","key":"private"}}`: "上游附加信息已隐藏",
		`{"extra":{"type":"limit_hit","limit":4}}`:              "type=limit_hit，limit=4",
	} {
		if got := RejectionHint([]byte(body)); got != want {
			t.Fatal(got)
		}
	}
}

func TestDomesticRateLimit4011(t *testing.T) {
	raw := `{"code":4011,"message":"requests have exceeded the rate limit"}`
	for _, status := range []int{200, 400, 502} {
		if Classify(status, raw) != ErrSoftRate {
			t.Fatalf("HTTP %d did not classify 4011 as temporary", status)
		}
	}
	for _, name := range []string{"", "error"} {
		for _, body := range []string{raw, strings.Replace(raw, `"code"`, `"biz_code"`, 1)} {
			event, err := ParseSOLOLine(name, body)
			if err != nil || event.Event != "error" || (&SOLOStreamError{Code: event.ErrorCode}).Kind() != ErrSoftRate {
				t.Fatal(event, err)
			}
		}
	}
}

func TestDesktopOnlyCatalogKeepsSourceAndFunction(t *testing.T) {
	const base = `{"config_name":"shared","display_config":{"display_name":"SOLO name"}}`
	const desktopOnly = `{"config_name":"Kuka-T","display_config":{"display_name":"Kuka-T"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		desktop := req.Header.Get("X-App-Version") == "3.4.30"
		switch req.URL.Path {
		case "/api/ide/v1/batch_get_detail_param":
			configs := base
			if desktop {
				if req.Header.Get("X-Ide-Version") != "3.4.30" || req.Header.Get("X-Ide-Version-Code") != "20261201" || req.Header.Get("X-App-Version-Code") != "20261201" {
					t.Error("desktop version headers inconsistent")
				}
				configs = strings.Replace(base, "SOLO name", "IDE name", 1) + "," + desktopOnly
			}
			io.WriteString(w, `{"function_configs":[{"function":"solo_agent","config_info_list":[`+configs+`]}]}`)
		case EpChat:
			if !desktop {
				t.Error("desktop-only model sent as SOLO")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: done\ndata: {}\n\n")
		default:
			t.Error("unexpected path", req.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New()
	c.AgentHost = srv.URL
	c.StreamHTTP = srv.Client()
	a := &auth.Auth{Variant: "cn", AccessToken: "fixture"}
	entries, err := c.FetchModels(a)
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
	for _, model := range entries {
		if model.ID == "shared" && (model.Desktop || model.Name != "SOLO name") {
			t.Fatal(model)
		}
		if model.ID == "Kuka-T" {
			if !model.Desktop || model.Function != "solo_agent" {
				t.Fatal(model)
			}
			body, _ := PrepareBodyResolvedWithLimits([]byte(`{"messages":[]}`), "cn", model.ID, model)
			stream, status, _, _, err := c.ChatPreparedStreamWithHeaders(a, body, false, model.Desktop)
			if err != nil || status != 200 || stream == nil {
				t.Fatal(status, err)
			}
			stream.Close()
		}
	}
}

func TestCNModelCatalogFiltersOnlyKnownPersonalPlans(t *testing.T) {
	catalog := `{"config_info_list":[{"config_name":"baseline","display_config":{"display_name":"Base"}},{"config_name":"restricted","display_config":{"display_name":"Wide","max_mode":true},"display_contact_config":"{\"access\":{\"data\":{\"identity_list\":[\"3\"]}}}","context_window_tokens":{"dev":116000,"max":1000000}}]}`
	for _, tc := range []struct {
		name, packs, variant     string
		enterprise, unrestricted bool
		wantReads                int
	}{
		{"lite", `{"user_entitlement_pack_list":[{"entitlement_base_info":{"product_type":8}}]}`, "cn", false, false, 1},
		{"ultra", `{"data":{"user_entitlement_pack_list":[{"entitlement_base_info":{"product_type":8}},{"entitlement_base_info":{"product_type":6}}]}}`, "solo", false, true, 1},
		{"unknown", `{}`, "cn", false, true, 1},
		{"unavailable", `{"code":1005,"user_entitlement_pack_list":[]}`, "cn", false, true, 1},
		{"enterprise", `{}`, "cn", true, true, 0},
		{"intl", `{}`, "intl", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == EpEntUsage {
					reads++
					io.WriteString(w, tc.packs)
					return
				}
				io.WriteString(w, catalog)
			}))
			defer srv.Close()
			client := New()
			client.AgentHost, client.EnterpriseHost, client.UgHost = srv.URL, srv.URL, srv.URL
			models, err := client.FetchModels(&auth.Auth{Variant: tc.variant, EnterpriseConsole: tc.enterprise, AccessToken: "fixture"})
			if err != nil || len(models) == 0 || models[0].ID != "baseline" || (len(models) == 2) != tc.unrestricted || reads != tc.wantReads {
				t.Fatal(models, err, reads)
			}
		})
	}
}

func TestEnterpriseTwinIDsPreservePhysicalConfig(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		preset := `{"config_name":"kimi","config_source":1,"display_config":{"display_name":"Preset"},"model_detail_list":[{"model_name":"preset__dev"}]}`
		tenant := `{"config_name":"kimi","config_source":2,"provider":"aliyuncs","display_name":"Tenant","model_detail_list":[{"model_name":"tenant","max_tokens":4096}]}`
		if reverse {
			preset, tenant = tenant, preset
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"config_info_list":[%s,%s,{"config_name":"AI/model","config_source":2,"provider":"vendor","display_name":"Other","model_detail_list":[{"model_name":"other"}]}]}`, preset, tenant)
		}))
		c := New()
		c.EnterpriseHost = server.URL
		models, err := c.FetchModels(&auth.Auth{AccessToken: "fixture", Variant: "cn", EnterpriseConsole: true})
		server.Close()
		if err != nil || len(models) != 3 {
			t.Fatal(models, err)
		}
		var twin, other ModelInfo
		for _, m := range models {
			if m.ID == "aliyuncs//kimi" {
				twin = m
			}
			if m.ID == "AI/model" {
				other = m
			}
		}
		if twin.Enterprise == nil || !other.MatchesID("vendor//AI/model") {
			t.Fatal("enterprise model hidden or renamed", models)
		}
		raw, _ := PrepareBodyResolvedWithLimits([]byte(`{}`), "cn", twin.ID, twin)
		var wire map[string]any
		json.Unmarshal(raw, &wire)
		if wire["config_name"] != "kimi" || wire["model"] != "kimi" || wire["config_source"] != float64(2) || wire["model_name"] != "tenant" {
			t.Fatal(string(raw))
		}
	}
	if Classify(400, `{"code":4026}`) != ErrContextWindow || (&SOLOStreamError{Code: 4026}).Kind() != ErrContextWindow {
		t.Fatal("4026 classification lost")
	}
}

func TestPaygoQuotaIsIndependent(t *testing.T) {
	for _, v := range []any{nil, "", false, "bad", -1.0, 0.0, "3.5"} {
		q := map[string]any{"seat_pool_currency_quota": 0.0, "paygo_currency_quota": 400.0}
		parse := func() *EnterpriseQuota {
			x, err := parseEnterpriseQuota(map[string]any{"user_model_quota": q}, nil, map[string]any{"Data": map[string]any{"PayAsYouGoUsed": v}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return x
		}
		x := parse()
		if *x.Limit != 0 || *x.PaygoLimit != 400 || (x.PaygoUsed != nil) != (v == 0.0 || v == "3.5") {
			t.Fatal(v, x)
		}
		for _, limit := range []any{nil, 0.0, -1.0, 9999999999.0} {
			q["paygo_currency_quota"] = limit
			if x := parse(); x.PaygoLimit != nil || (x.PaygoUsed != nil) != (limit == 9999999999.0 && v == "3.5") {
				t.Fatal(limit, v, x)
			}
		}
	}
}

func TestClassifyTraeRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		wire string
		want ErrKind
	}{
		{`{"code":"4011","message":"access_rejected [U002]"}`, ErrChannelRejected},
		{`{"biz_code":"4011","message":"access_rejected [U001]"}`, ErrSoftRate},
		{`{"code":"4026"}`, ErrContextWindow},
		{`{"error":{"code":"4026"}}`, ErrContextWindow},
		{`{"error":{"code":4011,"msg":"access_rejected [U002]"}}`, ErrChannelRejected},
		{`{"biz_code":4026}`, ErrContextWindow},
		{`{"message":"context_length_exceeded"}`, ErrInputTooLarge},
		{`{"message":"prompt is too long"}`, ErrInputTooLarge},
	} {
		if got := Classify(403, tc.wire); got != tc.want {
			t.Errorf("HTTP %s got %v", tc.wire, got)
		}
		e, err := ParseSOLOLine("error", tc.wire)
		if err != nil || (&SOLOStreamError{Code: e.ErrorCode, Msg: e.ErrorMessage}).Kind() != tc.want {
			t.Errorf("SSE %s got %+v %v", tc.wire, e, err)
		}
	}
}
