package app

import "testing"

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
