package runtime

import (
	"context"
	"strconv"
	"testing"
	"time"
	"work2api/internal/core/provider"
)

func TestConversationHold(t *testing.T) {
	var h conversationHolds
	now := time.Now()
	scope := func(app int64, k string) string {
		ctx := context.WithValue(t.Context(), RequestSessionIdentityKey{}, RequestSessionIdentity{Key: k})
		return holdScope(provider.WithInvocation(ctx, provider.Invocation{Caller: provider.Caller{AppID: app}}))
	}
	key := scope(1, "sid:one")
	if key == "" || key == scope(2, "sid:one") || key == scope(1, "sid:two") || scope(1, "fb:test") != "" || scope(1, "pck:test") != "" {
		t.Fatal("unexpected hold scope")
	}
	if h.check(key, "a", now) != nil || h.check(key, "a", now.Add(time.Minute)) != nil || h.check(key, "b", now.Add(holdWindow)) != nil {
		t.Fatal("stale or duplicate refusal")
	}
	now = now.Add(holdWindow)
	if e := h.check(key, "c", now); e == nil || e.Status != 451 || e.RetryAfter != 600 {
		t.Fatal(e)
	}
	if h.check(key+"other", "", now) != nil || h.check(key, "", now.Add(9*time.Minute)).RetryAfter != 60 || h.check(key, "", now.Add(holdWindow)) != nil {
		t.Fatal("hold leaked or extended")
	}
	for i := range 300 {
		h.check(strconv.Itoa(i), "a", now)
	}
	if len(h.entries) != 256 {
		t.Fatal(len(h.entries))
	}
}
