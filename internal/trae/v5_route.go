package trae

import (
	"context"
	"net/http"
	"strings"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/taskguard"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

func (v *v5Turn) Close() error { v.cancel(); return nil }

// Run after the stream reader has exited. Closing a completed HTTP stream is not a user cancellation.
func (r *Runtime) endV5(ctx context.Context, v *v5Turn) {
	v.cancel()
	v.closeBody()
	if ctx.Err() != context.Canceled || !v.generating || v.contextID == "" {
		return
	}
	select {
	case r.stopPermit <- struct{}{}:
	default:
		return
	}
	endpoint := strings.TrimSuffix(v.url, v5Path) + "/api/agent/v5/stop"
	go func(identity *auth.Auth, id string) {
		defer func() { <-r.stopPermit }()
		defer taskguard.Recover("trae.stop", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := agentRequest(identity, endpoint, map[string]any{"context_id": id, "action": "cancel"}, time.Now())
		if err != nil {
			return
		}
		resp, err := r.client(ctx).HTTP.Do(req.WithContext(ctx))
		if err == nil {
			resp.Body.Close()
		}
	}(v.identity, v.contextID)
}

type v5Failure struct {
	usage     map[string]any
	canReplay bool
	status    int
	header    http.Header
	kind      upstream.ErrKind
	code      int64
	hint      string
	consoleV3 bool
}

func (f *v5Failure) contextRejected() bool {
	if f.code == 4000 {
		return f.kind == upstream.ErrClient || f.kind == upstream.ErrNotFound
	}
	if f.code != 0 {
		return false
	}
	switch f.status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusGone, http.StatusConflict, http.StatusUnprocessableEntity:
		return f.kind == upstream.ErrClient || f.kind == upstream.ErrNotFound
	}
	return false
}

func (r *Runtime) startV5(ctx context.Context, identity *auth.Auth, info upstream.ModelInfo, body map[string]any, ref provider.AccountRef, model, scope string, attempt *int) (*v5Turn, *upstream.SOLOEvent, *v5Failure, error) {
	active, cancel := context.WithCancel(ctx)
	client := r.client(active)
	v := &v5Turn{ctx: active, cancel: cancel, identity: identity, client: client.StreamHTTP, url: v5URL, history: []string{}}
	if info.Enterprise != nil {
		v.url = client.EnterpriseHost + v5Path
	}
	ex, prev, input := r.beginV5Session(scope, ref.LocalID, v.url, identity, info, body)
	v.exchange = ex
	handedOff := false
	defer func() {
		if !handedOff {
			r.finishV5Session(v, false)
			r.endV5(ctx, v)
		}
	}()
	sent := false
	v.check = func() error {
		if sent && *attempt >= 2 {
			return provider.NewAPIError(502, "Trae 已达到本次请求的发送上限", "upstream_error")
		}
		if err := provider.CheckDispatch(active, ref, "trae/"+model); err != nil {
			return err
		}
		r.mu.Lock()
		a := r.accounts[ref.LocalID]
		valid := a != nil && a.Enabled && a.Identities[identity.Variant] == identity
		r.mu.Unlock()
		if !valid || info.Enterprise != nil && !identity.UsesEnterpriseConsole() {
			return provider.ErrMaintenancePaused
		}
		if sent {
			*attempt++
		}
		sent = true
		return nil
	}
	var payload map[string]any
	var err error
	if prev != nil {
		payload, err = v5DeltaBody(prev, input, info, body)
		if err != nil {
			return nil, nil, nil, err
		}
		v.tools = agentTools(body)
		v.contextID, v.history = prev.contextID, prev.history
		v.historySeen = make(map[string]bool, len(v.history))
		for _, id := range v.history {
			v.historySeen[id] = true
			v.historyBytes += len(id)
		}
	}
	for {
		if payload == nil {
			payload, v.tools, err = r.prepareV5(ctx, identity, info, body)
			if err != nil {
				return nil, nil, nil, err
			}
		}
		v.messageID = payload["turn"].(map[string]string)["user_message_id"]
		v.continuation = make(map[string]any, 11)
		for _, key := range []string{"turn_context", "options", "render_state", "turn", "biz_context", "compaction_capabilities", "output_length_recovery_supported", "trustlayer_context", "after_compaction"} {
			if val, ok := payload[key]; ok {
				v.continuation[key] = val
			}
		}
		agent := asBillingMap(asBillingMap(payload["run_context"])["agent"])
		status, headers, raw, err := v.open(payload)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			return nil, nil, nil, err
		}
		if prev == nil && status == http.StatusNotFound && upstream.BusinessCode(raw) == 0 && *attempt < 2 {
			if err = v.check(); err != nil {
				return nil, nil, nil, err
			}
			return nil, nil, nil, nil
		}
		refusal := &v5Failure{status: status, header: headers}
		if status/100 != 2 || raw != nil {
			refusal.code = upstream.BusinessCode(raw)
			refusal.kind = upstream.Classify(status, string(raw))
			refusal.hint = upstream.RejectionHint(raw)
			if refusal.kind == upstream.ErrNone && refusal.code == 4000 && prev != nil {
				refusal.kind = upstream.ErrClient
			}
			if refusal.kind == upstream.ErrNone {
				refusal.kind = upstream.ErrClient
				refusal.status = 502
			}
		} else {
			first, err := v.next()
			refusal.usage = v.usage
			if err != nil {
				refusal.canReplay = v.canReplay()
				return nil, nil, refusal, err
			}
			if first.Event != "error" {
				// A rejected continuation can be replaced by a full turn with
				// a new message ID. Only the accepted request owns this bill.
				if prev != nil && prev.turn["user_message_id"] == v.messageID {
					v.billContinuation = true
					v.baseline = prev.bill
				}
				handedOff = true
				return v, first, nil, nil
			}
			refusal.kind = (&upstream.SOLOStreamError{Code: first.ErrorCode, Msg: first.ErrorMessage, PlanPresent: first.PlanPresent}).Kind()
			refusal.status, refusal.code = 0, first.ErrorCode
			if info.Enterprise != nil && first.ErrorCode == 1001 {
				refusal.kind = upstream.ErrSessionDead
			}
		}
		refusal.canReplay = v.canReplay()
		if prev != nil && refusal.canReplay && *attempt < 2 && refusal.contextRejected() {
			prev, payload = nil, nil
			v.contextID, v.history, v.historySeen = "", nil, nil
			v.historyUpdated = false
			v.size, v.historyBytes = 0, 0
			continue
		}
		if info.Enterprise != nil && refusal.canReplay && refusal.kind == upstream.ErrSessionDead && *attempt < 2 {
			if err = v.check(); err != nil {
				return nil, nil, nil, err
			}
			refusal.consoleV3 = true
			return nil, nil, refusal, nil
		}
		if refusal.code == 5900000 && refusal.canReplay && agent["function"] == "solo_agent" && info.Function != "" && info.Function != "solo_agent" && *attempt < 2 {
			v.contextID = ""
			v.history = v.history[:0]
			clear(v.historySeen)
			v.size, v.historyBytes = 0, 0
			if v.exchange != nil {
				v.exchange.next.count = 0
			}
			v5Function(agent, info.Function)
			continue
		}
		return nil, nil, refusal, nil
	}
}
