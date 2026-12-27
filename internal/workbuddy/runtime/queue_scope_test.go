package runtime

import (
	"testing"
	"time"
)

func TestQueueScope(t *testing.T) {
	for _, raw := range []string{`{"error":{"message":"queue.waiting.title"}}`, `{"message":"queue.waiting.title"}`, "queue.waiting.title"} {
		b := []byte(raw)
		k := ClassifyUpstream(429, b, nil)
		a := ActionFor(k, b, nil, float64(time.Now().Unix()))
		if k != ErrModelQueue || a.Rotate || a.Cooldown > 0 || !a.FailFast {
			t.Fatal(k, a)
		}
	}
	if ClassifyUpstream(429, []byte(`{"message":"busy queue.waiting.title"}`), nil) != ErrSoftRate || ClassifyUpstream(429, []byte(`{"code":6004,"message":"queue.waiting.title"}`), nil) != ErrModelRate {
		t.Fatal("non-queue limit misclassified")
	}
}
