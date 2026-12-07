package oauth

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type pollTransport func(*http.Request) (*http.Response, error)

func (f pollTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLoginPollDistinguishesPendingAndUnanswered(t *testing.T) {
	type answer struct {
		status int
		body   string
	}
	answers := []answer{
		{200, `{"code":0,"data":{"authUrl":"https://example.test/authorize","state":"trial"}}`},
		{},
		{},
		{200, `{"code":"11217"}`},
		{429, "retry"},
		{408, ""},
		{200, `{"accessToken":"fixture"}`},
		{200, `{"code":12151}`},
		{200, `{"accessToken":"fixture"}`},
		{},
		{200, `{"accessToken":"fixture"}`},
		{},
		{200, `{"accessToken":"fixture"}`},
		{},
	}
	calls := 0
	previous := httpClient
	httpClient = &http.Client{Transport: pollTransport(func(req *http.Request) (*http.Response, error) {
		if calls >= len(answers) {
			t.Fatal("sent another poll for a finished task")
		}
		next := answers[calls]
		calls++
		if strings.HasSuffix(req.URL.Path, "/account") && req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("account poll lost its authorization")
		}
		if next.status == 0 {
			return nil, errors.New("network failure")
		}
		return &http.Response{StatusCode: next.status, Body: io.NopCloser(strings.NewReader(next.body))}, nil
	})}
	t.Cleanup(func() {
		httpClient = previous
		logins.Lock()
		delete(logins.polls, loginKey{"cn", "trial"})
		logins.Unlock()
	})
	if _, err := Begin("cn"); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"应答", "应答", "浏览器", "限流", "超时", "确认账号", "应答", "应答"} {
		result, err := Poll("trial", "cn")
		if err != nil || result["status"] != "pending" || !strings.Contains(str(result["message"]), reason) {
			t.Fatalf("want %s, got %v %v", reason, result, err)
		}
	}
	if _, err := Poll("trial", "cn"); err == nil || !strings.Contains(err.Error(), "连续 3 次") {
		t.Fatalf("expected terminal network error, got %v", err)
	}
	if result, err := Poll("trial", "cn"); err != nil || result["status"] != "expired" || calls != len(answers) {
		t.Fatalf("terminal login resumed: %v %v", result, err)
	}
}

func TestLoginPollKeepsRealDenialsTerminal(t *testing.T) {
	for _, reply := range []struct {
		code int
		body string
	}{
		{401, `{"code":11217,"message":"private upstream answer"}`},
		{200, `{"code":"403","message":"private upstream answer"}`},
		{503, `{"message":"private upstream answer"}`},
	} {
		t.Run(http.StatusText(reply.code), func(t *testing.T) {
			previous := httpClient
			t.Cleanup(func() { httpClient = previous })
			httpClient = &http.Client{Transport: pollTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: reply.code, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
			})}
			if result, err := Poll("prior-state", "cn"); err == nil || result != nil || strings.Contains(err.Error(), "private upstream answer") {
				t.Fatalf("denial was masked or leaked upstream text: %v %v", result, err)
			}
		})
	}
}
