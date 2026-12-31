package app

import (
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"work2api/internal/benchmarks"
	"work2api/internal/store"
	"work2api/internal/workbuddy/models"
	"work2api/internal/workbuddy/upstream"
)

func defaultsFixture(t *testing.T) (*Server, *failingUpstream) {
	t.Helper()
	up := &failingUpstream{}
	o, _ := newDNSFailoverOrch(t, up)
	o.cfg.DataDir = t.TempDir()
	o.bench = benchmarks.New(o.db)
	o.wb.Catalog = models.NewWithCatalogClient(o.wb.Pool, o.db, &http.Client{Transport: mediaAppTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Request: r, Body: io.NopCloser(strings.NewReader(`{"data":{"models":[{"id":"space-bunny","name":"Space Bunny","maxInputTokens":600000,"supportsReasoning":true,"reasoning":{"supportedEfforts":["low","high"]}}],"agents":[{"name":"cli","models":["space-bunny"]}]}}`))}, nil
	})})
	o.wb.Catalog.Refresh()
	if _, err := o.db.CreateApp("route-caller", o.hashKey("fixture-key"), "", "", "", "", 0); err != nil {
		t.Fatal(err)
	}
	return NewServer(o), up
}

func TestUsageMetadataLimitsAtGateway(t *testing.T) {
	s, up := defaultsFixture(t)
	up.lines = []string{`data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`, "data: [DONE]"}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://127.0.0.1/v1/chat/completions", strings.NewReader(`{"model":"space-bunny","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"`+strings.Repeat("高", 22000)+`"}`))
	req.RemoteAddr = "127.0.0.1:45678"
	req.Header.Set("Authorization", "Bearer fixture-key")
	s.Handler().ServeHTTP(w, req)
	rows, err := s.o.db.UsageRecent(1, "", "", nil, "", true, 0, "")
	if w.Code != 200 || up.calls != 1 || err != nil || len(rows) != 1 {
		t.Fatal(w.Code, up.calls, err)
	}
	if effort, _ := rows[0]["reasoning_effort"].(string); effort != strings.Repeat("高", 169)+"…" {
		t.Fatal(len(effort))
	}
}

func TestModelDefaultsScopeAndWindow(t *testing.T) {
	s, up := defaultsFixture(t)
	h := s.Handler()
	for _, path := range []string{"/admin/models", "/admin/models/benchmarks", "/admin/providers"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "http://127.0.0.1"+path, nil)
		req.RemoteAddr = "127.0.0.1:45678"
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(path, w.Code)
		}
	}
	save := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.adminModelDefaults(w, httptest.NewRequest("POST", "/admin/models/defaults", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	save(`{"model":"trae/space-bunny","effort":"low"}`, 400)
	save(`{"model":"workbuddy/space-bunny","window":1000000}`, 400)
	save(`{"model":"workbuddy/space-bunny","window":true}`, 400)
	save(`{"model":"workbuddy/space-bunny","effort":"max"}`, 400)
	save(`{"model":"workbuddy/space-bunny","effort":"low","window":300000}`, 200)
	save(`{"model":"workbuddy/space-bunny","effort":null}`, 200)
	settings, err := s.o.db.GetSettings()
	if err != nil || settings["workbuddy_model_defaults"] != `{"space-bunny":{"window":300000}}` {
		t.Fatal(err, settings["workbuddy_model_defaults"])
	}
	second := &routeProtocolProbe{registryProbe: registryProbe{name: "second", prefix: "second/"}}
	if err := s.o.runtimes.Register(second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.db.SaveModelRoute(store.ModelRoute{Model: "my-route", Name: "Mine", Enabled: true, Members: []string{"workbuddy/space-bunny", "second/model"}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model string
		want  int
	}{{"space-bunny", 400}, {"my-route", 200}} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+tc.model+`","messages":[{"role":"user","content":"`+strings.Repeat("x", 800000)+`"}]}`))
		req.Header.Set("Authorization", "Bearer fixture-key")
		s.handleChat(w, req)
		if w.Code != tc.want || up.calls != 0 || tc.want == 400 && !strings.Contains(w.Body.String(), "context_length_exceeded") {
			t.Fatal(tc, w.Code, up.calls, w.Body.String()[:min(w.Body.Len(), 256)])
		}
	}
	if second.calls != 1 {
		t.Fatal(second.calls)
	}
	save(`{"model":"workbuddy/space-bunny","window":null}`, 200)
	settings, err = s.o.db.GetSettings()
	if err != nil || settings["workbuddy_model_defaults"] != "{}" {
		t.Fatal(err, settings["workbuddy_model_defaults"])
	}
}

