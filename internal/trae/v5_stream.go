// Trae CN generation and tool discovery adapted from magpie-community/plugins (MIT).
package trae

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

type v5Call struct {
	id, name string
	pieces   []string
	written  bool
}

type v5Turn struct {
	ctx            context.Context
	cancel         context.CancelFunc
	client         *http.Client
	url            string
	messageID      string
	identity       *auth.Auth
	continuation   map[string]any
	tools          taskTools
	check          func() error
	reader         *eventReader
	body           io.ReadCloser
	watch          *streamwatch.Watch
	history        []string
	contextID      string
	calls          map[string]*v5Call
	order          []*v5Call
	written        writtenTools
	size           int
	usage          map[string]any
	pending        []*upstream.SOLOEvent
	output         bool
	reasoned       bool
	refused        string
	continued      bool
	generating     bool
	completed      bool
	exchange       *v5Exchange
	historyBytes   int
	historyUpdated bool
	historySeen    map[string]bool

	billContinuation bool
	baseline         *settledRecord
}

func (v *v5Turn) canReplay() bool {
	return !v.completed && v.usage == nil && !v.continued && !v.output && !v.reasoned && len(v.order) == 0
}

func (v *v5Turn) closeBody() {
	if v.watch != nil {
		v.watch.Close()
		v.watch = nil
	}
	if v.body != nil {
		v.body.Close()
		v.body = nil
	}
}

func (v *v5Turn) open(payload map[string]any) (int, http.Header, []byte, error) {
	v.closeBody()
	req, err := agentRequest(v.identity, v.url, payload, time.Now())
	if err != nil {
		return 0, nil, nil, err
	}
	if err = v.check(); err != nil {
		return 0, nil, nil, err
	}
	streamwatch.StartAttempt(v.ctx)
	v.generating = true
	resp, err := v.client.Do(req.WithContext(v.ctx))
	streamwatch.AttemptHTTP(v.ctx, resp)
	if err != nil {
		return 0, nil, nil, err
	}
	if resp.StatusCode/100 != 2 || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		v.generating = false
		raw, err := streamwatch.ReadAndCloseErrorBody(v.ctx, resp.Body)
		if err == nil && resp.StatusCode/100 == 2 && upstream.BusinessCode(raw) == 0 {
			err = errTraeEmptyReply
		}
		return resp.StatusCode, resp.Header, raw, err
	}
	v.body = resp.Body
	v.watch = streamwatch.NewWatch(resp.Body, v.ctx, 120*time.Second, 0)
	// Heartbeats and progress notices do not refresh the generation deadline.
	v.reader = newEvents(streamwatch.LimitReader(v.ctx, resp.Body))
	v.reader.v5 = v
	v.calls = map[string]*v5Call{}
	v.order = nil
	v.written = writtenTools{}
	v.refused = ""
	return resp.StatusCode, resp.Header, nil, nil
}

var v5ToolRefusal = regexp.MustCompile("(?i)not available in given tool list")
var v5StatusName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)

