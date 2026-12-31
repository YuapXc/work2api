package upstream

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"work2api/internal/core/protocol"
	"work2api/internal/streamwatch"
)

type BusinessFault struct{ Code, Message string }

var offlineModelMessage = regexp.MustCompile(`(?i)\bmodel \[([^\]\s]{1,200})\] is offline since [^\s()]{1,40}(?:\s*\(replacement:\s*([^\s()]{1,200})\))?`)

func OfflineModel(raw []byte) (model, replacement string, offline bool) {
	if len(raw) > 1<<20 {
		return "", "", false
	}
	fault := ParseBusinessFault(raw)
	match := offlineModelMessage.FindStringSubmatch(fault.Message)
	if match == nil {
		var envelope struct {
			Message string          `json:"message"`
			Msg     string          `json:"msg"`
			Error   json.RawMessage `json:"error"`
			Data    json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &envelope); err == nil {
			for _, candidate := range []string{envelope.Message, envelope.Msg} {
				if match = offlineModelMessage.FindStringSubmatch(candidate); match != nil {
					break
				}
			}
			for _, nested := range []json.RawMessage{envelope.Error, envelope.Data} {
				if match != nil {
					break
				}
				var candidate string
				if json.Unmarshal(nested, &candidate) != nil {
					var detail struct{ Message, Msg string }
					_ = json.Unmarshal(nested, &detail)
					candidate = detail.Message + " " + detail.Msg
				}
				match = offlineModelMessage.FindStringSubmatch(candidate)
			}
		} else if body := strings.TrimSpace(string(raw)); strings.HasPrefix(strings.ToLower(body), "model [") {
			match = offlineModelMessage.FindStringSubmatch(body)
		}
	}
	if match != nil {
		return match[1], match[2], true
	}
	return "", "", fault.Code == "11166"
}

// Only explicit error fields and known envelopes are traversed, never arbitrary
// prose, request messages, tool arguments or user-controlled numeric substrings.
func ParseBusinessFault(raw []byte) BusinessFault {
	if len(raw) > 1<<20 {
		return BusinessFault{}
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return BusinessFault{}
	}
	budget := 64
	var walk func(any, int) BusinessFault
	walk = func(value any, depth int) BusinessFault {
		if depth > 8 || budget <= 0 {
			return BusinessFault{}
		}
		budget--
		if text, ok := value.(string); ok {
			if len(text) > 64<<10 || !strings.HasPrefix(strings.TrimSpace(text), "{") {
				return BusinessFault{}
			}
			var next any
			if json.Unmarshal([]byte(text), &next) != nil {
				return BusinessFault{}
			}
			return walk(next, depth+1)
		}
		node, ok := value.(map[string]any)
		if !ok {
			return BusinessFault{}
		}
		normal := make(map[string]any, len(node))
		for key, v := range node {
			normal[strings.ToLower(key)] = v
		}
		message, _ := normal["msg"].(string)
		if message == "" {
			message, _ = normal["message"].(string)
		}
		fallback := BusinessFault{}
		for _, key := range []string{"error", "detail", "details", "cause", "data"} {
			found := walk(normal[key], depth+1)
			if found.Code != "" {
				if found.Message == "" {
					found.Message = message
				}
				if n, e := strconv.Atoi(found.Code); e == nil && n >= 400 && n <= 599 {
					fallback = found
					continue
				}
				return found
			}
		}
		for _, key := range []string{"internal_code", "code", "errcode", "error_code"} {
			code := ""
			switch v := normal[key].(type) {
			case string:
				code = strings.TrimSpace(v)
			case float64:
				if n := int64(v); v == float64(n) {
					code = strconv.FormatInt(n, 10)
				}
			}
			if code == "11-128" {
				code = "11128"
			}
			if n, e := strconv.Atoi(code); e == nil && n > 0 {
				if n >= 400 && n <= 599 && fallback.Code != "" {
					return fallback
				}
				return BusinessFault{Code: code, Message: message}
			}
		}
		return fallback
	}
	return walk(value, 0)
}

