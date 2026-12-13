package protocol

import (
	"net/http"

	"work2api/internal/httpx"
)

func toolLoopEvent() bridgeStreamEvent {
	return bridgeStreamEvent{Kind: "error", ErrorType: "reply_loop", ErrorCode: "reply_loop", ErrorStatus: 502, Error: ErrToolArgumentsLoop.Error()}
}

func ToolLoopDetail() map[string]any {
	return map[string]any{"type": "reply_loop", "code": "reply_loop", "message": ErrToolArgumentsLoop.Error()}
}

func WriteError(w http.ResponseWriter, protocol Protocol, status int, message, kind, requestID string) {
	w.Header().Set("Content-Type", "application/json")
	if requestID != "" {
		w.Header().Set("x-request-id", requestID)
	}
	if kind == "reply_loop" {
		body := map[string]any{"error": ToolLoopDetail()}
		if protocol == Anthropic {
			body["type"] = "error"
		}
		httpx.WriteJSONStatus(w, status, body)
		return
	}
	if protocol == Anthropic {
		httpx.WriteJSONStatus(w, status, map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": message}})
		return
	}
	httpx.WriteJSONStatus(w, status, map[string]any{"error": map[string]any{"message": message, "type": kind, "param": nil, "code": nil}})
}
