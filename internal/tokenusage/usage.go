// Package tokenusage normalizes upstream usage without inventing cache observations.
package tokenusage

import (
	"encoding/json"
	"maps"
	"math"
)

const MaxCount = min(1_000_000_000_000, math.MaxInt/2)

func Bound(n int) int { return min(max(n, 0), MaxCount) }

// number accepts integral token counts. Missing, null and malformed values remain unknown.
func number(v any) *int {
	var n int
	switch x := v.(type) {
	case int:
		n = x
	case json.Number:
		v, err := x.Float64()
		if err != nil {
			return nil
		}
		return number(v)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return nil
		}
		// Keep the sign of out-of-range observations for replay protection.
		if x >= float64(math.MaxInt) {
			return new(int(math.MaxInt))
		}
		if x < float64(math.MinInt) {
			return new(int(math.MinInt))
		}
		n = int(x)
	default:
		return nil
	}
	return &n
}

func first(u map[string]any, key, alias string) *int {
	n := number(u[key])
	if n == nil {
		return number(u[alias])
	}
	if *n == 0 {
		if alt := number(u[alias]); alt != nil && *alt > 0 {
			return alt
		}
	}
	return n
}

// cacheCount supports redundant aliases; a positive count takes precedence over
// a zero placeholder. Invalid values are retained for diagnostics, never invented as zero.
func cacheCount(values ...any) *int {
	var zero, invalid *int
	for _, v := range values {
		if n := number(v); n != nil {
			if *n > 0 {
				return n
			}
			if *n == 0 {
				zero = n
			} else {
				invalid = n
			}
		}
	}
	if zero != nil {
		return zero
	}
	return invalid
}

func detail(u map[string]any, key, field string) any {
	m, _ := u[key].(map[string]any)
	return m[field]
}

func ReportedTotal(u map[string]any) int {
	if n := number(u["total_tokens"]); n != nil {
		return Bound(*n)
	}
	return 0
}

func HasPositiveTotal(u map[string]any) bool { return ReportedTotal(u) > 0 }

// HasConsumption checks whether replay could duplicate reported usage.
// Partial reports (including cache-only and reasoning-only counts) count too.
func HasConsumption(u map[string]any) bool {
	if len(u) == 0 {
		return false
	}
	in, out := Totals(u)
	credit, _ := u["credit"].(float64)
	positive := func(n *int) bool { return n != nil && *n > 0 }
	return credit > 0 || in > 0 || out > 0 || HasPositiveTotal(u) || positive(Cached(u)) || positive(Created(u)) || positive(Reasoning(u))
}

func Cached(u map[string]any) *int {
	return cacheCount(u["prompt_cache_hit_tokens"], u["cache_read_input_tokens"], u["cached_tokens"], u["num_cached_tokens"],
		detail(u, "prompt_tokens_details", "cached_tokens"), detail(u, "input_tokens_details", "cached_tokens"))
}

func Created(u map[string]any) *int {
	for _, value := range []any{
		u["cache_creation_input_tokens"], u["cache_write_tokens"], u["cache_creation_tokens"],
		detail(u, "input_tokens_details", "cache_write_tokens"), detail(u, "prompt_tokens_details", "cache_write_tokens"),
		detail(u, "input_tokens_details", "cache_creation_tokens"), detail(u, "prompt_tokens_details", "cache_creation_tokens"),
		u["prompt_cache_write_tokens"], detail(u, "prompt_tokens_details", "cache_creation_input_tokens"), detail(u, "input_tokens_details", "cache_creation_input_tokens"),
	} {
		if n := number(value); n != nil && *n >= 0 {
			return n
		}
	}
	b := CreationBreakdown(u)
	if b.FiveMinutes == nil {
		return b.OneHour
	}
	if b.OneHour == nil {
		return b.FiveMinutes
	}
	if *b.OneHour > math.MaxInt-*b.FiveMinutes {
		return new(int(math.MaxInt))
	}
	total := *b.FiveMinutes + *b.OneHour
	return &total
}

type CacheCreationBreakdown struct{ FiveMinutes, OneHour *int }

func CreationBreakdown(u map[string]any) CacheCreationBreakdown {
	m, _ := u["cache_creation"].(map[string]any)
	read := func(key string) *int {
		if n := number(m[key]); n != nil && *n >= 0 {
			return n
		}
		return nil
	}
	return CacheCreationBreakdown{read("ephemeral_5m_input_tokens"), read("ephemeral_1h_input_tokens")}
}

func (b CacheCreationBreakdown) WriteTo(u map[string]any) {
	if b.FiveMinutes == nil && b.OneHour == nil {
		return
	}
	m := map[string]any{}
	if b.FiveMinutes != nil {
		m["ephemeral_5m_input_tokens"] = Bound(*b.FiveMinutes)
	}
	if b.OneHour != nil {
		m["ephemeral_1h_input_tokens"] = Bound(*b.OneHour)
	}
	u["cache_creation"] = m
}

