package trae

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/trae/upstream"
)

type taskCall struct {
	epoch    int
	id, name string
	args     map[string]any
	pieces   map[string]*strings.Builder
}
type taskStream struct {
	epoch                              int // Increment when the cloud answers or continues a turn.
	ctx                                context.Context
	body                               io.Closer
	tail                               *time.Timer
	tailExpired                        atomic.Bool
	tools                              taskTools
	calls                              map[string]*taskCall
	order                              []*taskCall
	pending                            []*upstream.SOLOEvent
	size                               int
	usage                              map[string]any
	lastInput, lastOutput, lastThought float64
	output, thought                    float64
	multiple                           bool
	done, said                         bool
	historyCandidate                   any
	finish                             string
	hold                               bool
	preamble                           []*upstream.SOLOEvent
	shown, reasoning                   int
	holdingSince                       time.Time
}

func (s *taskStream) recordUsage(u map[string]any) {
	if inner := asBillingMap(u["usage"]); inner != nil {
		u = inner
	}
	n := func(keys ...string) float64 {
		if x := billingField(u, keys...); x != nil {
			return *x
		}
		return 0
	}
	p, c := n("prompt_tokens", "input_tokens", "promptTokens", "inputTokens"), n("completion_tokens", "output_tokens", "completionTokens", "outputTokens")
	if p == 0 && c == 0 {
		return
	}
	if s.usage != nil {
		if p == s.lastInput {
			s.output -= s.lastOutput
			s.thought -= s.lastThought
		} else {
			s.multiple = true
		}
	}
	if !s.multiple {
		s.usage = map[string]any{"prompt_tokens": p}
		details := asBillingMap(u["prompt_tokens_details"])
		cached := max(number(details["cached_tokens"]), number(asBillingMap(u["input_tokens_details"])["cached_tokens"]), n("prompt_cache_hit_tokens"), n("cached_tokens"))
		write := number(details["cache_write_tokens"])
		if cached != 0 || write != 0 {
			cacheDetails := map[string]any{}
			if cached > 0 {
				cacheDetails["cached_tokens"] = cached
			}
			if write > 0 {
				cacheDetails["cache_write_tokens"] = write
			}
			s.usage["prompt_tokens_details"] = cacheDetails
		} else {
			if x := n("cache_read_input_tokens", "cacheReadInputTokens"); x > 0 {
				s.usage["cache_read_input_tokens"] = x
			}
			if x := n("cache_creation_input_tokens", "cacheCreationInputTokens"); x > 0 {
				s.usage["cache_creation_input_tokens"] = x
			}
		}
	}
	thought := n("reasoning_tokens")
	if u["reasoning_tokens"] == nil {
		thought = number(asBillingMap(u["completion_tokens_details"])["reasoning_tokens"])
	}
	s.lastInput, s.lastOutput, s.lastThought = p, c, thought
	s.output += c
	s.thought += thought
	s.usage["completion_tokens"] = s.output
	s.usage["total_tokens"] = number(s.usage["prompt_tokens"]) + s.output
	if s.thought > 0 {
		s.usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": s.thought}
	} else {
		delete(s.usage, "completion_tokens_details")
	}
}
func taskField(d map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := text(d[k]); v != "" {
			return v
		}
	}
	return ""
}
func (s *taskStream) call(d map[string]any, size int) error {
	s.size += size
	if s.size > streamwatch.DefaultMaxEventBytes {
		return streamwatch.ErrSSEEventTooLarge
	}
	id := taskField(d, "toolcall_id", "tool_call_id", "toolCallId")
	name := taskField(d, "tool_name", "name")
	key := id
	if id == "" {
		if name == "" {
			return nil
		}
		key = "name:" + name
		id = "call_" + randomID()[:24]
	}
	c := s.calls[key]
	if c == nil {
		if len(s.calls) >= 1024 {
			return streamwatch.ErrSSEEventTooLarge
		}
		if s.calls == nil {
			s.calls = map[string]*taskCall{}
		}
		c = &taskCall{id: id, args: map[string]any{}, pieces: map[string]*strings.Builder{}}
		s.calls[key] = c
		s.order = append(s.order, c)
	}
	c.epoch = s.epoch
	if name != "" {
		c.name = name
	}
	raw := d["arguments"]
	if raw == nil {
		raw = d["args"]
	}
	for k, v := range taskObject(raw) {
		str, ok := v.(string)
		if !ok {
			c.args[k] = v
			continue
		}
		if str == "" {
			continue
		}
		b := c.pieces[k]
		if b == nil {
			b = &strings.Builder{}
			c.pieces[k] = b
		}
		if strings.HasPrefix(str, b.String()) {
			str = str[b.Len():]
		}
		b.WriteString(str)
	}
	return nil
}