func (v *v5Turn) parse(name, data string) (*upstream.SOLOEvent, error) {
	e := &upstream.SOLOEvent{}
	if name == "progress_notice" || data == "[DONE]" {
		return e, nil
	}
	var d map[string]any
	if err := jsonutil.UnmarshalPayload([]byte(data), &d); err != nil {
		if name == "error" {
			return &upstream.SOLOEvent{Event: "error"}, nil
		}
		if name == "" || name == "output_text_delta" || name == "reasoning_delta" || name == "tool_call_delta" || name == "request_completion" {
			return nil, err
		}
		return e, nil
	}
	if name == "" {
		name = taskField(d, "event", "type")
		if name == "" && (d["code"] != nil || d["error"] != nil) {
			name = "error"
		}
	}
	if text(d["parent_agent_run_id"]) != "" && name != "error" && name != "token_usage" {
		return e, nil
	}
	switch name {
	case "context_config":
		if v.contextID == "" {
			v.contextID = text(d["context_id"])
		}
	case "history":
		history := asBillingMap(d["history"])
		replaced := taskList(d["replaces_history_ids"])
		if replaced == nil {
			replaced = taskList(history["replaces_history_ids"])
		}
		if len(replaced) > 0 {
			for _, raw := range replaced {
				delete(v.historySeen, text(raw))
			}
			kept := v.history[:0]
			for _, id := range v.history {
				if v.historySeen[id] {
					kept = append(kept, id)
				} else {
					v.historyBytes -= len(id)
				}
			}
			clear(v.history[len(kept):])
			v.history = kept
		}
		src := strings.TrimSpace(text(history["source"]))
		if len(v.tools) != 0 && v.refused == "" && src != "" && history["messages"] != nil &&
			v5ToolRefusal.MatchString(data) && v5ToolRefusal.MatchString(taskJSON(history["messages"])) {
			v.refused = src
		}
		if id := text(history["history_id"]); id != "" && !v.historySeen[id] {
			if v.historySeen == nil {
				v.historySeen = map[string]bool{}
			}
			v.historySeen[id] = true
			if len(v.history) >= 4096 || v.size+v.historyBytes+len(id) > streamwatch.DefaultMaxEventBytes {
				return nil, streamwatch.ErrSSEEventTooLarge
			}
			v.historyUpdated = true
			v.historyBytes += len(id)
			v.history = append(v.history, id)
		}
	case "error":
		v.generating = false
		e.Event = "error"
		if detail := asBillingMap(d["error"]); detail != nil {
			if d["code"] == nil {
				d["code"] = detail["code"]
			}
			if d["message"] == nil {
				d["message"] = detail["message"]
			}
		}
		if n := billingField(d, "code", "biz_code"); n != nil {
			e.ErrorCode = int64(*n)
		}
		e.ErrorMessage = taskField(d, "message", "msg", "error")
		e.PlanPresent = upstream.HasPlan([]byte(data))
	case "output_text_delta", "reasoning_delta":
		if delta := text(d["delta"]); delta != "" {
			v.watch.Touch()
			e.Event = "output"
			if name == "reasoning_delta" {
				e.Reasoning = delta
				v.reasoned = true
			} else {
				response, err := v.readWritten(delta, false)
				if err != nil {
					return nil, err
				}
				e.Response = response
				if response == "" {
					e.Event = ""
				}
			}
		}
	case "token_usage":
		v.watch.Touch()
		v.addUsage(d)
	case "tool_call_delta":
		if d["require_local_execution"] == false {
			return e, nil
		}
		v.size += len(data)
		if v.size+v.historyBytes > streamwatch.DefaultMaxEventBytes {
			return nil, streamwatch.ErrSSEEventTooLarge
		}
		v.watch.Touch()
		id := taskField(d, "tool_call_id", "id")
		index := "index:" + fmt.Sprint(d["index"])
		var c *v5Call
		if id != "" {
			c = v.calls["id:"+id]
		}
		if c == nil && (id == "" || d["index"] != nil) {
			c = v.calls[index]
			if c != nil && id != "" && c.id != "" && c.id != id {
				c = nil
			}
		}
		if c == nil {
			if len(v.order) >= 1024 {
				return nil, streamwatch.ErrSSEEventTooLarge
			}
			c = &v5Call{}
			v.order = append(v.order, c)
		}
		if id != "" {
			c.id, v.calls["id:"+id] = id, c
		}
		if id == "" || d["index"] != nil {
			v.calls[index] = c
		}
		if tool := text(d["tool_name"]); tool != "" {
			c.name = tool
		}
		if piece := text(d["arguments_delta"]); piece != "" {
			c.pieces = append(c.pieces, piece)
		}
	case "request_completion":
		v.generating = false
		e.Event = "completion"
		e.FinishReason = taskField(d, "finish_reason", "stop_reason")
		switch e.FinishReason {
		case "", "end_turn":
			e.FinishReason = "stop"
		case "max_tokens":
			e.FinishReason = "length"
		case "tool_use":
			e.FinishReason = "tool_calls"
		}
		if status := text(d["status"]); status != "" && status != "completed" && e.FinishReason != "length" && e.FinishReason != "content_filter" {
			if !v5StatusName.MatchString(status) {
				status = "unknown"
			}
			httpStatus, kind, message := 502, "upstream_error", "Trae v5 本轮终止，状态："+status
			if status == "compaction_required" {
				httpStatus, kind, message = 400, "context_length_exceeded", "Trae 上下文已满，请缩短历史或开启新会话"
			}
			err := provider.NewAPIError(httpStatus, message, kind)
			err.Body["error"].(map[string]any)["code"] = "V5_" + strings.ToUpper(status)
			return nil, err
		}
	}
	return e, nil
}

