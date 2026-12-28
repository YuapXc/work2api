package opencode

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

type fallbackTransport func(*http.Request) (*http.Response, error)

func (f fallbackTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInferencePreservesRejectionOnBrokenBody(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Second} {
		body, writer := io.Pipe()
		client := &http.Client{Transport: fallbackTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 401, Header: http.Header{"Retry-After": {"12"}}, Body: body}, nil
		})}
		go func() { io.WriteString(writer, "partial"); writer.CloseWithError(io.ErrUnexpectedEOF) }()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.test", nil)
		resp, err := doInferenceAttempt(client, req, protocol.Chat, timeout)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 401 || resp.Header.Get("Retry-After") != "12" || len(raw) != 0 {
			t.Fatal(resp.StatusCode, string(raw), err)
		}
	}
}

func TestInferenceRecordsHeadersBeforeReadingOutput(t *testing.T) {
	ctx, timing := streamwatch.WithTiming(t.Context())
	body, release := io.Pipe()
	defer body.Close()
	defer release.Close()
	client := &http.Client{Transport: fallbackTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"fixture"}}, Body: body}, nil
	})}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamwatch.StartAttempt(ctx)
	result := make(chan error, 1)
	go func() {
		resp, err := readInferenceAttempt(client, req, protocol.Chat)
		if resp != nil {
			resp.Body.Close()
		}
		result <- err
	}()
	deadline := time.After(time.Second)
	for !timing.Snapshot().AttemptStages[0].Finished {
		select {
		case <-deadline:
			t.Fatal("header timing waited for SSE output")
		case <-time.After(time.Millisecond):
		}
	}
	stage := timing.Snapshot().AttemptStages[0]
	if stage.HTTPStatus != 200 || stage.UpstreamRequestID != "fixture" {
		t.Fatal("missing HTTP stage information", stage)
	}
	_, err = io.WriteString(release, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
	if err != nil || <-result != nil {
		t.Fatal("SSE prefix was not released", err)
	}
}

func TestInferenceMessagesBetaOnlyForKnownV2Endpoint(t *testing.T) {
	for _, tc := range []struct {
		base  string
		proto protocol.Protocol
		beta  string
	}{
		{"https://opencode.ai/inference", protocol.Anthropic, "true"},
		{"https://opencode.ai/inference/", protocol.Anthropic, "true"},
		{"https://opencode.ai/inference", protocol.Chat, ""},
		{"https://opencode.ai/inference", protocol.Responses, ""},
		{"https://opencode.ai/zen", protocol.Anthropic, ""},
		{"https://custom.invalid/inference", protocol.Anthropic, ""},
	} {
		req, err := newUpstreamRequest(context.Background(), tc.base, tc.proto, []byte(`{}`), RequestIDs{}, "synthetic-key")
		if err != nil || req.URL.Query().Get("beta") != tc.beta {
			t.Fatalf("unexpected beta flag for %s %s: %v %v", tc.base, tc.proto, req, err)
		}
	}
}

func TestTierTransportFailurePreservesRealUpstreamError(t *testing.T) {
	for _, status := range []int{429, 503} {
		cfg := Config{Retry: RetryConfig{MaxAttempts: 1}}
		cfg.Upstream.Anonymous = "https://anonymous.invalid"
		cfg.Upstream.Zen = "https://paid.invalid"
		transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		// Keep background proxy health probes out of this deterministic lane test.
		transports.items[0].checking.Store(true)
		calls := 0
		transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host == "anonymous.invalid" {
				return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"37"}}, Body: io.NopCloser(strings.NewReader(`{"error":"busy"}`)), Request: r}, nil
			}
			return nil, errors.New("synthetic connection failure")
		})}
		keys, _ := newNodePool([]string{"synthetic-key"}, transports, time.Second)
		rt := &Runtime{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: keys, goNodes: &nodePool{}, anonymous: newAnonymousPool(true, transports, time.Second), catalog: NewCatalog(TierZen, nil)}
		uid := ""
		route := Route{ID: "probe", Tier: TierZen, Protocol: protocol.Chat, Anonymous: true, KeyTiers: []Tier{TierZen}}
		resp, effective, _, err := rt.doUpstreamTiers(context.Background(), route, fixtureRouteBodies(map[Tier][]byte{TierZen: []byte(`{"model":"probe","messages":[]}`)}), RequestIDs{Session: "probe", AccountUID: &uid}, 0)
		if err != nil || resp == nil {
			t.Fatal("real error replaced by transport failure", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if calls != 2 || resp.StatusCode != status || resp.Header.Get("Retry-After") != "37" || string(body) != `{"error":"busy"}` || !effective.Anonymous || uid != "opencode:anonymous" {
			t.Fatalf("wrong retained response calls=%d status=%d route=%+v uid=%s body=%s", calls, resp.StatusCode, effective, uid, body)
		}
	}
}

