// Adapted from mmqz/cpa-multi-plugins, MIT; see NOTICE.md.
package upstream

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type SOLOEvent struct {
	Event        string          // metadata | timing_cost | output | extra_info | token_usage | done | error
	Response     string          // output: content 增量
	Reasoning    string          // output: 思考链增量
	ToolCalls    json.RawMessage // output: 工具调用（null 或对象/数组）
	Usage        map[string]any  // token_usage
	FinishReason string          // done
	ErrorCode    int64           // error
	PlanPresent  bool
	ExtraHint    string
	ErrorMessage string // error
}
type SOLOStreamError struct {
	ExtraHint   string
	PlanPresent bool
	Code        int64
	Msg         string
}

func (e *SOLOStreamError) Error() string {
	return fmt.Sprintf("solo error code=%d msg=%s", e.Code, e.Msg)
}

var soloPlanLimitCodes = map[int64]struct{}{1005: {}, 4008: {}}
var soloModelMismatchCodes = map[int64]struct{}{4001: {}}

func IsPlanLimitCode(code int64) bool {
	_, ok := soloPlanLimitCodes[code]
	return ok
}
func IsModelMismatchCode(code int64) bool {
	_, ok := soloModelMismatchCodes[code]
	return ok
}
func channelRefusal(message string) bool {
	return strings.Contains(strings.ToLower(message), "access_rejected [u002]")
}
func (e *SOLOStreamError) Kind() ErrKind {
	if e.Code == 4011 && channelRefusal(e.Msg) {
		return ErrChannelRejected
	}
	if e.Code == 429 || e.Code == 4011 {
		return ErrSoftRate
	}
	if e.Code == 401 {
		return ErrSessionDead
	}
	if e.Code == 4026 {
		return ErrContextWindow
	}
	if e.Code == 1005 && e.PlanPresent {
		return ErrModelPlan
	}
	if _, ok := soloPlanLimitCodes[e.Code]; ok {
		return ErrPlanLimit
	}
	if MsgIndicatesInputTooLarge(e.Msg) {
		return ErrInputTooLarge
	}
	if _, ok := soloModelMismatchCodes[e.Code]; ok {
		return ErrModelUnavailable
	}
	if e.Code >= 500 && e.Code <= 599 {
		return ErrServer
	}
	return ErrClient
}

func eventCode(v any) int64 {
	switch n := v.(type) {
	case float64:
		if n == float64(int64(n)) {
			return int64(n)
		}
	case string:
		if code, err := strconv.ParseInt(n, 10, 64); err == nil {
			return code
		}
	}
	return 0
}

func ParseSOLOLine(eventName, dataLine string) (*SOLOEvent, error) {
	ev := &SOLOEvent{Event: strings.TrimSpace(eventName)}
	if strings.TrimSpace(dataLine) == "" {
		return ev, nil
	}
	// A known control heartbeat may carry a JSON string. Do not extend this
	// exemption to output/error/done or accept malformed JSON as model text.
	if ev.Event == "progress_notice" {
		var heartbeat any
		if err := json.Unmarshal([]byte(dataLine), &heartbeat); err != nil {
			return nil, err
		}
		return ev, nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(dataLine), &raw); err != nil {
		return nil, err
	}
	var inner map[string]any
	if ev.Event == "" || ev.Event == "error" {
		inner, _ = raw["error"].(map[string]any)
		code := eventCode(raw["code"])
		if code == 0 {
			code = eventCode(raw["biz_code"])
		}
		if code == 0 {
			code = eventCode(inner["code"])
		}
		if ev.Event == "error" || code != 0 && code != 200 {
			ev.Event = "error"
			ev.ErrorCode = code
		}
	}
	switch ev.Event {
	case "output":
		if v, ok := raw["response"].(string); ok {
			ev.Response = v
		}
		if v, ok := raw["reasoning_content"].(string); ok {
			ev.Reasoning = v
		}
		if tc, ok := raw["tool_calls"]; ok {
			ev.ToolCalls, _ = json.Marshal(tc)
		}
	case "token_usage":
		// Trae uses zero for an unreported cache read, even on discounted turns.
		for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
			if details, ok := raw[key].(map[string]any); ok && details["cached_tokens"] == float64(0) {
				delete(details, "cached_tokens")
				if len(details) == 0 {
					delete(raw, key)
				}
			}
		}
		for _, key := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_cache_hit_tokens"} {
			if raw[key] == float64(0) {
				delete(raw, key)
			}
		}
		ev.Usage = raw
	case "extra_info":
		ev.Usage = raw
	case "done":
		if v, ok := raw["finish_reason"].(string); ok {
			ev.FinishReason = v
		}
	case "error":
		ev.PlanPresent = HasPlan([]byte(dataLine))
		ev.ExtraHint = extraHint(raw)
		if v, ok := raw["message"].(string); ok {
			ev.ErrorMessage = v
		}
		if ev.ErrorMessage == "" {
			ev.ErrorMessage, _ = raw["msg"].(string)
		}
		if ev.ErrorMessage == "" {
			ev.ErrorMessage, _ = inner["message"].(string)
		}
		if ev.ErrorMessage == "" {
			ev.ErrorMessage, _ = inner["msg"].(string)
		}
	}
	return ev, nil
}

var extraLabel = regexp.MustCompile("^[A-Za-z0-9_-]{1,32}$")

func RejectionHint(body []byte) string {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	return extraHint(doc)
}

// Never echo request data or arbitrary fields from a provider error.
func extraHint(doc map[string]any) string {
	nested, _ := doc["error"].(map[string]any)
	for _, obj := range []map[string]any{doc, nested} {
		for _, k := range []string{"message", "msg"} {
			if v, _ := obj[k].(string); strings.TrimSpace(v) != "" {
				return ""
			}
		}
	}
	extra := doc["extra"]
	if extra == nil {
		extra = nested["extra"]
	}
	if extra == nil {
		return ""
	}
	fields, _ := extra.(map[string]any)
	var parts []string
	for _, key := range []string{"code", "type", "reason", "plan", "status", "limit"} {
		switch v := fields[key].(type) {
		case float64:
			parts = append(parts, fmt.Sprintf("%s=%g", key, v))
		case string:
			lower := strings.ToLower(v)
			if extraLabel.MatchString(v) && !strings.Contains(lower, "bearer") && !strings.Contains(lower, "token") && !strings.Contains(lower, "secret") && !strings.HasPrefix(lower, "sk-") {
				parts = append(parts, key+"="+v)
			}
		}
	}
	if len(parts) == 0 {
		return "上游附加信息已隐藏"
	}
	return strings.Join(parts, "，")
}
