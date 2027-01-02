package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMessagesErrorEnvelope(t *testing.T) {
	for status, want := range map[int]string{400: "invalid_request_error", 401: "authentication_error", 403: "permission_error", 404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error", 502: "api_error", 503: "overloaded_error"} {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions"} {
			w := httptest.NewRecorder()
			messagesErrors(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
				out.Header().Set("Retry-After", "9")
				out.WriteHeader(status)
				out.Write([]byte(`{"error":{"type":"original",`))
				out.Write([]byte(`"message":"test","code":12153}}`))
			})).ServeHTTP(w, httptest.NewRequest("POST", path, nil))
			var doc struct {
				Type  string
				Error struct {
					Code          int
					Type, Message string
				}
			}
			if json.Unmarshal(w.Body.Bytes(), &doc) != nil || w.Code != status || w.Header().Get("Retry-After") != "9" || doc.Error.Code != 12153 || doc.Error.Message != "test" {
				t.Fatal(w)
			}
			if path == "/v1/chat/completions" {
				if doc.Type != "" || doc.Error.Type != "original" {
					t.Fatal(doc)
				}
			} else if doc.Type != "error" || doc.Error.Type != want {
				t.Fatal(doc)
			}
		}
	}
	w := httptest.NewRecorder()
	messagesErrors(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
		out.WriteHeader(200)
		out.Write([]byte("data: hi\n\n"))
		out.(http.Flusher).Flush()
		if !w.Flushed || !strings.Contains(w.Body.String(), "hi") {
			t.Fatal("SSE buffered")
		}
	})).ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", nil))
}
func TestConversationHeldFallback(t *testing.T) {
	w := routeWriter{status: 451}
	w.errorBody.WriteString(`{"error":{"type":"invalid_request_error","code":"conversation_held"}}`)
	if !w.canTryNext("workbuddy/test") || w.canTryNext("trae/test") {
		t.Fatal("unexpected fallback")
	}
	w.errorBody.Reset()
	w.errorBody.WriteString(`{"error":{"type":"invalid_request_error","code":"content_filter"}}`)
	if w.canTryNext("workbuddy/test") {
		t.Fatal("replayed unrelated refusal")
	}
}

func TestMessagesGatewayError(t *testing.T) {
	o, _ := newDNSFailoverOrch(t, &failingUpstream{})
	server := NewServer(o).Handler()
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		r.Host = "localhost"
		server.ServeHTTP(w, r)
		var doc struct {
			Type  string
			Error struct{ Type string }
		}
		if json.Unmarshal(w.Body.Bytes(), &doc) != nil || w.Code != 401 || doc.Type != "error" || doc.Error.Type != "authentication_error" {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
}