func TestModelRetirementUsesOnlyEligibleTier(t *testing.T) {
	transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transports.items[0].checking.Store(true)
	var calls []string
	transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Host)
		status, body := 200, `{"choices":[{"message":{"content":"ok"}}]}`
		if r.URL.Host == "go.invalid" {
			status, body = 400, `{"error":{"message":"Model probe isn’t included in OpenCode Go. See the models list."}}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	zen, _ := newNodePool([]string{"zen-key"}, transports, time.Second)
	goNodes, _ := newNodePool([]string{"go-key-1", "go-key-2"}, transports, time.Second)
	cat := NewCatalog(TierGo, map[string]string{"probe": "chat"})
	cat.ReplaceWithCapabilities([]string{"probe"}, []string{"probe"}, nil, nil, nil)
	rt := &Runtime{cfg: Config{Retry: RetryConfig{MaxAttempts: 4}}, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: zen, goNodes: goNodes, catalog: cat, goSubscription: &subscriptionState{}}
	rt.cfg.Upstream.Go, rt.cfg.Upstream.Zen = "https://go.invalid", "https://zen.invalid"
	route, err := cat.Route("probe", true, true, false)
	if err != nil || route.Tier != TierGo {
		t.Fatal(route, err)
	}
	body := []byte(`{"model":"probe","messages":[]}`)
	resp, effective, used, err := rt.doUpstreamTiers(t.Context(), route, fixtureRouteBodies(map[Tier][]byte{TierZen: body, TierGo: body}), RequestIDs{Session: "probe"}, 0)
	if err != nil || resp == nil || resp.StatusCode != 200 || effective.Tier != TierZen || used != 2 || strings.Join(calls, ",") != "go.invalid,zen.invalid" {
		t.Fatal(effective, used, calls, err)
	}
	defer resp.Body.Close()
	cat.ReplaceWithCapabilities([]string{"probe"}, []string{"probe"}, nil, nil, nil)
	route, err = cat.Route("probe", true, true, false)
	if err != nil || len(route.KeyTiers) != 1 || route.KeyTiers[0] != TierZen {
		t.Fatal("stale catalog restored refused tier", route, err)
	}
	if routes, _ := cat.AvailableModels(false, true, false); len(routes) != 0 {
		t.Fatal("refused model was published for Go", routes)
	}
	for _, tc := range []struct {
		status  int
		tier    Tier
		message string
		wanted  bool
	}{
		{410, TierZen, "Model probe has been deprecated. Use step-5 instead.", true},
		{410, TierZen, "Model another has been deprecated.", false},
		{410, TierZen, "Session has been retired", false},
		{400, TierZen, "Model probe is not included in OpenCode Go.", false},
		{400, TierGo, "Model probe is not included in OpenCode.", true},
		{400, TierGo, "Model probe is not included in OpenCode GoTeam.", false},
	} {
		raw := `{"message":"` + tc.message + `"}`
		reject := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(raw))}
		got := modelTierRejection(reject, tc.tier, "probe")
		kept, _ := io.ReadAll(reject.Body)
		_ = reject.Body.Close()
		if got != tc.wanted || string(kept) != raw {
			t.Fatal(tc, got, string(kept))
		}
	}
}

func TestRetiredModelDoesNotDisableAnotherZenLane(t *testing.T) {
	const model = "probe-free"
	old := NewCatalog(TierZen, map[string]string{model: "chat"})
	old.ReplaceWithCapabilities([]string{model}, nil, nil, nil, nil)
	old.rejectModel(model, TierZen, anonymousModelScope)
	if route, err := old.Route(model, true, false, true); err != nil || route.Anonymous || len(route.KeyTiers) != 1 {
		t.Fatal("anonymous rejection affected Zen keys", route, err)
	}
	old.rejectModel(model, TierZen, "")
	current := NewCatalog(TierZen, map[string]string{model: "chat"})
	current.CopyState(old)
	current.clearModelRejections(TierZen, anonymousModelScope)
	if route, err := current.Route(model, true, false, true); err != nil || !route.Anonymous || len(route.KeyTiers) != 0 {
		t.Fatal("new endpoint inherited an unrelated rejection", route, err)
	}
}

func TestCatalogRetiredModelIsDistinctFromUnknown(t *testing.T) {
	cat := NewCatalog(TierZen, map[string]string{"retired": "chat", "live": "chat"})
	cat.ReplaceWithCapabilities([]string{"retired", "live"}, nil, nil, nil, nil)
	cat.mu.Lock()
	if cat.modelMeta == nil {
		cat.modelMeta = make(map[Tier]map[string]Metadata)
	}
	if cat.modelMeta[TierZen] == nil {
		cat.modelMeta[TierZen] = make(map[string]Metadata)
	}
	cat.modelMeta[TierZen]["retired"] = Metadata{Deprecated: true}
	cat.mu.Unlock()
	if !cat.Retired("retired") {
		t.Fatal("retired model was not classified")
	}
	if cat.Retired("unknown") {
		t.Fatal("unknown model was classified as retired")
	}
	if cat.Retired("live") {
		t.Fatal("supported model was classified as retired")
	}
}

func TestServeReportsRetiredModelAsGone(t *testing.T) {
	cat := NewCatalog(TierZen, map[string]string{"retired": "chat"})
	cat.ReplaceWithCapabilities([]string{"retired"}, nil, nil, nil, nil)
	cat.mu.Lock()
	if cat.modelMeta == nil {
		cat.modelMeta = make(map[Tier]map[string]Metadata)
	}
	if cat.modelMeta[TierZen] == nil {
		cat.modelMeta[TierZen] = make(map[string]Metadata)
	}
	cat.modelMeta[TierZen]["retired"] = Metadata{Deprecated: true}
	cat.mu.Unlock()
	rt := &Runtime{
		ready:    true,
		catalog:  cat,
		zenNodes: &nodePool{},
		goNodes:  &nodePool{},
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	w := httptest.NewRecorder()
	report, err := rt.Serve(t.Context(), provider.ServeRequest{
		Protocol: provider.ProtocolChat,
		Writer:   w,
		Payload:  map[string]any{"model": "opencode/retired", "messages": []any{}},
	})
	if err != nil || report.Status != "error" || w.Code != http.StatusGone || !strings.Contains(w.Body.String(), "model_not_found") {
		t.Fatalf("retired model response: status=%d report=%+v err=%v body=%s", w.Code, report, err, w.Body.String())
	}
}

func TestGoKeyOffersOnlyZenFreeTextViaOfficialTransport(t *testing.T) {
	prices, err := decodeModelsDev([]byte(`{"opencode":{"models":{"messages-free":{"cost":{"input":0,"output":0},"provider":{"api":"https://opencode.ai/inference/anthropic/v1"}},"zen-free":{"cost":{"input":0,"output":0}},"go-free":{"cost":{"input":0,"output":0}},"paid-free":{"cost":{"input":2,"output":2}},"image-free":{"cost":{"input":0,"output":0},"modalities":{"output":["image"]}},"retired-free":{"status":"deprecated","cost":{"input":0,"output":0}}}},"opencode-go":{"models":{"go-free":{}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	cat := NewCatalog(TierGo, nil)
	cat.setModelOrigins("https://opencode.ai/zen", "https://opencode.ai/zen/go", "https://custom.invalid/zen")
	cat.SetPricingStore(&PricingStore{models: prices, updatedAt: time.Now()})
	cat.ReplaceWithCapabilities(nil, []string{"go-free"}, map[Tier]map[string]protocol.Protocol{TierGo: {"go-free": protocol.Chat}}, nil, nil)
	routes, _ := cat.AvailableModels(false, true, false)
	if len(routes) != 3 || routes[0].ID != "go-free" || routes[0].GoZenFree ||
		routes[1].ID != "messages-free" || !routes[1].GoZenFree || routes[1].Protocol != protocol.Anthropic ||
		routes[2].ID != "zen-free" || !routes[2].GoZenFree {
		t.Fatal("wrong published Go and Zen models", routes)
	}
	route := routes[2]
	transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transports.items[0].checking.Store(true)
	calls := 0
	consoleCalls := 0
	transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/console/api/v2/config" {
			consoleCalls++
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture-go-secret" {
				t.Error("wrong Console credential")
			}
			return subscriptionJSON(200, `{"providers":{"opencode":{"headers":{"X-OpenCode-Org-Id":"fixture-org","X-Api-Key":"ignore"}}}}`), nil
		}
		calls++
		if r.URL.Host != "opencode.ai" || r.Header.Get("x-opencode-org-id") != "fixture-org" {
			t.Error("unexpected Zen route or credential")
		}
		switch calls {
		case 1:
			if r.URL.Path != "/inference/openai/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture-go-secret" || r.Header.Get("x-api-key") != "" {
				t.Error("wrong Zen Chat path", r.URL.Path)
			}
		case 2:
			if r.URL.Path != "/inference/anthropic/v1/messages" || r.Header.Get("x-api-key") != "fixture-go-secret" || r.Header.Get("Authorization") != "" {
				t.Error("wrong Zen Messages path", r.URL.Path)
			}
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`)), Request: r}, nil
	})}
	goPool, _ := newNodePool([]string{"fixture-go-secret"}, transports, time.Second)
	rt := &Runtime{catalog: cat, cfg: Config{Retry: RetryConfig{MaxAttempts: 1}}, goNodes: goPool, zenNodes: &nodePool{}, anonymous: newAnonymousPool(true, transports, time.Second), goSubscription: &subscriptionState{}}
	rt.cfg.Upstream.Anonymous = "https://custom.invalid/zen"
	bodies := fixtureRouteBodies(map[Tier][]byte{TierZen: []byte(`{"model":"zen-free","messages":[]}`)})
	resp, _, used, err := rt.doUpstreamTiers(t.Context(), route, bodies, RequestIDs{}, 0)
	if err != nil || resp == nil || resp.StatusCode != 200 || calls != 1 || used != 1 {
		t.Fatal(err, calls, used)
	}
	resp.Body.Close()
	resp, _, used, err = rt.doUpstreamTiers(t.Context(), routes[1], bodies, RequestIDs{}, 0)
	if err != nil || resp == nil || resp.StatusCode != 200 || calls != 2 || consoleCalls != 1 || used != 1 {
		t.Fatal(err, calls, used)
	}
	resp.Body.Close()
	cat.setModelOrigins("https://opencode.ai/zen", "https://custom.invalid/go", "https://opencode.ai/inference")
	if _, err := cat.Route("zen-free", false, true, false); err == nil {
		t.Fatal("custom Go URL enabled public access")
	}
}

func TestGoZenFallsBackOnlyAfterKeyRefusal(t *testing.T) {
	const key = "fixture-go"
	for _, tc := range []struct {
		status, budget, wantCalls, wantStatus int
		revoke                                bool
	}{
		{401, 3, 2, 200, false},
		{402, 3, 2, 200, false},
		{403, 3, 2, 200, false},
		{429, 3, 1, 429, false},
		{401, 1, 1, 401, false},
		{403, 3, 1, 403, true},
	} {
		transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
			status, body := tc.status, `{"error":{"message":"fixture refusal"}}`
			if r.URL.Path == "/console/api/v2/config" {
				return subscriptionJSON(200, `{"providers":{"opencode":{"headers":{"x-opencode-org-id":"fixture-org"}}}}`), nil
			}
			calls++
			switch calls {
			case 1:
				if r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("x-opencode-org-id") != "fixture-org" {
					t.Error("personal attempt used wrong identity")
				}
			case 2:
				if r.Header.Get("Authorization") != "Bearer public" || r.Header.Get("x-opencode-org-id") != "" {
					t.Error("public retry inherited private identity")
				}
				status, body = 200, `{"choices":[{"message":{"content":"ok"}}]}`
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		goPool, _ := newNodePool([]string{key}, transports, time.Second)
		rt := &Runtime{goNodes: goPool, cfg: Config{Retry: RetryConfig{MaxAttempts: tc.budget}}, catalog: NewCatalog(TierGo, nil)}
		route := Route{ID: "zen-free", Tier: TierZen, Protocol: protocol.Chat, Anonymous: true, GoZenFree: true}
		ctx := provider.WithInvocation(t.Context(), provider.Invocation{Check: func(_ context.Context, ref provider.AccountRef, _ string) error {
			if tc.revoke && ref.LocalID == "opencode:anonymous" {
				return &provider.DispatchError{Status: 403}
			}
			return nil
		}})
		var account string
		resp, _, used, err := rt.doUpstreamTiers(ctx, route, fixtureRouteBodies(map[Tier][]byte{TierZen: []byte(`{"model":"zen-free","messages":[]}`)}), RequestIDs{AccountUID: &account}, 0)
		if err != nil || resp == nil || resp.StatusCode != tc.wantStatus || calls != tc.wantCalls || used > tc.budget {
			t.Fatal(tc, resp, calls, used, err)
		}
		resp.Body.Close()
		if tc.wantCalls == 2 && account != "opencode:anonymous" || tc.wantCalls == 1 && account != PortalKeyUID(key) {
			t.Fatal("incorrect usage attribution", tc, account)
		}
		if goPool.nodes[0].failures.Load() != 0 || goPool.nodes[0].cooldownUntil.Load() != 0 {
			t.Fatal("Zen refusal penalized the Go route", tc)
		}
	}
}

func TestOfficialOpenCodeChatUsesCompletionBudget(t *testing.T) {
	for _, base := range []string{"https://opencode.ai/zen", "https://opencode.ai/zen/go", "https://example.test/zen"} {
		route := Route{ID: "deepseek-v4.1-flash", Tier: TierZen, Protocol: protocol.Chat}
		if officialGoBase(base) {
			route.Tier = TierGo
		}
		rt := &Runtime{cfg: Config{Upstream: UpstreamConfig{Zen: base, Go: base}}}
		input := map[string]any{"model": route.ID, "input": "hello", "max_output_tokens": 233}
		raw, effective, err := rt.prepareRouteBody(protocol.Responses, route, input, false, route.Tier)
		field := "max_tokens"
		if officialInferenceURL(base) {
			field = "max_completion_tokens"
		}
		if err != nil || len(effective) != 1 || effective[field] != 233 || !strings.Contains(string(raw), `"`+field+`":233`) {
			t.Fatal(base, string(raw), effective, err)
		}
	}
}

func TestResponsesThinkingBudgetReachesNativeMessages(t *testing.T) {
	transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transports.items[0].checking.Store(true)
	posts := 0
	transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
		posts++
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || r.URL.Path != "/v1/messages" ||
			jsonutil.IntAt(payload, "thinking", "budget_tokens") != 8192 || jsonutil.IntAt(payload, "max_tokens") != 9192 {
			t.Fatalf("invalid Messages request: path=%s body=%v err=%v", r.URL.Path, payload, err)
		}
		body := `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-fixture","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	zen, _ := newNodePool([]string{"fixture-key"}, transports, time.Second)
	cfg := Config{Retry: RetryConfig{MaxAttempts: 1, TimeoutSeconds: 5}}
	cfg.Upstream.Zen = "https://zen.invalid"
	rt := &Runtime{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: zen, goNodes: &nodePool{}, catalog: NewCatalog(TierZen, map[string]string{"claude-fixture": "anthropic"}), goSubscription: &subscriptionState{}, ready: true}
	for _, max := range []int{0, 8192} {
		payload := map[string]any{"model": "opencode/claude-fixture", "input": "Reply OK", "reasoning": map[string]any{"effort": "high"}}
		if max > 0 {
			payload["max_output_tokens"] = max
		}
		w := httptest.NewRecorder()
		_, err := rt.Serve(t.Context(), provider.ServeRequest{Protocol: provider.ProtocolResponses, Writer: w, Payload: payload})
		if err != nil || posts != 1 || max == 0 && (w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"OK"`)) ||
			max > 0 && (w.Code != 400 || !strings.Contains(w.Body.String(), "max_output_tokens")) {
			t.Fatalf("limit=%d status=%d posts=%d body=%s err=%v", max, w.Code, posts, w.Body, err)
		}
	}
}

type disconnectedCodexWriter struct{ *httptest.ResponseRecorder }

func (disconnectedCodexWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestCodexReasoningHeaderTracksDeliveredTurns(t *testing.T) {
	transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transports.items[0].checking.Store(true)
	var body, contentType string
	transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	zen, _ := newNodePool([]string{"fixture-key"}, transports, time.Second)
	cfg := Config{Retry: RetryConfig{MaxAttempts: 1, TimeoutSeconds: 3}}
	cfg.Upstream.Zen = "https://zen.invalid"
	catalog := NewCatalog(TierZen, map[string]string{"fixture": "responses"})
	catalog.zen["fixture"] = true
	rt := &Runtime{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: zen, goNodes: &nodePool{}, anonymous: newAnonymousPool(false, transports, time.Second), catalog: catalog, goSubscription: &subscriptionState{}, ready: true}
	for _, tc := range []struct {
		thread, key, reply string
		stream, want       bool
	}{
		{"a", "one", "all_turns", false, false},
		{"b", "one", "", false, false},
		{"a", "two", "", false, false},
		{"a", "one", "", true, true},
		{"a", "one", "current_turn", true, true},
		{"a", "one", "all_turns", true, false},
		{"a", "one", "default", false, true},
		{"a", "one", "collapse", false, false},
		{"a", "one", "translate", false, false},
		{"a", "one", "", false, false},
		{"failed", "one", "disconnect", true, false},
		{"failed", "one", "", false, false},
		{"", "one", "all_turns", false, false},
		{"", "one", "", false, false},
	} {
		contentType = "application/json"
		catalog.protocols["fixture"] = protocol.Responses
		response := map[string]any{"id": "resp_test", "status": "completed", "object": "response", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "ok"}}}}, "usage": map[string]int{"input_tokens": 3, "output_tokens": 1}}
		if tc.reply != "" {
			response["reasoning"] = map[string]any{"context": tc.reply}
		}
		if tc.reply == "default" {
			response["reasoning"] = map[string]any{}
		}
		if tc.reply == "collapse" || tc.reply == "disconnect" {
			response["reasoning"] = map[string]any{"context": "all_turns"}
		}
		data, _ := json.Marshal(response)
		body = string(data)
		if tc.stream || tc.reply == "collapse" {
			contentType = "text/event-stream"
			body = "data: {\"type\":\"response.completed\",\"response\":" + body + "}\n\n"
		}
		if tc.reply == "translate" {
			catalog.protocols["fixture"] = protocol.Chat
			body = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		}
		w := httptest.NewRecorder()
		var writer http.ResponseWriter = w
		if tc.reply == "disconnect" {
			writer = disconnectedCodexWriter{w}
		}
		report, err := rt.Serve(t.Context(), provider.ServeRequest{Protocol: provider.ProtocolResponses, Headers: http.Header{"Thread-Id": {tc.thread}, "User-Agent": {"codex_cli_rs/1"}, "Authorization": {"Bearer " + tc.key}}, Writer: writer, Payload: map[string]any{"model": "opencode/fixture", "input": "hello", "stream": tc.stream}})
		if tc.reply == "disconnect" {
			if report.Status == "ok" {
				t.Fatal("failed write reported as success")
			}
			continue
		}
		if err != nil || report.Status != "ok" || w.Code != 200 || (w.Result().Header.Get("X-Reasoning-Included") == "true") != tc.want {
			t.Fatalf("%+v: err=%v report=%+v headers=%v body=%s", tc, err, report, w.Result().Header, w.Body)
		}
	}
}

func TestNonStreamingOpenCodeDetectsMislabelledJSON(t *testing.T) {
	const reply = `{"id":"chat_fixture","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`
	const stream = "data: " + `{"id":"chat_fixture","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name, body, contentType string
		anonymous, wantsStream  bool
		status                  int
	}{
		{"key-json", "\n \t" + reply, "text/event-stream", false, false, 200},
		{"anonymous-json", reply, "text/event-stream; charset=utf-8", true, false, 200},
		{"anonymous-sse", stream, "text/event-stream", true, false, 200},
		{"untyped-anonymous-sse", stream, "", true, false, 200},
		{"client-stream", stream, "text/event-stream", false, true, 200},
		{"client-stream-rejects-json", reply, "text/event-stream", false, true, 502},
		{"truncated-json", "{", "text/event-stream", false, false, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			transports.items[0].checking.Store(true)
			calls := 0
			transports.items[0].client = &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				var input map[string]any
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || jsonutil.BoolAt(input, "stream") != (tc.anonymous || tc.wantsStream) {
					t.Fatalf("unexpected stream flag or request error: %v", err)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
			})}
			keys := []string{"fixture-key"}
			if tc.anonymous {
				keys = nil
			}
			zen, _ := newNodePool(keys, transports, time.Second)
			cfg := Config{Anonymous: tc.anonymous, Retry: RetryConfig{MaxAttempts: 1, TimeoutSeconds: 3}}
			cfg.Upstream.Zen, cfg.Upstream.Anonymous = "https://zen.invalid", "https://zen.invalid"
			model := "fixture"
			if tc.anonymous {
				model = "fixture-free"
			}
			catalog := NewCatalog(TierZen, map[string]string{model: "chat"})
			catalog.zen[model] = true
			rt := &Runtime{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: zen, goNodes: &nodePool{}, anonymous: newAnonymousPool(tc.anonymous, transports, time.Second), catalog: catalog, goSubscription: &subscriptionState{}, ready: true}
			w := httptest.NewRecorder()
			request := map[string]any{"model": "opencode/" + model, "stream": tc.wantsStream, "messages": []any{map[string]any{"role": "user", "content": "Reply OK"}}}
			report, err := rt.Serve(t.Context(), provider.ServeRequest{Protocol: provider.ProtocolChat, Writer: w, Payload: request})
			if err != nil || calls != 1 || w.Code != tc.status {
				t.Fatalf("status=%d calls=%d error=%v body=%s report=%+v", w.Code, calls, err, w.Body, report)
			}
			if tc.status == 200 && (!strings.Contains(w.Body.String(), `"content":"OK"`) || report.InputTokens != 3 || report.OutputTokens != 1) {
				t.Fatalf("lost content or usage: %s %+v", w.Body, report)
			}
			if tc.status == 200 && !tc.wantsStream && w.Header().Get("Content-Type") != "application/json" {
				t.Fatal(w.Header().Get("Content-Type"))
			}
		})
	}
}

func TestOpenCodeGzipPreservesReplayAndOnlyUsesOfficialInference(t *testing.T) {
	body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"` + strings.Repeat("a JSON conversation with repeated keys and message bodies ", 600) + `"}]}`)
	for _, endpoint := range []string{"https://opencode.ai/inference", "https://opencode.ai/zen/go", "https://opencode.ai/inference/go/openai"} {
		req, err := newUpstreamRequest(t.Context(), endpoint, protocol.Chat, body, RequestIDs{}, "test")
		if err != nil {
			t.Fatal(err)
		}
		wire := gzipInferenceRequest(req)
		if wire == req || wire.Header.Get("Content-Encoding") != "gzip" || wire.ContentLength >= int64(len(body))*9/10 || req.Header.Get("Content-Encoding") != "" {
			t.Fatal("request was not compressed without mutating the source")
		}
		check := func(rc io.ReadCloser) {
			t.Helper()
			defer rc.Close()
			decoded, err := gzip.NewReader(rc)
			if err != nil {
				t.Fatal(err)
			}
			defer decoded.Close()
			data, err := io.ReadAll(decoded)
			if err != nil || string(data) != string(body) {
				t.Fatal("changed request bytes", err)
			}
		}
		check(wire.Body)
		replay, _ := wire.GetBody()
		check(replay)
	}
	req, _ := newUpstreamRequest(t.Context(), "https://example.test/inference", protocol.Chat, body, RequestIDs{}, "test")
	if gzipInferenceRequest(req) != req {
		t.Fatal("custom endpoint was compressed")
	}
	req, _ = newUpstreamRequest(t.Context(), "https://opencode.ai/zen", protocol.Chat, body, RequestIDs{}, "test")
	req.Header.Set("Content-Digest", "fixture")
	if gzipInferenceRequest(req) != req {
		t.Fatal("integrity-protected body was compressed")
	}
	req, _ = newUpstreamRequest(t.Context(), "https://opencode.ai/zen", protocol.Chat, []byte("{}"), RequestIDs{}, "test")
	if gzipInferenceRequest(req) != req {
		t.Fatal("small request was compressed")
	}
}

func TestDeterministicRejectionPreservesBody(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{413, "payload too large", true},
		{400, `{"error":{"code":"context_length_exceeded"}}`, true},
		{422, `{"error":{"message":"Maximum context length exceeded"}}`, true},
		{400, `{"error":{"type":"invalid_request_error","message":"model unavailable"}}`, false},
		{400, `{"error":{"message":"unsupported tool"}}`, false},
		{403, `{"error":{"code":"context_length_exceeded"}}`, false},
		{429, `{"error":{"message":"prompt is too long"}}`, false},
		{400, `{"error":{"message":"other","param":"prompt is too long"}}`, false},
		{400, strings.Repeat("x", 20000), false},
	} {
		resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}
		for i := 0; i < 2; i++ {
			if got := deterministicRequestRejection(resp); got != tc.want {
				t.Fatalf("status=%d want=%v got=%v", tc.status, tc.want, got)
			}
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != tc.body {
			t.Fatal("inspection changed the upstream error", err)
		}
	}
}

func TestPreserveExplicitContextRejection(t *testing.T) {
	for _, tc := range []struct {
		status    int
		raw, kind string
	}{
		{400, `{"error":{"code":"context_length_exceeded"}}`, "context_length_exceeded"},
		{422, `{"type":"context_length_exceeded"}`, "context_length_exceeded"},
		{413, `{"message":"context_length_exceeded"}`, "upstream_error"},
		{403, `{"error":{"type":"context_length_exceeded"}}`, "upstream_error"},
	} {
		w := httptest.NewRecorder()
		copyErrorResponse(w, protocol.Chat, protocol.Chat, &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.raw))}, "")
		var body map[string]any
		if w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &body) != nil || jsonutil.StringAt(body, "error", "type") != tc.kind {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func BenchmarkResponseRejection(b *testing.B) {
	raw := `{"error":{"message":"` + strings.Repeat("a", 8192) + `"}}`
	client := &http.Client{Transport: fallbackTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(raw)), Header: make(http.Header)}, nil
	})}
	req, _ := http.NewRequestWithContext(b.Context(), "POST", "https://fixture.invalid", strings.NewReader("{}"))
	b.ReportAllocs()
	for b.Loop() {
		resp, err := doCompatibleInferenceAttempt(client, req, protocol.Responses, 0)
		if err != nil {
			b.Fatal(err)
		}
		_ = deterministicRequestRejection(resp)
		resp.Body.Close()
	}
}

