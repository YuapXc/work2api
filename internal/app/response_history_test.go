package app

import (
	"encoding/json"
	"testing"
	"time"
)

func TestResponseHistoryOversizedPutDropsPreviousID(t *testing.T) {
	cache := newResponseHistoryCache(1024, time.Hour)
	key := responseHistoryKey{scope: "scope", id: "reused"}
	small, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": "old"})
	if !cache.put(key, nil, []json.RawMessage{small}) {
		t.Fatal("small history was not stored")
	}
	large, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": makeString(4096)})
	if cache.put(key, nil, []json.RawMessage{large}) {
		t.Fatal("oversized history unexpectedly stored")
	}
	if got := cache.acquire(key); got != nil {
		cache.release(got)
		t.Fatal("oversized replacement retained stale previous_response_id")
	}
}

func makeString(n int) string {
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = 'x'
	}
	return string(buf)
}
