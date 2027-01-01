package goauth

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Go reports usage per workspace, never balances for individual models.
// Window validation follows opencode2api caa79105.
type UsageWindow struct {
	Status   string    `json:"status"`
	Percent  float64   `json:"percent"`
	ResetsAt time.Time `json:"resets_at"`
}

func (client *Client) GoUsage(ctx context.Context, c Credential) (map[string]UsageWindow, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.OrganizationID == "" {
		return nil, &OAuthError{Code: "invalid_credential"}
	}
	// Do not send an OAuth credential to a configured manual key endpoint.
	data, err := client.send(ctx, http.MethodGet, "https://opencode.ai/zen/go/v1/usage", nil, &c, "x-opencode-org-id")
	if err != nil {
		return nil, err
	}
	var body struct {
		Usage map[string]struct {
			Status   string    `json:"status"`
			Percent  *float64  `json:"percent"`
			ResetsAt time.Time `json:"resetsAt"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &body) != nil {
		return nil, &OAuthError{Code: "invalid_response"}
	}
	windows := make(map[string]UsageWindow, 3)
	for _, name := range []string{"rolling", "weekly", "monthly"} {
		w := body.Usage[name]
		if w.Percent == nil || *w.Percent < 0 || *w.Percent > 100 || w.ResetsAt.IsZero() || (w.Status != "ok" && w.Status != "rate-limited") {
			return nil, &OAuthError{Code: "invalid_response"}
		}
		windows[name] = UsageWindow{w.Status, *w.Percent, w.ResetsAt}
	}
	return windows, nil
}
