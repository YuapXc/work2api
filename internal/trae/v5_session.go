// Cross-turn requests follow the Trae v5 bridge in magpie-community/plugins (MIT).
package trae

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"time"

	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

type v5SessionKey struct {
	scope, account, variant, host, model, function, tenant, provider, physical string
	max, solo                                                                  bool
	login                                                                      [32]byte
}

type v5SavedTool struct {
	wire, name string
	args       [32]byte
}

type v5Session struct {
	// Raw cumulative bill, published with this exact session reservation.
	bill         *settledRecord
	at           time.Time
	contextID    string
	history      []string
	turn         map[string]string
	count        int
	input, reply [32]byte
	tools        map[string]v5SavedTool
}

type v5Exchange struct {
	key    v5SessionKey
	next   *v5Session
	output hash.Hash
}

// Reserve the entry before dispatch. Concurrent branches start fresh and only
// the most recent reservation may publish its completed turn.
func (r *Runtime) reserveV5(key v5SessionKey) (*v5Exchange, *v5Session) {
	now := time.Now()
	slot := &v5Session{at: now}
	r.mu.Lock()
	if r.v5Sessions == nil {
		r.v5Sessions = make(map[v5SessionKey]*v5Session)
	}
	prev := r.v5Sessions[key]
	if prev == nil && len(r.v5Sessions) >= 64 {
		var oldest v5SessionKey
		var at time.Time
		for k, s := range r.v5Sessions {
			if at.IsZero() || s.at.Before(at) {
				oldest, at = k, s.at
			}
		}
		delete(r.v5Sessions, oldest)
	}
	r.v5Sessions[key] = slot
	r.mu.Unlock()
	if prev != nil && (prev.contextID == "" || now.Sub(prev.at) > 30*time.Minute) {
		prev = nil
	}
	return &v5Exchange{key: key, next: slot, output: sha256.New()}, prev
}

func (r *Runtime) finishV5Session(v *v5Turn, success bool) {
	ex := v.exchange
	if ex == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := ex.next
	if r.v5Sessions[ex.key] != s {
		return
	}
	if !success || !v.completed || !v.historyUpdated || v.contextID == "" || len(v.history) == 0 || v.historyBytes > 256<<10 || len(v.contextID) > 2048 || !ex.cacheable() {
		delete(r.v5Sessions, ex.key)
		return
	}
	s.contextID = v.contextID
	s.history = v.history
	s.turn = v.continuation["turn"].(map[string]string)
	ex.output.Sum(s.reply[:0])
	s.at = time.Now()
}

func (ex *v5Exchange) cacheable() bool {
	if ex.next.count == 0 {
		return false
	}
	bytes := 0
	for id, c := range ex.next.tools {
		bytes += len(id) + len(c.wire) + len(c.name)
	}
	return bytes <= 64<<10
}

func (r *Runtime) beginV5Session(scope, account, host string, a *auth.Auth, info upstream.ModelInfo, body map[string]any) (*v5Exchange, *v5Session, map[string]any) {
	if scope == "" {
		return nil, nil, nil
	}
	k := v5SessionKey{scope: scope, account: account, variant: a.Variant, host: host, model: info.ConfigName, function: info.Function, max: info.UseMaxMode, solo: info.SoloAgent, login: sha256.Sum256([]byte(a.JWT()))}
	if info.Enterprise != nil {
		k.tenant, k.provider, k.physical = a.EnterpriseID, info.Enterprise.Provider, info.Enterprise.ModelName
	}
	ex, prev := r.reserveV5(k)
	msgs := taskList(body["messages"])
	ex.next.count = len(msgs)
	if prev != nil && len(msgs) < prev.count+2 {
		prev = nil
	}
	match := v5Fingerprint(ex.next, prev, body, msgs)
	if match {
		if input := prev.delta(msgs[prev.count:]); input != nil {
			return ex, prev, input
		}
	}
	return ex, nil, nil
}