type defaultRequestProbe struct{ body map[string]any }

func (p *defaultRequestProbe) StreamUpstream(_ context.Context, _ map[string]string, b map[string]any, _ string, yield upstream.LineFunc) error {
	p.body = b
	return yield(`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
}
func TestExplicitModelControlsWin(t *testing.T) {
	s, _ := defaultsFixture(t)
	probe := &defaultRequestProbe{}
	s.o.wb.UpstreamClient = probe
	w := httptest.NewRecorder()
	s.adminModelDefaults(w, httptest.NewRequest("POST", "/admin/models/defaults", strings.NewReader(`{"model":"workbuddy/space-bunny","effort":"low","window":300000}`)))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	for _, tc := range []struct {
		path, fields string
		want         string
	}{
		{"chat/completions", `"messages":[{"role":"user","content":"hi"}]`, "low"},
		{"responses", `"input":"hi","reasoning":{"effort":"high"}`, "high"},
		{"messages", `"messages":[{"role":"user","content":"hi"}],"max_tokens":64,"output_config":{"effort":"high"}`, "high"},
		{"chat/completions", `"messages":[{"role":"user","content":"hi"}],"thinking":false`, ""},
		{"chat/completions", `"messages":[{"role":"user","content":"hi"}],"reasoning_effort":null`, ""},
		{"responses", `"input":"` + strings.Repeat("a", 800000) + `","context_length":600000`, "low"},
	} {
		probe.body = nil
		req := httptest.NewRequest("POST", "/v1/"+tc.path, strings.NewReader(`{"model":"space-bunny",`+tc.fields+`}`))
		req.Header.Set("Authorization", "Bearer fixture-key")
		w := httptest.NewRecorder()
		switch tc.path {
		case "messages":
			s.handleMessages(w, req)
		case "responses":
			s.handleResponses(w, req)
		default:
			s.handleChat(w, req)
		}
		effort, _ := probe.body["reasoning_effort"].(string)
		if probe.body == nil || effort != tc.want || probe.body["context_window"] != nil {
			t.Fatalf("%s status=%d effort=%q want=%q", tc.path, w.Code, effort, tc.want)
		}
	}
}

func TestModelNameBudget(t *testing.T) {
	s, up := defaultsFixture(t)
	up.lines = []string{`data: {"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`, "data: [DONE]"}
	send := func(path, kind, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:45000"
		req.Header.Set("Authorization", "Bearer fixture-key")
		req.Header.Set("Content-Type", kind)
		s.Handler().ServeHTTP(w, req)
		return w
	}
	valid := "space-bunny" + strings.Repeat(" ", 501)
	jsonBody := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"input":"hi"}`
	}
	if w := send("/v1/chat/completions", "application/json", jsonBody(valid)); w.Code != 200 || up.calls != 1 {
		t.Fatal(w.Code, w.Body, up.calls)
	}
	check := func(path string, w *httptest.ResponseRecorder) {
		if w.Code != 400 || !strings.Contains(w.Body.String(), "512") || w.Body.Len() > 200 || up.calls != 1 {
			t.Fatal(path, w.Code, w.Body.Len(), up.calls)
		}
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/systemone", "/v1/messages/count_tokens", "/v1/audio/speech", "/v1/images/generations", "/v1/videos"} {
		for _, name := range []string{valid + " ", strings.Repeat("界", 171), strings.Repeat("X", 200<<10)} {
			check(path, send(path, "application/json", jsonBody(name)))
		}
	}
	check("/v1/responses", send("/v1/responses", "application/json", `{"model":"`+valid+` ","previous_response_id":"missing","input":"hi"}`))
	for _, path := range []string{"/v1/audio/transcriptions", "/v1/images/edits"} {
		var b strings.Builder
		form := multipart.NewWriter(&b)
		if err := form.WriteField("model", strings.Repeat("界", 171)); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		check(path, send(path, form.FormDataContentType(), b.String()))
	}
	w := httptest.NewRecorder()
	s.adminModelTest(w, httptest.NewRequest("POST", "/admin/models/test", strings.NewReader(jsonBody(valid+" "))))
	check("admin", w)
}