func (e *UpstreamError) Normalized() *UpstreamError {
	status := e.StatusCode
	fault := ParseBusinessFault(e.Raw)
	switch fault.Code {
	case "11101", "11133", "11135", "11150", "11151", "11153", "11159", "11166":
		status = 400
	case "11158":
		if e.HTTPStatus == 200 || status == 200 {
			status = 400
		}
	case "11128":
		if status != 403 && status != 429 && (status < 500 || e.HTTPStatus == 200) {
			status = 400
		}
	case "11102":
		if status != 404 {
			status = 400
		}
	case "11115":
		if status != 413 && status != 404 {
			status = 400
		}
	case "12153":
		status = 401
	case "11140":
		status = 403
		message := strings.TrimRight(strings.TrimSpace(fault.Message), ".")
		if strings.EqualFold(message, "The model provider is rate-limiting requests") {
			status = 429
		} else if (e.HTTPStatus == 401 || e.StatusCode == 401) && (strings.EqualFold(message, "token expired") || strings.Contains(strings.ToLower(e.Header.Get("WWW-Authenticate")), "invalid_token")) {
			status = 401
		}
	case "14017":
		status = 403
	case "6004":
		status = 429
	case "14018":
		if status != 429 {
			status = 402
		}
	default:
		if n, err := strconv.Atoi(fault.Code); err == nil && n >= 400 && n <= 599 && status >= 500 {
			status = n
		}
	}
	if status >= 400 && status != 400 && strings.Contains(strings.ToLower(string(e.Raw)), "is offline since") {
		if _, _, offline := OfflineModel(e.Raw); offline {
			status = 400
		}
	}
	if status == e.StatusCode {
		return e
	}
	copy := *e
	copy.StatusCode = status
	if copy.HTTPStatus == 0 {
		copy.HTTPStatus = e.StatusCode
	}
	return &copy
}

// ValidateChoiceCount reflects the single-response contract of our three adapters.
// n counts alternative answers to one request, not concurrent agent requests.
func ValidateChoiceCount(body map[string]any) error {
	if n, exists := body["n"]; exists {
		if count, ok := toInt(n); !ok || count != 1 {
			return invalidStream("WorkBuddy 仅支持 n=1；并行 Agent 请分别发送独立请求")
		}
	}
	return nil
}

type streamedTool struct {
	id, name string
	args     strings.Builder
}

// completionState validates before terminal events reach protocol adapters.
// Normal argument fragments remain untouched; only the complete JSON is checked.
type completionState struct {
	kept           streamwatch.ReplyBudget
	argumentsGuard protocol.ToolArgumentGuard
	toolIndexes    protocol.ToolCallIndexes
	seen, content  bool
	finish         string
	tools          map[int]*streamedTool
}

func (s *completionState) observe(chunk map[string]any) error {
	if chunk == nil {
		return invalidStream("上游响应不是 JSON 对象")
	}
	if chunk["error"] != nil || !codeOK(chunk["code"]) || !codeOK(chunk["errCode"]) || !codeOK(chunk["error_code"]) {
		raw, _ := json.Marshal(chunk)
		return (&UpstreamError{StatusCode: 502, HTTPStatus: 200, Raw: raw}).Normalized()
	}
	if usage := chunk["usage"]; usage != nil {
		if _, ok := usage.(map[string]any); !ok {
			return invalidStream("上游 usage 格式无效")
		}
	}
	choices, ok := chunk["choices"].([]any)
	if !ok || len(choices) > 1 || (len(choices) == 0 && chunk["usage"] == nil) {
		raw, _ := json.Marshal(chunk)
		if ParseBusinessFault(raw).Code != "" {
			return (&UpstreamError{StatusCode: 502, HTTPStatus: 200, Raw: raw}).Normalized()
		}
		return invalidStream("上游 choices 格式不符合单回复协议")
	}
	if len(choices) == 0 {
		return nil // A final usage-only chunk is valid, including after finish.
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return invalidStream("上游 choice 格式无效")
	}
	if index, exists := choice["index"]; exists {
		if i, ok := toInt(index); !ok || i != 0 {
			return invalidStream("上游回复 index 无效")
		}
	}
	delta, ok := choice["delta"].(map[string]any)
	if !ok {
		return invalidStream("上游 delta 格式无效")
	}
	finish := ""
	if v := choice["finish_reason"]; v != nil {
		var ok bool
		finish, ok = v.(string)
		if !ok {
			return invalidStream("上游结束原因格式无效")
		}
	}
	switch strings.ToLower(strings.TrimSpace(finish)) {
	case "error", "failed", "failure", "network_error", "server_error":
		raw, _ := json.Marshal(map[string]any{"error": map[string]any{"message": "上游模型以失败状态结束回复", "type": "upstream_error"}})
		return &UpstreamError{StatusCode: 502, Raw: raw}
	}
	if s.finish != "" {
		if (finish != "" && finish != s.finish) || HasOutput(chunk) {
			return invalidStream("上游在回复结束后继续发送内容")
		}
		return nil
	}
	s.seen = true
	if s.argumentsGuard.Chat(chunk) {
		e := invalidStream(protocol.ErrToolArgumentsLoop.Error())
		e.ToolArgumentsLoop = true
		return e
	}
	for _, key := range []string{"content", "reasoning_content", "refusal"} {
		if v := delta[key]; v != nil {
			text, ok := v.(string)
			if !ok {
				return invalidStream("上游内容增量格式无效")
			}
			s.content = s.content || text != ""
		}
	}
	if v := delta["tool_calls"]; v != nil {
		calls, ok := v.([]any)
		if !ok {
			return invalidStream("上游工具调用格式无效")
		}
		for _, v := range calls {
			call, ok := v.(map[string]any)
			if !ok {
				return invalidStream("上游工具增量格式无效")
			}
			index, ok := toInt(call["index"])
			if !ok || index < 0 || index >= 1024 {
				return invalidStream("上游工具 index 无效")
			}
			if s.tools == nil {
				s.tools = map[int]*streamedTool{}
			}
			t := s.tools[index]
			if t == nil {
				t = &streamedTool{}
				s.tools[index] = t
			}
			if v := call["type"]; v != nil && v != "" && v != "function" {
				return invalidStream("上游工具类型不受支持")
			}
			if err := stableToolField(call["id"], &t.id); err != nil {
				return err
			}
			if v := call["function"]; v != nil {
				fn, ok := v.(map[string]any)
				if !ok {
					return invalidStream("上游 function 格式无效")
				}
				if err := stableToolField(fn["name"], &t.name); err != nil {
					return err
				}
				if v := fn["arguments"]; v != nil {
					args, ok := v.(string)
					if !ok {
						return invalidStream("上游工具参数增量不是字符串")
					}
					if err := s.kept.Keep(len(args), 0, 0); err != nil {
						return err
					}
					t.args.WriteString(args)
				}
			}
		}
	}
	s.finish = finish
	if finish != "" {
		return s.complete(false)
	}
	return nil
}

