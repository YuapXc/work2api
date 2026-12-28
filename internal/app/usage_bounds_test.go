package app

import (
	"math"
	"testing"

	"work2api/internal/store"
	"work2api/internal/tokenusage"
)

func TestAnomalousQuotaAndUsageLedger(t *testing.T) {
	for _, count := range []any{int(-1), float64(-1), math.MaxInt, float64(9e18), 1.5} {
		q := &portalQuotaReservation{}
		q.Observe(map[string]any{"prompt_tokens": count, "completion_tokens": 2})
		if q.known {
			t.Fatal("invalid usage settled", count)
		}
	}
	q := &portalQuotaReservation{}
	q.Observe(map[string]any{"input_tokens": 1, "output_tokens": 1, "cache_read_input_tokens": float64(9e18)})
	if q.known {
		t.Fatal("unbounded cache settled")
	}
	q.Observe(map[string]any{"input_tokens": 1, "output_tokens": 2, "cache_creation_input_tokens": -5})
	if q.known {
		t.Fatal("negative cache writes settled")
	}
	q.Observe(map[string]any{"input_tokens": 10, "output_tokens": 0, "cache_read_input_tokens": 7, "cache_creation_input_tokens": 2})
	if !q.known || q.actualInput != 19 || q.actualOutput != 0 {
		t.Fatal("valid native usage not settled")
	}
	db, err := store.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		id, e := db.LogUsageWithID(store.UsageParams{InputTokens: math.MaxInt, OutputTokens: -1, CachedTokens: new(-1), TokensKnown: new(true)})
		if e != nil {
			t.Fatal(e)
		}
		row, e := db.UsageRequest(id, nil)
		diag, _ := row["diagnostics"].(store.UsageDiagnostics)
		if e != nil || !diag.InvalidTokens || row["cached_tokens"] != nil || row["tokens_known"] != int64(0) {
			t.Fatal(e, row)
		}
	}
	result, err := db.UsageSummary()
	if err != nil || result["total_tokens"] != int64(2*tokenusage.MaxCount) {
		t.Fatal(err, result)
	}
	today, err := db.UsageToday()
	if err != nil || today["today_tokens"] != int64(2*tokenusage.MaxCount) {
		t.Fatal(err, today)
	}
}