// Reasoning preserves a valid observed output count; absent observations stay unknown.
func Reasoning(u map[string]any) *int {
	for _, v := range []any{detail(u, "completion_tokens_details", "reasoning_tokens"), detail(u, "output_tokens_details", "reasoning_tokens"), u["reasoning_tokens"]} {
		if n := number(v); n != nil && *n >= 0 {
			output := first(u, "completion_tokens", "output_tokens")
			if output == nil || *n <= *output {
				return n
			}
		}
	}
	return nil
}

type Counts struct {
	Input, Output           int
	InputKnown, OutputKnown bool
	Invalid                 bool
}

func Read(u map[string]any) Counts {
	return ReadProtocol(u, nativeAnthropic(u))
}

// Native Anthropic counts cache reads and writes outside input_tokens.
func ReadProtocol(u map[string]any, native bool) Counts {
	var c Counts
	set := func(n *int, dst *int, known *bool) {
		if n == nil {
			return
		}
		*dst = Bound(*n)
		*known = *dst == *n
		c.Invalid = c.Invalid || !*known
	}
	if !native {
		set(first(u, "prompt_tokens", "input_tokens"), &c.Input, &c.InputKnown)
		set(first(u, "completion_tokens", "output_tokens"), &c.Output, &c.OutputKnown)
		return c
	}
	set(number(u["input_tokens"]), &c.Input, &c.InputKnown)
	set(number(u["output_tokens"]), &c.Output, &c.OutputKnown)
	if n := number(u["cache_creation_input_tokens"]); n != nil && *n < 0 {
		c.Invalid, c.InputKnown = true, false
	}
	for _, n := range []*int{Cached(u), Created(u)} {
		if n == nil {
			continue
		}
		if *n < 0 || *n > MaxCount-c.Input {
			c.Invalid, c.InputKnown = true, false
		}
		c.Input = Bound(c.Input + Bound(*n))
	}
	return c
}

func Totals(u map[string]any) (int, int) {
	c := Read(u)
	return c.Input, c.Output
}

func nativeAnthropic(u map[string]any) bool {
	if number(u["prompt_tokens"]) != nil || number(u["input_tokens"]) == nil {
		return false
	}
	// Responses also uses input_tokens, but exposes its cache detail structure.
	if _, ok := u["input_tokens_details"]; ok {
		return false
	}
	_, read := u["cache_read_input_tokens"]
	_, write := u["cache_creation_input_tokens"]
	_, breakdown := u["cache_creation"].(map[string]any)
	if _, inclusive := u["total_tokens"]; inclusive {
		return false
	}
	return read || write || breakdown
}

// ValidCache excludes impossible counts from client-facing cache calculations.
func ValidCache(u map[string]any) (*int, *int) {
	i, _ := Totals(u)
	return ValidCacheForInput(u, i)
}

// ValidCacheForInput uses the known protocol's inclusive input count.
func ValidCacheForInput(u map[string]any, i int) (*int, *int) {
	r, w := Cached(u), Created(u)
	if r != nil && (*r < 0 || *r > i) {
		r = nil
	}
	if w != nil && (*w < 0 || *w > i) {
		w = nil
	}
	if r != nil && w != nil && *w > i-*r {
		return nil, nil
	}
	return r, w
}

// Merge merges chunked usage; later chunks only override fields they
// explicitly provide.
func Merge(current, incoming map[string]any) map[string]any {
	if incoming == nil {
		return current
	}
	result := map[string]any{}
	for k, v := range current {
		result[k] = v
	}
	for key, value := range incoming {
		if value == nil {
			continue
		}
		if sub, ok := value.(map[string]any); ok {
			cur, _ := result[key].(map[string]any)
			result[key] = Merge(cur, sub)
		} else {
			result[key] = value
		}
	}
	return result
}

// ChatUsage returns a copy only when a reported cache count needs normalization.
func ChatUsage(u map[string]any) map[string]any {
	read, _ := ValidCache(u)
	if read == nil {
		return nil
	}
	var out map[string]any
	for _, key := range []string{"cached_tokens", "cache_read_input_tokens"} {
		v, ok := u[key]
		if !ok || v == *read || v == float64(*read) {
			continue
		}
		if n := number(v); n != nil && *n != *read {
			if out == nil {
				out = maps.Clone(u)
			}
			out[key] = *read
		}
	}
	if current := number(detail(u, "prompt_tokens_details", "cached_tokens")); current != nil && *current == *read {
		return out
	}
	if out == nil {
		out = maps.Clone(u)
	}
	old, _ := u["prompt_tokens_details"].(map[string]any)
	details := make(map[string]any, len(old)+1)
	maps.Copy(details, old)
	details["cached_tokens"] = *read
	out["prompt_tokens_details"] = details
	return out
}