func stableToolField(v any, dst *string) error {
	if v == nil {
		return nil
	}
	text, ok := v.(string)
	if !ok || (*dst != "" && text != "" && *dst != text) {
		return invalidStream("上游工具标识发生变化或格式无效")
	}
	if text != "" {
		*dst = text
	}
	return nil
}

func (s *completionState) complete(allowToolFinish bool) error {
	if !s.seen {
		return invalidStream("上游没有返回模型回复")
	}
	if s.finish == "length" || s.finish == "content_filter" {
		return nil // Truncation/filtering is not a complete executable tool call.
	}
	if s.finish == "" && (!allowToolFinish || len(s.tools) == 0) {
		return invalidStream("上游流缺少结束原因，结果可能不完整")
	}
	if s.finish == "tool_calls" && len(s.tools) == 0 {
		return invalidStream("上游声明工具结束但未提供工具调用")
	}
	if len(s.tools) > 0 {
		if s.finish != "" && s.finish != "tool_calls" {
			return invalidStream("上游工具调用与结束原因不一致")
		}
		ids := map[string]bool{}
		for _, t := range s.tools {
			var args map[string]any
			if t.id == "" || t.name == "" || ids[t.id] || json.Unmarshal([]byte(t.args.String()), &args) != nil || args == nil {
				return invalidStream("上游工具调用不完整或参数不是有效 JSON 对象")
			}
			ids[t.id] = true
		}
	} else if !s.content {
		return invalidStream("上游没有正文、思考或工具调用")
	}
	return nil
}

// HasOutput distinguishes response-bearing deltas from role/usage preambles.
// Unknown extensions are conservatively output, so they are never replayed.
func HasOutput(chunk map[string]any) bool {
	if event, ok := chunk[NativeEvent].(map[string]any); ok {
		switch event["type"] {
		case "content_block_start":
			block, _ := event["content_block"].(map[string]any)
			for _, key := range []string{"text", "thinking", "signature", "data", "name"} {
				if value, _ := block[key].(string); value != "" && (key != "text" || strings.TrimSpace(value) != "") {
					return true
				}
			}
		case "content_block_delta":
			delta, _ := event["delta"].(map[string]any)
			for _, key := range []string{"text", "thinking", "signature", "partial_json"} {
				if value, _ := delta[key].(string); value != "" && (key != "text" || strings.TrimSpace(value) != "") {
					return true
				}
			}
		}
	}
	choices, _ := chunk["choices"].([]any)
	for _, v := range choices {
		choice, _ := v.(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		for key, value := range delta {
			if text, ok := value.(string); ok && key == "content" && strings.TrimSpace(text) == "" {
				continue
			}
			if key == "role" || empty(value) {
				continue
			}
			if key == "function_call" {
				if f, ok := value.(map[string]any); ok && empty(f["name"]) && empty(f["arguments"]) && len(f) <= 2 {
					continue
				}
			}
			return true
		}
	}
	return false
}
