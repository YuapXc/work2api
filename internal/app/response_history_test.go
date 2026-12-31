package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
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

func (c *responseHistoryCache) put(key responseHistoryKey, parent *responseHistoryEntry, items []json.RawMessage, origins ...responseHistoryOrigin) bool {
	mark, _ := c.inputMarks(key.scope, parent, items)
	var origin responseHistoryOrigin
	if len(origins) > 0 {
		origin = origins[0]
	}
	return c.putTurn(key, parent, mark, items, nil, origin)
}

func (c *responseHistoryCache) testShare(scope string, items []json.RawMessage) (*responseHistoryEntry, int) {
	_, marks := c.inputMarks(scope, nil, items)
	return c.shareInput(scope, items, marks)
}

func TestResponseHistoryInterleavedReposts(t *testing.T) {
	const sessions, rounds = 12, 6
	s := historyTestServer(t)
	c := s.responseHistory
	var inputs [sessions][]any
	var first [sessions]*responseHistorySegment
	for turn := 0; turn < rounds; turn++ {
		for i := range sessions {
			msg := fmt.Sprintf("session-%d/turn-%d", i, turn)
			if turn == 0 {
				msg += strings.Repeat("x", 32<<10)
			}
			inputs[i] = append(inputs[i], map[string]any{"role": "user", "content": msg})
			w, finish := historyTestPrepare(t, s, "key", map[string]any{"input": inputs[i]})
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"r_%d_%d","status":"completed","output":[{"type":"message","role":"assistant","content":"ok"}]}`, i, turn)
			finish()
			// A client re-encodes replies with keys in a different order.
			inputs[i] = append(inputs[i], map[string]any{"type": "message", "role": "assistant", "content": "ok"})
			e := c.order.Front().Value.(*responseHistoryEntry)
			if turn == 0 {
				first[i] = e.segments[0]
			}
			if e.segments[0] != first[i] || e.itemCount != len(inputs[i]) || c.prefixes[e.asked] != e {
				t.Fatalf("lost prefix for session %d turn %d", i, turn)
			}
			if turn > 0 && !bytes.HasPrefix(e.segments[len(e.segments)-2].items[0], []byte(`{"content":"ok"`)) {
				t.Fatal("re-encoded item incorrectly replaced by cached output")
			}
		}
	}
	if c.used > sessions*(64<<10) {
		t.Fatalf("duplicated long inputs: %d", c.used)
	}
	for i := range sessions {
		payload := map[string]any{"previous_response_id": fmt.Sprintf("r_%d_%d", i, rounds-1), "input": "end", "store": false}
		_, finish := historyTestPrepare(t, s, "key", payload)
		finish()
		got, _ := json.Marshal(payload["input"].([]any)[:rounds*2])
		want, _ := json.Marshal(inputs[i])
		if !bytes.Equal(got, want) {
			t.Fatalf("crossed or mutated session %d", i)
		}
	}
	if len(c.prefixes) != sessions*rounds {
		t.Fatal("store=false indexed", len(c.prefixes))
	}
}

func TestResponseHistoryIndexIsOnlyAHint(t *testing.T) {
	c := historyTestServer(t).responseHistory
	k := responseHistoryKey{"a", "one"}
	first := []json.RawMessage{json.RawMessage(`{"content":"first"}`)}
	other := []json.RawMessage{json.RawMessage(`{"content":"other"}`)}
	if !c.put(k, nil, first) {
		t.Fatal("put")
	}
	old := c.items[k].Value.(*responseHistoryEntry)
	// Force collisions within a scope and between scopes.
	for _, tc := range []struct {
		scope string
		items []json.RawMessage
	}{{"a", other}, {"b", first}} {
		if lease, n := c.shareInput(tc.scope, tc.items, []uint64{old.asked}); lease != nil || n != 0 {
			t.Fatal("shared a hash collision")
		}
	}
	newKey := responseHistoryKey{"a", "two"}
	if !c.put(newKey, nil, first) {
		t.Fatal("second put")
	}
	c.mu.Lock()
	c.drop(c.items[k])
	c.mu.Unlock()
	if c.prefixes[old.asked] != c.items[newKey].Value.(*responseHistoryEntry) {
		t.Fatal("older expiry dropped new index")
	}
	c.now = func() time.Time { return old.created.Add(c.ttl + time.Minute) }
	if lease, _ := c.testShare("a", first); lease != nil {
		t.Fatal("expired hit")
	}
	c.timer.Stop()
	c.expire()
	if len(c.prefixes) != 0 || c.used != 0 {
		t.Fatal("expired index retained")
	}
}

func TestResponseHistoryConcurrentIndexedEviction(t *testing.T) {
	c := historyTestServer(t).responseHistory
	c.limit = 64 << 10
	items := []json.RawMessage{json.RawMessage(`{"content":"shared"}`)}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for turn := range 40 {
				parent, n := c.testShare("a", items)
				c.put(responseHistoryKey{"a", fmt.Sprint(i, "/", turn)}, parent, items[n:])
				c.release(parent)
			}
		}()
	}
	wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used > c.limit || len(c.prefixes) != 1 {
		t.Fatal("invalid budget or index", c.used, len(c.prefixes))
	}
	for c.order.Len() > 0 {
		c.drop(c.order.Back())
	}
	if len(c.prefixes) != 0 || c.used != 0 {
		t.Fatal("leaked index or lease", c.used)
	}
}

func TestResponseHistorySizeEstimateKeepsExistingBoundaries(t *testing.T) {
	for _, content := range []string{strings.Repeat("a", 8192), strings.Repeat("<&\"\\\n\u2028中", 128)} {
		value := []any{map[string]any{"role": "user", "content": content}}
		budget := int64(1 << 20)
		if !historyFitsEstimate(value, &budget, 0, responseHistoryStringSize) {
			t.Fatal("reference estimate")
		}
		// For an array containing a single string, the existing restore
		// guard charges the string plus two brackets and one separator.
		wire := responseHistoryStringSize(content) + 3
		if !responseHistoryWithinLimits([]any{content}, wire, 1, 1) || responseHistoryWithinLimits([]any{content}, wire-1, 1, 1) ||
			responseHistoryWithinLimits([]any{content, content}, wire*2, 1, 1) {
			t.Fatal("restore byte or item boundary changed")
		}
		threshold := (1 << 20) - budget
		for _, limit := range []int64{threshold - 1, threshold, threshold + 1, 1 << 20} {
			if responseHistoryFits(value, limit) != (limit >= threshold) {
				t.Fatal("budget boundary changed", limit, threshold)
			}
		}
	}
}
