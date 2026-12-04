package qoder

import (
	"context"
	"strconv"
	"time"
	"work2api/internal/qoder/account"
	"work2api/internal/qoder/checkin"
)

type autoCheckinState struct {
	attempts int
	next     time.Time
	settled  bool
}

// Maintain is serialized by the scheduler; no independent immortal timer exists.
func (r *Runtime) Maintain(ctx context.Context, settings map[string]string, now time.Time) {
	if !r.maintenanceMu.TryLock() {
		return
	}
	defer r.maintenanceMu.Unlock()
	if !r.Ready() || ctx.Err() != nil {
		return
	}
	if settings["qoder_auto_renew"] == "1" && now.Sub(r.lastTokenMaintenance) >= 6*time.Hour {
		r.lastTokenMaintenance = now
		r.renewTokens(ctx)
	}
	if settings["qoder_auto_checkin"] == "1" {
		window := checkin.WindowDate(now)
		if r.autoWindow != window {
			r.autoWindow = window
			r.autoRetry = time.Time{}
			r.autoCheckins = make(map[string]autoCheckinState)
		}
		if !now.Before(r.autoRetry) {
			result, err := r.runCheckin(ctx, func(id string) bool {
				state := r.autoCheckins[id]
				return state.settled || now.Before(state.next)
			})
			nextRun := now.Add(24 * time.Hour)
			if err != nil {
				nextRun = now.Add(time.Hour)
			}
			if rows, ok := result["results"].([]map[string]any); ok {
				for _, row := range rows {
					if id, _ := row["account_id"].(string); id != "" {
						r.autoCheckins[id] = r.autoCheckins[id].after(row, now)
					} else if row["status"] == "error" {
						nextRun = now.Add(time.Hour)
					}
				}
			}
			for _, state := range r.autoCheckins {
				if !state.settled && state.next.After(now) && state.next.Before(nextRun) {
					nextRun = state.next
				}
			}
			r.autoRetry = nextRun
		}
	}
	interval, err := strconv.Atoi(settings["credit_refresh_min"])
	if err != nil || interval < 1 {
		interval = 30
	}
	if settings["qoder_auto_quota"] == "1" && now.Sub(r.lastQuotaMaintenance) >= time.Duration(interval)*time.Minute {
		r.lastQuotaMaintenance = now
		if accounts, err := account.List(); err == nil {
			for _, a := range accounts {
				if ctx.Err() != nil {
					return
				}
				if !account.IsGatewayHidden(a.ID) {
					r.refreshQuotaContext(ctx, a.ID, "native", string(a.Region))
				}
			}
		}
		for _, c := range r.detectLocal() {
			if ctx.Err() != nil {
				return
			}
			r.refreshQuotaContext(ctx, "qoder-local-"+c.Region, "local", c.Region)
		}
	}
}

func (s autoCheckinState) after(row map[string]any, now time.Time) autoCheckinState {
	switch row["status"] {
	case "error":
		s.attempts++
		s.settled = s.attempts >= 3
		s.next = now.Add(time.Hour)
	case "paused", "reauthorize":
		s.next = now.Add(time.Hour)
	default:
		if retry, ok := row["retry_at"].(int64); ok && retry > now.Unix() {
			s.next = time.Unix(retry, 0)
		} else {
			s.settled = true
		}
	}
	return s
}
