package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/streamwatch"
	"work2api/internal/taskguard"
)

const zenInferenceBase = "https://opencode.ai/inference"

type zenConsole struct {
	mu       sync.Mutex
	at       time.Time
	id       string
	inFlight chan struct{}
}

func (c *zenConsole) organization(ctx context.Context, client *http.Client, key string) string {
	c.mu.Lock()
	if c.inFlight == nil && time.Since(c.at) >= 5*time.Minute {
		done := make(chan struct{})
		c.inFlight = done
		go func() {
			query, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			id, ok := readZenOrganization(query, client, key)
			c.mu.Lock()
			if ok {
				c.id = id
			}
			c.at, c.inFlight = time.Now(), nil
			close(done)
			c.mu.Unlock()
		}()
	}
	if done := c.inFlight; done != nil && c.at.IsZero() {
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ""
		}
		c.mu.Lock()
	}
	id := c.id
	c.mu.Unlock()
	return id
}

func readZenOrganization(ctx context.Context, client *http.Client, key string) (string, bool) {
	defer taskguard.Recover("opencode.zen.organization", nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://opencode.ai/console/api/v2/config", nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return "", false
	}
	if resp.StatusCode != 200 {
		return "", true
	}
	var config struct {
		Providers map[string]struct {
			Headers map[string]json.RawMessage `json:"headers"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&config); err != nil {
		return "", false
	}
	for name, value := range config.Providers["opencode"].Headers {
		if strings.EqualFold(name, "x-opencode-org-id") {
			var id string
			if json.Unmarshal(value, &id) == nil && len(id) <= 256 &&
				strings.IndexFunc(id, func(r rune) bool { return r < 0x21 || r > 0x7e }) < 0 {
				return id, true
			}
		}
	}
	return "", true
}

func (rt *Runtime) doGoZenFree(ctx context.Context, route Route, bodies routeBody, ids RequestIDs, offset int, preferredUID string) (*http.Response, error, int) {
	if rt.goKeyCount() == 0 || offset >= rt.cfg.Retry.MaxAttempts {
		return nil, errors.New("no eligible OpenCode Go attempt"), 0
	}
	model := runtimePrefix + route.ID
	body, err := bodies(TierZen)
	if err != nil {
		return nil, err, 0
	}
	if len(body) == 0 {
		return nil, errors.New("no prepared Zen request body"), 0
	}
	caller := provider.CurrentInvocation(ctx).Caller
	cursor := rt.goNodes.CursorFor(ids.Session)
	for node := cursor.Next(); node != nil; node = cursor.Next() {
		uid := PortalKeyUID(node.key)
		if preferredUID != "" && preferredUID != uid || caller.TestAccount != "" && caller.TestAccount != uid ||
			caller.UserID > 0 && !caller.AccountScope[uid] {
			continue
		}
		proxy := rt.goNodes.Proxy(node)
		if proxy == nil || !proxy.healthy.Load() {
			continue
		}
		ref := provider.AccountRef{Provider: runtimeName, LocalID: uid}
		if err := provider.CheckDispatch(ctx, ref, model); err != nil {
			return nil, err, 0
		}
		client := *proxy.client
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		org := node.console.organization(ctx, &client, node.key)
		sent := 0
		attempt := func(ref provider.AccountRef, key, organization string) (*http.Response, error) {
			if rt.goKeyCount() == 0 {
				return nil, provider.NewAPIError(503, "OpenCode Go 手动 Key 已暂停", "account_unavailable")
			}
			if err := provider.CheckDispatch(ctx, ref, model); err != nil {
				return nil, err
			}
			attemptBody := body
			if route.Protocol == protocol.Responses {
				var err error
				attemptBody, err = provider.PrepareDispatchBody(ctx, ref, model, body)
				if err != nil {
					return nil, err
				}
			}
			req, err := newUpstreamRequest(ctx, zenInferenceBase, route.Protocol, attemptBody, ids, key)
			if err != nil {
				return nil, err
			}
			if organization != "" {
				req.Header.Set("x-opencode-org-id", organization)
			}
			*ids.AccountUID = ref.LocalID
			sent++
			streamwatch.StartAttempt(ctx)
			resp, err := rt.relayAttempt(&client, req, route.Protocol, route.ID, attemptBody, &sent, rt.cfg.Retry.MaxAttempts-offset, func() error {
				return provider.CheckDispatch(ctx, ref, model)
			}, false)
			if ids.correction != nil && err == nil && resp != nil && resp.StatusCode/100 == 2 {
				ids.correction.client, ids.correction.req = &client, req
			}
			var denied *dispatchRecheckError
			if errors.As(err, &denied) {
				err = denied.error
			}
			streamwatch.AttemptResult(ctx, upstreamStatus(resp))
			return resp, classifyProxyRoute(proxy, err)
		}
		resp, err := attempt(ref, node.key, org)
		if err == nil && modelTierRejection(resp, TierZen, route.ID) {
			rt.catalog.rejectModel(route.ID, TierZen, zenFreeOnGoScope)
		}
		if err != nil || resp == nil || offset+sent >= rt.cfg.Retry.MaxAttempts || !zenKeyRefused(resp.StatusCode) || ctx.Err() != nil || rejectionConsumed(resp) {
			return resp, err, sent
		}
		public := provider.AccountRef{Provider: runtimeName, LocalID: "opencode:anonymous"}
		next, nextErr := attempt(public, anonymousZenKey, "")
		if errors.Is(nextErr, streamwatch.ErrResponseTooLarge) {
			_ = resp.Body.Close()
			return nil, nextErr, sent
		}
		if nextErr != nil || next == nil {
			if next != nil {
				_ = next.Body.Close()
			}
			*ids.AccountUID = uid
			if ctx.Err() != nil {
				_ = resp.Body.Close()
				return nil, ctx.Err(), sent
			}
			return resp, nil, sent
		}
		_ = resp.Body.Close()
		if modelTierRejection(next, TierZen, route.ID) {
			rt.catalog.rejectModel(route.ID, TierZen, zenFreeOnGoScope)
		}
		return next, nil, sent
	}
	if ctx.Err() != nil {
		return nil, ctx.Err(), 0
	}
	return nil, provider.NewAPIError(503, "没有可用且有权调用该模型的 Go Key", "account_unavailable"), 0
}

func zenKeyRefused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden
}