func (s *taskStream) parse(name, data string) (*upstream.SOLOEvent, error) {
	e := &upstream.SOLOEvent{}
	if data == "[DONE]" && s.done {
		return e, s.end()
	}
	if data == "[DONE]" {
		return e, nil
	}
	var d map[string]any
	switch name {
	case "history", "thought", "output", "message", "tool_call", "token_usage", "turn_completion", "done", "chat_done", "error", "":
	default:
		return e, nil
	}
	if err := jsonutil.UnmarshalPayload([]byte(data), &d); err != nil {
		if name == "error" {
			return &upstream.SOLOEvent{Event: "error"}, nil
		}
		return nil, err
	}
	if name == "error" || name == "" && (d["code"] != nil || d["error"] != nil) {
		inner := asBillingMap(d["error"])
		code := billingField(d, "code", "biz_code")
		if code == nil {
			code = billingField(inner, "code")
		}
		if code != nil {
			e.ErrorCode = int64(*code)
		}
		e.Event = "error"
		e.ErrorMessage = taskField(d, "message", "msg")
		if e.ErrorMessage == "" {
			e.ErrorMessage = text(inner["message"])
		}
		return e, nil
	}
	if text(d["parent_agent_run_id"]) != "" && (name == "history" || name == "thought" || name == "output" || name == "message" || name == "tool_call") {
		return e, nil
	}
	switch name {
	case "history":
		if !s.said || len(s.tools) > 0 {
			s.history(d)
		}
	case "thought", "output", "message":
		e.Event = "output"
		e.Reasoning = text(d["reasoning_content"])
		e.Response = taskField(d, "response", "content")
		if name == "thought" {
			e.Response = text(d["thought"])
		}
		if e.Response != "" || e.Reasoning != "" {
			s.epoch++
		}
		if s.done && (e.Response != "" || e.Reasoning != "") {
			s.done = false
			s.finish = ""
			if s.tail != nil && !s.tail.Stop() {
				return nil, io.ErrUnexpectedEOF
			}
			s.tail = nil
		}
		if name == "thought" && s.hold {
			if len(s.preamble) == 0 {
				s.holdingSince = time.Now()
			}
			s.preamble = append(s.preamble, e)
			s.shown += utf8.RuneCountInString(e.Response)
			s.reasoning += utf8.RuneCountInString(e.Reasoning)
			if s.shown >= 160 || s.reasoning >= 4096 || len(s.preamble) >= 1024 || time.Since(s.holdingSince) >= 2*time.Second {
				s.flushPreamble(false, false)
			}
			return &upstream.SOLOEvent{}, nil
		}
		s.flushPreamble(false, false)
		s.said = s.said || strings.TrimSpace(e.Response) != ""
		if s.said {
			s.historyCandidate = nil
		}
		if len(s.pending) > 0 {
			s.pending = append(s.pending, e)
			return &upstream.SOLOEvent{}, nil
		}
	case "tool_call":
		s.historyCandidate = nil
		if d["require_local_execution"] == false {
			s.epoch++
			return e, nil
		}
		return e, s.call(d, len(data))
	case "token_usage":
		s.recordUsage(d)
	case "turn_completion", "done", "chat_done":
		s.flushPreamble(false, false)
		s.done = true
		if d["task_completion"] == false {
			s.historyCandidate = nil
		}
		// Drain late usage/tool frames until EOF, but bound a completed turn kept open by heartbeats.
		if s.body != nil && s.tail == nil && (d["task_completion"] != false || len(s.order) > 0 || name != "turn_completion") {
			s.tail = time.AfterFunc(time.Second, func() { s.tailExpired.Store(true); s.body.Close() })
		}
		switch f := strings.ToLower(taskField(d, "finish_reason", "stop_reason")); f {
		case "end_turn", "stop":
			s.finish = "stop"
		case "max_tokens", "length":
			s.finish = "length"
		case "tool_use", "tool_calls":
			s.finish = "tool_calls"
		case "content_filter":
			s.finish = f
		}
	}
	return e, nil
}