func TestBufferedRejectionPreservesUsageAndRetryHint(t *testing.T) {
	const raw = `{"error":{"code":"context_length_exceeded","message":"input too long"},"usage":{"prompt_tokens":17,"completion_tokens":0}}`
	resp := bufferedErrorResponse(&http.Response{StatusCode: 400, Header: http.Header{"Retry-After": {"8"}}, Body: io.NopCloser(strings.NewReader(raw))})
	if !deterministicRequestRejection(resp) {
		t.Fatal("lost rejection")
	}
	w := httptest.NewRecorder()
	report := copyErrorResponse(w, protocol.Anthropic, protocol.Chat, resp, "")
	if !report.NoRouteReplay || report.InputTokens != 17 || report.Error != "input too long" || w.Header().Get("Retry-After") != "8" {
		t.Fatal(report, w.Header())
	}
}

func TestRequestRejectionStopsAnonymousExitsAndKeyFallback(t *testing.T) {
	for _, anonymous := range []bool{true, false} {
		cfg := Config{Retry: RetryConfig{MaxAttempts: 2}}
		cfg.Upstream.Anonymous = "https://anonymous.invalid"
		cfg.Upstream.Zen = "https://paid.invalid"
		transports, err := newTransportPool([]string{"direct"}, PerformanceConfig{}, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		const rejection = `{"error":{"code":"context_length_exceeded","message":"shorten input"}}`
		client := &http.Client{Transport: fallbackTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(rejection)), Request: r}, nil
		})}
		transports.items[0].checking.Store(true)
		transports.items[0].client = client
		second := &proxyTransport{index: 1, name: "synthetic-second-exit", client: client}
		second.healthy.Store(true)
		second.checking.Store(true)
		transports.items = append(transports.items, second)
		keys, _ := newNodePool([]string{"synthetic-one", "synthetic-two"}, transports, time.Second)
		rt := &Runtime{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), transports: transports, zenNodes: keys, goNodes: &nodePool{}, anonymous: newAnonymousPool(true, transports, time.Second), catalog: NewCatalog(TierZen, nil)}
		route := Route{ID: "probe", Tier: TierZen, Protocol: protocol.Chat, Anonymous: anonymous, KeyTiers: []Tier{TierZen, TierGo}}
		resp, _, attempts, err := rt.doUpstreamTiers(context.Background(), route, fixtureRouteBodies(map[Tier][]byte{TierZen: []byte(`{"model":"probe","messages":[]}`)}), RequestIDs{Session: "probe"}, 0)
		if err != nil || resp == nil {
			t.Fatal("missing original rejection", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if calls != 1 || attempts != 1 || resp.StatusCode != 400 || string(body) != rejection {
			t.Fatalf("anonymous=%v calls=%d attempts=%d status=%d body=%s", anonymous, calls, attempts, resp.StatusCode, body)
		}
		for _, node := range rt.anonymous.nodes {
			if node.failures.Load() != 0 || node.cooldownUntil.Load() != 0 {
				t.Fatal("request error penalized a healthy exit")
			}
		}
	}
}
