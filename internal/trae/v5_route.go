package trae

import (
	"context"
	"net/http"

	"work2api/internal/core/provider"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

func (v *v5Turn) Close() error { v.cancel(); return nil }

type v5Failure struct {
	canReplay bool
	status    int
	header    http.Header
	kind      upstream.ErrKind
	code      int64
	hint      string
}

func (r *Runtime) startV5(ctx context.Context, identity *auth.Auth, info upstream.ModelInfo, body map[string]any, ref provider.AccountRef, model string, attempt *int) (*v5Turn, *upstream.SOLOEvent, *v5Failure, error) {
	payload, tools, err := r.prepareV5(ctx, identity, info, body)
	if err != nil {
		return nil, nil, nil, err
	}
	active, cancel := context.WithCancel(ctx)
	client := r.client(active)
	v := &v5Turn{ctx: active, cancel: cancel, identity: identity, client: client.StreamHTTP, url: v5URL, tools: tools, history: []string{}}
	if info.Enterprise != nil {
		v.url = client.EnterpriseHost + v5Path
	}
	v.messageID = payload["turn"].(map[string]string)["user_message_id"]
	v.continuation = make(map[string]any, 11)
	for _, key := range []string{"turn_context", "options", "render_state", "turn", "biz_context", "compaction_capabilities", "output_length_recovery_supported", "trustlayer_context"} {
		v.continuation[key] = payload[key]
	}
	handedOff := false
	defer func() {
		if !handedOff {
			cancel()
			v.closeBody()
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
	agent := asBillingMap(asBillingMap(payload["run_context"])["agent"])
	for {
		status, headers, raw, err := v.open(payload)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			return nil, nil, nil, err
		}
		if status == http.StatusNotFound && upstream.BusinessCode(raw) == 0 && *attempt < 2 {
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
			if refusal.kind == upstream.ErrNone {
				refusal.kind = upstream.ErrClient
				refusal.status = 502
			}
		} else {
			first, err := v.next()
			if err != nil {
				return nil, nil, &v5Failure{canReplay: v.canReplay()}, err
			}
			if first.Event != "error" {
				handedOff = true
				return v, first, nil, nil
			}
			refusal.kind = (&upstream.SOLOStreamError{Code: first.ErrorCode, Msg: first.ErrorMessage, PlanPresent: first.PlanPresent}).Kind()
			refusal.status, refusal.code = 0, first.ErrorCode
		}
		refusal.canReplay = v.canReplay()
		if refusal.code == 5900000 && refusal.canReplay && agent["function"] == "solo_agent" && info.Function != "" && info.Function != "solo_agent" && *attempt < 2 {
			v.contextID = ""
			v.history = v.history[:0]
			clear(v.historySeen)
			v.size = 0
			v5Function(agent, info.Function)
			continue
		}
		return nil, nil, refusal, nil
	}
}