// Hash the previous prefix and the new request in one pass. Plain text
// messages need no intermediate JSON document.
func v5Fingerprint(next, prev *v5Session, body map[string]any, msgs []any) bool {
	h := sha256.New()
	enc := json.NewEncoder(h)
	enc.SetEscapeHTML(false)
	if err := enc.Encode([]any{body["tools"], body["tool_choice"]}); err != nil {
		next.count = 0
		return false
	}
	var prefix [32]byte
	buf := make([]byte, 0, 4096)
	for i, raw := range msgs {
		if prev != nil && i == prev.count {
			h.Write(buf)
			buf = buf[:0]
			h.Sum(prefix[:0])
		}
		m := asBillingMap(raw)
		role, ok := m["role"].(string)
		content, plain := m["content"].(string)
		if ok && plain && len(m) == 2 {
			if cap(buf)-len(buf) < len(role)+1+2*binary.MaxVarintLen64 {
				h.Write(buf)
				buf = buf[:0]
			}
			buf = append(buf, 0)
			buf = binary.AppendUvarint(buf, uint64(len(role)))
			buf = append(buf, role...)
			buf = binary.AppendUvarint(buf, uint64(len(content)))
			for len(content) > 0 {
				n := min(cap(buf)-len(buf), len(content))
				buf = append(buf, content[:n]...)
				content = content[n:]
				if len(buf) == cap(buf) {
					h.Write(buf)
					buf = buf[:0]
				}
			}
		} else {
			h.Write(append(buf, 1))
			buf = buf[:0]
			if err := enc.Encode(raw); err != nil {
				next.count = 0
				return false
			}
		}
	}
	h.Write(buf)
	h.Sum(next.input[:0])
	return prev != nil && prefix == prev.input
}

func (s *v5Session) delta(tail []any) map[string]any {
	reply := asBillingMap(tail[0])
	answer, ok := v5Text(reply["content"])
	calls := taskList(reply["tool_calls"])
	if !ok || reply["role"] != "assistant" || sha256.Sum256([]byte(answer)) != s.reply || len(calls) != len(s.tools) {
		return nil
	}
	if len(calls) == 0 {
		last := asBillingMap(tail[1])
		msg, ok := v5Text(last["content"])
		if len(tail) != 2 || last["role"] != "user" || !ok || msg == "" {
			return nil
		}
		return map[string]any{"user_message": map[string]any{"messages": []any{map[string]string{"type": "text", "text_content": msg}}}}
	}
	if len(tail) != len(calls)+1 {
		return nil
	}
	pending := make(map[string]bool, len(calls))
	for _, item := range calls {
		call := asBillingMap(item)
		id := text(call["id"])
		tool, ok := s.tools[id]
		fn := asBillingMap(call["function"])
		if !ok || pending[id] || text(fn["name"]) != tool.name || sha256.Sum256([]byte(taskJSON(fn["arguments"]))) != tool.args {
			return nil
		}
		pending[id] = true
	}
	results := make([]any, 0, len(calls))
	for _, raw := range tail[1:] {
		m := asBillingMap(raw)
		id := text(m["tool_call_id"])
		txt, ok := v5Text(m["content"])
		if !ok || m["role"] != "tool" || !pending[id] || text(m["name"]) != "" && text(m["name"]) != s.tools[id].name {
			return nil
		}
		delete(pending, id)
		status := "success"
		if m["is_error"] == true {
			status = "error"
		}
		results = append(results, map[string]any{"tool_call_id": id, "tool_name": s.tools[id].wire, "status": status, "content": txt, "is_truncated": false})
	}
	return map[string]any{"tool_results": map[string]any{"results": results}}
}

func (v *v5Turn) rememberTool(call *v5Call, name, args string) {
	if v.exchange == nil {
		return
	}
	s := v.exchange.next
	if s.tools == nil {
		s.tools = map[string]v5SavedTool{}
	}
	if _, ok := s.tools[call.id]; ok {
		s.count = 0
		return
	}
	s.tools[call.id] = v5SavedTool{wire: call.name, name: name, args: sha256.Sum256([]byte(args))}
}

func v5Text(content any) (string, bool) {
	if s, ok := content.(string); ok {
		return s, true
	}
	return taskContent(content, true, nil)
}