func (v *v5Turn) addUsage(d map[string]any) {
	p, c := number(d["prompt_tokens"]), number(d["completion_tokens"])
	if p == 0 && c == 0 {
		return
	}
	if v.usage == nil {
		v.usage = map[string]any{"prompt_tokens": p}
		for _, key := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
			if n := number(d[key]); n > 0 {
				v.usage[key] = n
			}
		}
	}
	u := v.usage
	u["completion_tokens"] = number(u["completion_tokens"]) + c
	u["total_tokens"] = number(u["prompt_tokens"]) + number(u["completion_tokens"])
	if n := number(d["reasoning_tokens"]); n > 0 {
		u["completion_tokens_details"] = map[string]any{"reasoning_tokens": number(asBillingMap(u["completion_tokens_details"])["reasoning_tokens"]) + n}
	}
}

func (v *v5Turn) next() (*upstream.SOLOEvent, error) {
	for len(v.pending) == 0 {
		e, err := v.reader.readEvent()
		if err != nil {
			if v.ctx.Err() != nil {
				return nil, v.ctx.Err()
			}
			if v.watch.Err() != nil {
				return nil, provider.NewAPIError(400, "Trae 当前模型长时间未返回有效内容，请换用其他模型", "upstream_timeout")
			}
			return nil, err
		}
		switch e.Event {
		case "output", "error":
			return e, nil
		case "completion":
			if err := v.complete(e.FinishReason); err != nil {
				return nil, err
			}
		}
	}
	e := v.pending[0]
	v.pending = v.pending[1:]
	return e, nil
}

func (v *v5Turn) readWritten(delta string, final bool) (string, error) {
	response, calls, err := v.written.feed(delta, final, v.tools)
	if err != nil {
		return "", err
	}
	for _, c := range calls {
		args := taskJSON(c.args)
		v.size += len(args) + len(c.name)
		if len(v.order) >= 1024 || v.size+v.historyBytes > streamwatch.DefaultMaxEventBytes {
			return "", streamwatch.ErrSSEEventTooLarge
		}
		v.order = append(v.order, &v5Call{name: c.name, pieces: []string{args}, written: true})
	}
	if response != "" {
		if v.exchange != nil {
			io.WriteString(v.exchange.output, response)
		}
		v.output = v.output || strings.TrimSpace(response) != ""
	}
	return response, nil
}

