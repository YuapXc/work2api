package streamwatch

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestErrorBodyDeadlineAndLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if data, err := ReadAndCloseErrorBody(ctx, newFakeBody()); !errors.Is(err, context.DeadlineExceeded) || data != nil {
		t.Fatal("deadline", err)
	}
	for _, n := range []int{1 << 20, 1<<20 + 1} {
		data, err := ReadAndCloseErrorBody(t.Context(), io.NopCloser(strings.NewReader(strings.Repeat("x", n))))
		if n == 1<<20 && (err != nil || len(data) != n) || n > 1<<20 && (!errors.Is(err, ErrResponseTooLarge) || data != nil) {
			t.Fatal(n, len(data), err)
		}
	}
}
func TestResponseLimitRejectsOverflowWithoutSilentTruncation(t *testing.T) {
	ctx := WithResponseLimit(context.Background(), 4)
	for _, tc := range []struct {
		input    string
		overflow bool
	}{{"abcd", false}, {"abcde", true}} {
		data, err := io.ReadAll(LimitReader(ctx, strings.NewReader(tc.input)))
		if tc.overflow {
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatal("overflow silently truncated", err)
			}
		} else if err != nil || string(data) != tc.input {
			t.Fatal("exact limit rejected", err)
		}
	}
}

func TestStreamingResponseHasNoCumulativeCapButJSONStillBounded(t *testing.T) {
	ctx := WithResponseLimit(context.Background(), 4)
	ctx = WithResponseLimit(ctx, 0)
	raw := "longer than the non-streaming byte budget"
	data, err := io.ReadAll(LimitReader(ctx, strings.NewReader(raw)))
	if err != nil || string(data) != raw {
		t.Fatal("stream was cumulatively limited", err)
	}
	if _, err := ReadBody(ctx, io.NopCloser(strings.NewReader("abcde")), 0); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatal("stream context removed JSON/configured safety bound", err)
	}
	if _, err := ReadBody(ctx, io.NopCloser(strings.NewReader("abc")), 2); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatal("error body limit lost", err)
	}
}
