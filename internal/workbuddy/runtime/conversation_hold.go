package runtime

import (
	"context"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/provider"
)

const holdWindow = 10 * time.Minute

type conversationLoss struct {
	first string
	at    time.Time
	held  bool
}
type conversationHolds struct {
	mu      sync.Mutex
	entries map[string]conversationLoss
}

// Keep the pause across model changes, but never infer it from a prompt,
// cache key, or user label. Only an explicit session identifies a conversation.
func holdScope(ctx context.Context) string {
	id, _ := ctx.Value(RequestSessionIdentityKey{}).(RequestSessionIdentity)
	call := provider.CurrentInvocation(ctx)
	if len(id.Key) <= 4 || !strings.HasPrefix(id.Key, "sid:") || call.Diagnostic || call.Caller.TestAccount != "" {
		return ""
	}
	return ScopedSessionKey(&call.Caller, id.Scope, id.Key)
}

// Like WorkBuddy 0.2.105, only distinct, newly ended sign-ins count.
// Reads and repeated failures of the same identity never extend the pause.
func (h *conversationHolds) check(key, ended string, now time.Time) *apiError {
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.entries[key]
	if now.Sub(v.at) >= holdWindow {
		delete(h.entries, key)
		v = conversationLoss{}
	}
	if !v.held && ended != "" && ended != v.first {
		if h.entries == nil {
			h.entries = make(map[string]conversationLoss)
		}
		if v.first == "" && len(h.entries) >= 256 {
			var oldest string
			var at time.Time
			for k, item := range h.entries {
				if at.IsZero() || item.at.Before(at) {
					oldest, at = k, item.at
				}
			}
			delete(h.entries, oldest)
		}
		v = conversationLoss{first: ended, at: now, held: v.first != ""}
		h.entries[key] = v
	}
	if !v.held {
		return nil
	}
	e := provider.NewAPIError(451, "当前会话已连续失去两个 WorkBuddy 账号的登录状态，已暂停该区域的继续调用。请稍后重试或新建会话。", "invalid_request_error")
	e.Body["error"].(map[string]any)["code"] = "conversation_held"
	e.RetryAfter = int((v.at.Add(holdWindow).Sub(now) + time.Second - 1) / time.Second)
	return e
}