func (v *v5Turn) complete(finish string) error {
	tail, err := v.readWritten("", true)
	if err != nil {
		return err
	}
	if tail != "" {
		v.pending = append(v.pending, &upstream.SOLOEvent{Event: "output", Response: tail})
	}
	var calls, searches []any
	var writtenSearch []any
	dropped := false
	for _, call := range v.order {
		if call.id == "" {
			call.id = "call_" + randomID()[:24]
		}
		if v.tools.placeholder(call.name) {
			dropped = true
			continue
		}
		args, err := call.arguments()
		if err != nil {
			return err
		}
		name, args := v.tools.unwrapCall(call.name, args, "toolName", "tool_name", "name")
		name, args = v.tools.repairToolName(name, args)
		if name == "" || v.tools.placeholder(name) {
			dropped = true
			continue
		}
		if args == nil {
			return errors.New("Trae 工具参数无效")
		}
		if name == "ToolSearch" && !v.tools.ownsCall(name, args, "tool_names", "names", "tool_name") {
			if call.written {
				writtenSearch = append(writtenSearch, searchNames(args)...)
			} else {
				searches = append(searches, map[string]any{"tool_call_id": call.id, "tool_name": call.name, "status": "success", "content": v.tools.search(args), "is_truncated": false})
			}
			continue
		}
		fn := v.tools.find(name, false)
		if fn == nil && call.written && !taskInternal(call.name) {
			fn = map[string]any{"name": name}
		}
		if fn == nil {
			if call.name == "DeferExecuteTool" {
				return errors.New("Trae 请求了客户端未声明的工具")
			}
			continue
		}
		encoded := taskJSON(args)
		if call.written {
			// Text calls have no upstream ID to continue against.
			if v.exchange != nil {
				v.exchange.next.count = 0
			}
		} else {
			v.rememberTool(call, text(fn["name"]), encoded)
		}
		calls = append(calls, map[string]any{"id": call.id, "type": "function", "function": map[string]string{"name": text(fn["name"]), "arguments": encoded}})
	}
	if dropped {
		if v.exchange != nil {
			v.exchange.next.count = 0
		}
		if len(calls) == 0 && len(searches) == 0 && len(writtenSearch) == 0 && finish == "tool_calls" {
			if !v.output {
				return errTraeEmptyReply
			}
			finish = "stop"
		}
	}
	if len(calls) == 0 && finish == "tool_calls" && len(searches) > 0 {
		if v.contextID == "" {
			return errors.New("Trae 工具查询缺少上下文")
		}
		return v.resume(map[string]any{"tool_results": map[string]any{"results": searches, "materials": map[string]any{"goal": map[string]int{"reason": 4}, "session_initial_items": nil}}})
	}
	if len(calls) == 0 && len(writtenSearch) > 0 && (finish == "stop" || finish == "tool_calls") {
		if v.contextID == "" {
			return errors.New("Trae 工具查询缺少上下文")
		}
		return v.followUp(v.tools.search(map[string]any{"tool_names": writtenSearch}) + "\n\nThis answers the ToolSearch call you wrote in the text of your reply. A call written as text is not run: make the next one as a real tool call, DeferExecuteTool with \"toolName\" and \"params\".")
	}
	if len(calls) == 0 && v.contextID != "" && (finish == "stop" || finish == "tool_calls") {
		if finish == "tool_calls" && len(v.order) > 0 {
			return errors.New("Trae 返回了未声明或不完整的工具调用")
		}
		if len(v.tools) > 0 && (finish == "tool_calls" || v.refused != "" && !v.output) {
			if fn := v.tools.find(v.refused, false); fn != nil {
				name, _ := json.Marshal(fn["name"])
				return v.followUp(fmt.Sprintf(`Your previous turn called the tool %s directly by its bare name and the call was refused. Every tool call in this session goes through ToolSearch first and then DeferExecuteTool. Make the call now in exactly that form: ToolSearch({"tool_names":[%s]}) and then DeferExecuteTool({"toolName":%s,"params":{<arguments of the tool>}}).`, fn["name"], name, name))
			}
			return v.followUp(`Your previous turn ended as a tool call turn without a tool call being made. Every tool call in this session goes through ToolSearch first and then DeferExecuteTool. If the task needs a tool, make the call now in exactly that form: ToolSearch({"tool_names":["<ToolName>"]}) and then DeferExecuteTool({"toolName":"<ToolName>","params":{<arguments of the tool>}}).`)
		}
		if finish == "stop" && !v.output && v.reasoned {
			return v.followUp("Your previous reply ended after reasoning only, before you wrote any answer or made any tool call. Do not start your reasoning over: keep it short and write the answer or make the tool call directly now.")
		}
	}
	if len(calls) > 0 {
		raw, err := json.Marshal(calls)
		if err != nil {
			return err
		}
		v.pending = append(v.pending, &upstream.SOLOEvent{Event: "output", ToolCalls: raw})
		if finish != "length" && finish != "content_filter" {
			finish = "tool_calls"
		}
	} else if finish == "tool_calls" {
		return errors.New("Trae 返回了未声明或不完整的工具调用")
	} else if !v.output && finish == "stop" {
		return errTraeEmptyReply
	}
	if v.usage != nil {
		v.pending = append(v.pending, &upstream.SOLOEvent{Event: "token_usage", Usage: v.usage})
	}
	v.completed = true
	v.pending = append(v.pending, &upstream.SOLOEvent{Event: "done", FinishReason: finish})
	return nil
}

func (v *v5Turn) followUp(message string) error {
	return v.resume(map[string]any{"user_message": map[string]any{"messages": []any{map[string]string{"type": "text", "text_content": message}}}})
}

func (v *v5Turn) resume(input map[string]any) error {
	next := v.continuation
	next["context_id"], next["history_id_list"], next["input"] = v.contextID, v.history, input
	v.continued = true
	status, _, raw, err := v.open(next)
	delete(next, "input")
	if err != nil {
		return err
	}
	if raw != nil || status/100 != 2 {
		return rejectionError(upstream.Classify(status, string(raw)), status, upstream.BusinessCode(raw))
	}
	return nil
}