func (s *taskStream) history(data map[string]any) {
	h := taskObject(data["history_data"])
	s.historyCandidate = nil
	if text(h["parent_agent_run_id"]) != "" || len(taskList(h["replaces_history_ids"])) > 0 || len(taskList(data["replaces_history_ids"])) > 0 {
		return
	}
	if !s.said && !s.done {
		s.historyCandidate = h["messages"]
	}
	if len(s.tools) == 0 {
		return
	}
	messages := taskObject(h["messages"])
	msgs := taskList(messages["raw_messages"])
	if s.historyCandidate != nil {
		s.historyCandidate = lastTaskMessage(messages)
	}
	var m map[string]any
	if len(msgs) > 0 {
		m = asBillingMap(msgs[0])
	}
	role := text(m["role"])
	if role == "tool" {
		s.epoch++
	}
	calls := taskList(m["tool_calls"])
	search, deferTool := role == "assistant" && len(calls) > 0, false
	for _, call := range calls {
		name := text(asBillingMap(asBillingMap(call)["function_call"])["name"])
		search = search && name == "ToolSearch"
		deferTool = deferTool || role == "assistant" && name == "DeferExecuteTool"
	}
	s.flushPreamble(search, deferTool)
	s.hold = role == "user" || role == "tool"
}

func lastTaskMessage(messages any) map[string]any {
	rows := taskList(taskObject(messages)["raw_messages"])
	if len(rows) == 0 {
		return nil
	}
	return asBillingMap(rows[len(rows)-1])
}

// Only the final assistant message can fill a completed turn with no visible output.
func historyAnswer(last map[string]any) string {
	if !strings.EqualFold(text(last["role"]), "assistant") || len(taskList(last["tool_calls"])) > 0 || last["function_call"] != nil || text(last["parent_agent_run_id"]) != "" {
		return ""
	}
	if value, ok := last["content"].(string); ok {
		return value
	}
	var b strings.Builder
	for _, item := range taskList(last["content"]) {
		block := asBillingMap(item)
		if block["type"] == "tool_use" || block["type"] == "tool_call" {
			return ""
		}
		if strings.EqualFold(text(block["type"]), "text") {
			b.WriteString(text(block["text"]))
		}
	}
	return b.String()
}

