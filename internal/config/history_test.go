package config

import (
	"math"
	"os"
	"runtime/debug"
	"testing"
)

func TestHistoryBudget(t *testing.T) {
	t.Setenv("RESPONSE_HISTORY_BYTES", "0")
	if ResponseHistoryBudget() != 0 {
		t.Fatal("cache enabled")
	}
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))
	if err := os.Unsetenv("RESPONSE_HISTORY_BYTES"); err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[int64]int64{math.MaxInt64: 256 << 20, 2 << 30: 256 << 20, 192 << 20: 48 << 20, 2 << 20: 1 << 20} {
		debug.SetMemoryLimit(limit)
		if got := ResponseHistoryBudget(); got != want {
			t.Fatalf("limit=%d got=%d want=%d", limit, got, want)
		}
	}
	t.Setenv("RESPONSE_HISTORY_BYTES", "12345678")
	if ResponseHistoryBudget() != 12345678 {
		t.Fatal("explicit budget lost")
	}
}
