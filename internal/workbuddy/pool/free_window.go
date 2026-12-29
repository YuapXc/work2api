package pool

const (
	FreeDeepSeek = "deepseek-v4.1-flash"
	FreeKimi     = "kimi-k3.2-flash"
)

func windowSpec(model string) (int64, float64) {
	switch model {
	case FreeDeepSeek:
		return 50_000_000, 24 * 3600
	case FreeKimi:
		return 25_000_000, 5 * 3600
	}
	return 0, 0
}

type freeWindow struct {
	last, reset float64
	used        int64
}

type WindowEstimate struct {
	Model        string  `json:"model"`
	Used         int64   `json:"used"`
	Limit        int64   `json:"limit"`
	Reset        float64 `json:"reset_at,omitempty"`
	LimitedUntil float64 `json:"limited_until,omitempty"`
}

// Each window starts with the first completed request after the previous reset.
func (a *Account) observeFree(model string, at float64, tokens int64) {
	_, span := windowSpec(model)
	if span == 0 || a.Profile != "intl-work" || tokens <= 0 {
		return
	}
	if a.freeWindows == nil {
		a.freeWindows = make(map[string]freeWindow)
	}
	w := a.freeWindows[model]
	if at >= w.reset {
		w = freeWindow{reset: at + span}
	}
	if at < w.last && at < w.reset-span {
		return
	}
	w.last = max(w.last, at)
	w.used += tokens
	a.freeWindows[model] = w
}

func (p *Pool) ObserveFree(account *Account, model string, at float64, tokens int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account.observeFree(model, at, tokens)
}

// A dated 6004 response supersedes the estimated end, even when it comes earlier.
func (p *Pool) SetFreeReset(account *Account, model string, reset float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w, ok := account.freeWindows[model]; ok && reset > w.last {
		w.reset = reset
		account.freeWindows[model] = w
	}
}

func (p *Pool) WindowEstimates(now float64) map[string][]WindowEstimate {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string][]WindowEstimate)
	for _, a := range p.accounts {
		if a.Profile != "intl-work" || len(a.freeWindows) == 0 {
			continue
		}
		for _, model := range []string{FreeDeepSeek, FreeKimi} {
			w, ok := a.freeWindows[model]
			if !ok || now-w.last >= 86400 {
				continue
			}
			limit, _ := windowSpec(model)
			card := WindowEstimate{Model: model, Limit: limit}
			if w.reset > now {
				card.Reset, card.Used = w.reset, w.used
			}
			out[a.UID] = append(out[a.UID], card)
		}
	}
	return out
}

// Never exclude a candidate based on an estimated token count.
func firstFreeReset(candidates []*Account, model string, free map[string]bool, now float64) []*Account {
	if model != FreeDeepSeek && model != FreeKimi {
		return candidates
	}
	var earliest float64
	for _, a := range candidates {
		if !free[a.UID] {
			continue
		}
		// Keep the existing regional policy when free offers span products.
		if a.Profile != "intl-work" {
			return candidates
		}
		if end := a.freeWindows[model].reset; end > now && (earliest == 0 || end < earliest) {
			earliest = end
		}
	}
	if earliest == 0 {
		return candidates
	}
	group := candidates[:0]
	for _, a := range candidates {
		if free[a.UID] && a.Profile == "intl-work" && a.freeWindows[model].reset == earliest {
			group = append(group, a)
		}
	}
	return group
}
