// Package tokenusage normalizes upstream usage without inventing cache observations.
package tokenusage

import "math"

// number accepts integral token counts. Missing, null and malformed values remain unknown.
func number(v any) *int {
	var n int
	switch x := v.(type) {
	case int:
		n = x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x >= float64(math.MaxInt) || x < float64(math.MinInt) {
			return nil
		}
		n = int(x)
	default:
		return nil
	}
	return &n
}

func first(u map[string]any, keys ...string) *int {
	for _, key := range keys {
		if n := number(u[key]); n != nil {
			return n
		}
	}
	return nil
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

func HasPositiveTotal(u map[string]any) bool {
	n := number(u["total_tokens"])
	return n != nil && *n > 0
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
		return nil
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
		m["ephemeral_5m_input_tokens"] = *b.FiveMinutes
	}
	if b.OneHour != nil {
		m["ephemeral_1h_input_tokens"] = *b.OneHour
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

// Totals returns inclusive input and output counts. Native Anthropic input is
// exclusive of cache read/write; OpenAI prompt/input tokens are inclusive.
func Totals(u map[string]any) (int, int) {
	input := first(u, "prompt_tokens", "input_tokens")
	output := first(u, "completion_tokens", "output_tokens")
	i, o := 0, 0
	if input != nil {
		i = *input
	}
	if output != nil {
		o = *output
	}
	if nativeAnthropic(u) {
		for _, n := range []*int{Cached(u), Created(u)} {
			if n != nil && *n >= 0 && i >= 0 && *n <= math.MaxInt-i {
				i += *n
			}
		}
	}
	return i, o
}

// KnownTotals distinguishes observed zero from malformed or absent counts.
func KnownTotals(u map[string]any) (bool, bool) {
	i, o := first(u, "prompt_tokens", "input_tokens"), first(u, "completion_tokens", "output_tokens")
	return i != nil && *i >= 0, o != nil && *o >= 0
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

// ChatUsage projects a valid alternate cache observation into OpenAI's detail field.
func ChatUsage(u map[string]any) map[string]any {
	read, _ := ValidCache(u)
	if read == nil {
		return nil
	}
	if current := number(detail(u, "prompt_tokens_details", "cached_tokens")); current != nil && *current == *read {
		return nil
	}
	out := make(map[string]any, len(u)+1)
	for k, v := range u {
		out[k] = v
	}
	details := map[string]any{}
	if old, ok := u["prompt_tokens_details"].(map[string]any); ok {
		for k, v := range old {
			details[k] = v
		}
	}
	details["cached_tokens"] = *read
	out["prompt_tokens_details"] = details
	return out
}
