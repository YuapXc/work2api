package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
)

// Adapt only the final HTTP error. Routing and diagnostics still see the
// original channel status and codes. Successful streams are never buffered.
func messagesErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/messages/count_tokens" {
			next.ServeHTTP(w, r)
			return
		}
		out := &messagesWriter{ResponseWriter: w}
		next.ServeHTTP(out, r)
		out.finish()
	})
}

type messagesWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *messagesWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *messagesWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status >= 200 {
		w.status = status
	}
	if status < 400 {
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *messagesWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	if w.status < 400 {
		return w.ResponseWriter.Write(p)
	}
	const limit = 64 << 10
	if left := limit - w.body.Len(); left > 0 {
		w.body.Write(p[:min(left, len(p))])
	}
	return len(p), nil
}
func (w *messagesWriter) FlushError() error {
	if w.status >= 400 {
		return nil
	}
	if w.status == 0 {
		w.status = 200
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *messagesWriter) Flush() { _ = w.FlushError() }

func messagesErrorType(status int) string {
	switch status {
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 503, 529:
		return "overloaded_error"
	}
	if status >= 500 {
		return "api_error"
	}
	return "invalid_request_error"
}
func (w *messagesWriter) finish() {
	if w.status < 400 {
		return
	}
	var doc map[string]any
	decoder := json.NewDecoder(&w.body)
	decoder.UseNumber()
	if decoder.Decode(&doc) != nil || doc == nil {
		doc = map[string]any{}
	}
	detail, _ := doc["error"].(map[string]any)
	if detail == nil {
		detail = map[string]any{}
		doc["error"] = detail
	}
	if msg, _ := detail["message"].(string); msg == "" {
		detail["message"] = "请求失败（HTTP " + strconv.Itoa(w.status) + "）"
	}
	kind, _ := detail["type"].(string)
	switch kind {
	case "invalid_request_error", "authentication_error", "permission_error", "not_found_error", "request_too_large", "rate_limit_error", "api_error", "overloaded_error":
	default:
		if kind != "" && detail["code"] == nil {
			detail["code"] = kind
		}
		detail["type"] = messagesErrorType(w.status)
	}
	doc["type"] = "error"
	if id := w.Header().Get("X-Request-Id"); id != "" && doc["request_id"] == nil {
		doc["request_id"] = id
	}
	w.Header().Del("Content-Length")
	w.Header().Del("Content-Encoding")
	writeJSON(w.ResponseWriter, w.status, doc)
}