func (s *taskStream) flushPreamble(drop, hideReason bool) {
	if !s.hold {
		return
	}
	if !drop {
		for _, ev := range s.preamble {
			if hideReason {
				ev.Reasoning = ""
			}
			if ev.Response != "" || ev.Reasoning != "" {
				s.pending = append(s.pending, ev)
				s.said = s.said || strings.TrimSpace(ev.Response) != ""
			}
		}
	}
	s.hold = false
	s.preamble = nil
	s.shown, s.reasoning = 0, 0
}
func (s *taskStream) stopTail() {
	if s.tail != nil {
		s.tail.Stop()
		s.tail = nil
	}
}
func (s *taskStream) end() error {
	s.stopTail()
	if !s.done {
		return io.ErrUnexpectedEOF
	}
	var calls, bare []any
	for _, c := range s.order {
		for k, v := range c.pieces {
			c.args[k] = v.String()
		}
		last := c.name == "ToolSearch" || c.name == "new_context"
		if last {
			if fn := s.tools.find(c.name, false); c.epoch == s.epoch && fn != nil && fn["name"] == c.name && taskFits(c.args, taskObject(fn["parameters"])) {
				bare = append(bare, map[string]any{"id": c.id, "type": "function", "function": map[string]any{"name": c.name, "arguments": taskJSON(c.args)}})
			}
			continue
		}
		name, args := s.tools.resolve(c.name, c.args)
		if name == "" {
			continue
		}
		call := map[string]any{"id": c.id, "type": "function", "function": map[string]any{"name": name, "arguments": taskJSON(args)}}
		if c.name == "Agent" || c.name == "SendMessage" {
			bare = append(bare, call)
		} else {
			calls = append(calls, call)
		}
	}
	if len(calls) == 0 {
		calls = bare
	}
	if len(calls) > 0 {
		raw, err := json.Marshal(calls)
		if err != nil {
			return err
		}
		s.pending = append(s.pending, &upstream.SOLOEvent{Event: "output", ToolCalls: raw})
		if s.finish != "length" {
			s.finish = "tool_calls"
		}
	} else if s.said && s.finish == "tool_calls" {
		// Text calls are restored later. Clients cannot answer discarded calls.
		s.finish = "stop"
	} else if !s.said {
		if s.finish != "" && s.finish != "stop" {
			return errTraeEmptyReply
		}
		var final map[string]any
		if len(s.tools) == 0 {
			final = lastTaskMessage(s.historyCandidate)
		} else {
			final = asBillingMap(s.historyCandidate)
		}
		answer := historyAnswer(final)
		if strings.TrimSpace(answer) == "" {
			return errTraeEmptyReply
		}
		s.pending = append(s.pending, &upstream.SOLOEvent{Event: "output", Response: answer})
	}
	s.historyCandidate = nil
	if s.usage != nil {
		s.pending = append(s.pending, &upstream.SOLOEvent{Event: "token_usage", Usage: s.usage})
	}
	if s.finish == "" {
		s.finish = "stop"
	}
	s.pending = append(s.pending, &upstream.SOLOEvent{Event: "done", FinishReason: s.finish})
	s.done = false
	return nil
}

func (r *eventReader) next() (*upstream.SOLOEvent, error) {
	if r.v5 != nil {
		e, err := r.v5.next()
		if e != nil && e.Event == "done" && r.observeFinish != nil {
			r.observeFinish(e.FinishReason)
		}
		return e, err
	}
	if r.task == nil {
		return r.readEvent()
	}
	for len(r.task.pending) == 0 {
		e, err := r.readEvent()
		if err != nil && r.task.ctx != nil && r.task.ctx.Err() != nil {
			r.task.stopTail()
			return nil, r.task.ctx.Err()
		}
		eof := errors.Is(err, io.ErrUnexpectedEOF) && r.scanner.Err() == nil
		tailClosed := err != nil && r.task.tailExpired.Load() && r.scanner.Err() != nil && len(r.data) == 0 && r.event == ""
		if eof || tailClosed {
			if err = r.task.end(); err != nil {
				return nil, err
			}
			break
		}
		if err != nil || e.Event == "error" {
			r.task.stopTail()
			return e, err
		}
		if e.Event != "" {
			return e, err
		}
	}
	e := r.task.pending[0]
	r.task.pending = r.task.pending[1:]
	if e.Event == "done" && r.observeFinish != nil {
		r.observeFinish(e.FinishReason)
	}
	return e, nil
}
