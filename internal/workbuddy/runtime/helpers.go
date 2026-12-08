// Package app wires the shared HTTP surface: the three OpenAI/Anthropic
// inference endpoints and the /admin/* management API. Ported from
// workbuddy_one/app.py (single-user all-in-one; multi-user portal deferred).
package runtime

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"work2api/internal/workbuddy/upstream"
)

// Cooldown durations (seconds) used outside the error classifier (token-refresh
// failure, mid-stream break, non-HTTP errors). Status-based cooldown selection
// now lives in the error classifier (errclass.go).
const (
	CooldownSoft = 60.0
	CooldownHard = 1800.0

	// SessionStickyMaxCooldown bounds how much residual account cooldown still
	// counts as "usable now" for both session-sticky reuse and the final pick
	// guard: an account cooling down for <= this many seconds is treated as
	// immediately serviceable, anything more means the pool is rate-limited.
	SessionStickyMaxCooldown = 30.0
)

var LimitResetRe = regexp.MustCompile(`(?i)(20\d{2}-\d{2}-\d{2}\s+\d{2}:\d{2}:\d{2})\s*UTC\+8`)

// DailyModelLimit detects the upstream per-day model limit (code=6004) and
// returns its explicit UTC+8 reset time.
func DailyModelLimit(raw []byte, now float64) (float64, string, bool) {
	fault := upstream.ParseBusinessFault(raw)
	if fault.Code != "6004" {
		return 0, "", false
	}
	message := fault.Message
	m := LimitResetRe.FindStringSubmatch(message)
	if m == nil {
		return 0, "", false
	}
	loc := time.FixedZone("UTC+8", 8*3600)
	t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1], loc)
	if err != nil {
		return 0, "", false
	}
	reset := float64(t.Unix())
	if now == 0 {
		now = float64(time.Now().UnixNano()) / 1e9
	}
	if reset <= now || reset > now+48*3600 {
		return 0, "", false
	}
	return reset, message, true
}

// UpstreamErrorText extracts a searchable error summary for usage logs.
func UpstreamErrorText(status int, raw []byte) string {
	if detail := workBuddyErrorDetail(raw); detail != nil {
		code, _ := detail["code"].(int)
		return "HTTP " + Itoa(status) + " code=" + Itoa(code) + " " + ToStr(detail["message"])
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) == nil {
		code := data["code"]
		msg := data["msg"]
		if msg == nil {
			msg = data["message"]
		}
		if code != nil || msg != nil {
			return strings.TrimSpace("HTTP " + Itoa(status) + " code=" + OrDash(code) + " " + ToStr(msg))
		}
	}
	return "HTTP " + Itoa(status)
}

// ParseModelAliases parses "alias=real" lines.
func ParseModelAliases(raw string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.Contains(line, "=") {
			continue
		}
		alias, real, _ := strings.Cut(line, "=")
		alias, real = strings.TrimSpace(alias), strings.TrimSpace(real)
		if alias != "" && real != "" {
			out[alias] = real
		}
	}
	return out
}

func JsonError(status int, message string) string {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": message, "type": "upstream_error", "code": status}})
	return string(b)
}

// ErrAnthropic formats an Anthropic-style SSE error event.
func ErrAnthropic(status int, message string) string {
	b, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "upstream_error", "message": message},
	})
	return "event: error\ndata: " + string(b) + "\n\n"
}

// SafeErr builds an error detail body from a raw upstream error.
func SafeErr(raw []byte, status int) map[string]any {
	if len(raw) > 1<<20 {
		return errBody(status, "WorkBuddy 上游错误详情过大", "upstream_error").Body
	}
	if status >= 400 && (bytes.Contains(raw, []byte("11166")) || bytes.Contains(bytes.ToLower(raw), []byte("is offline since"))) {
		if model, replacement, offline := upstream.OfflineModel(raw); offline {
			detail := workBuddyErrorDetail(raw)
			if detail == nil {
				detail = map[string]any{"message": "WorkBuddy 已下线模型 " + model}
			}
			if code, ok := detail["code"]; ok {
				detail["upstream_code"] = code
			}
			detail["type"], detail["code"] = "invalid_request_error", "model_not_found"
			detail["reason"] = "model_offline"
			if replacement != "" {
				detail["replacement"] = replacement
				if !strings.Contains(ToStr(detail["message"]), replacement) {
					detail["message"] = ToStr(detail["message"]) + "。上游建议改用 " + replacement
				}
			}
			return map[string]any{"error": detail}
		}
	}
	if detail := workBuddyErrorDetail(raw); detail != nil {
		if detail["code"] == nil {
			detail["code"] = status
		}
		return map[string]any{"error": detail}
	}
	var data any
	if json.Unmarshal(raw, &data) == nil {
		if m, ok := data.(map[string]any); ok {
			if _, has := m["error"]; has {
				return m
			}
		}
	}
	msg := string(raw)
	if msg == "" {
		msg = "upstream error"
	}
	return map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error", "code": status}}
}

func workBuddyErrorDetail(raw []byte) map[string]any {
	if len(raw) > 1<<20 {
		return nil
	}
	fault := upstream.ParseBusinessFault(raw)
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return nil
	}
	inner, _ := root["error"].(map[string]any)
	data, _ := root["data"].(map[string]any)
	innerData, _ := inner["data"].(map[string]any)
	extra, _ := root["extError"].(map[string]any)
	for _, obj := range []map[string]any{inner, innerData, data} {
		if extra == nil {
			extra, _ = obj["extError"].(map[string]any)
		}
	}
	if fault.Code == "" && extra == nil {
		return nil
	}
	clip := func(value any) string {
		s := strings.Join(strings.Fields(ToStr(value)), " ")
		if chars := []rune(s); len(chars) > 300 {
			return string(chars[:300]) + "…"
		}
		return s
	}
	message := clip(fault.Message)
	if message == "" {
		for _, v := range []any{inner["message"], innerData["msg"], root["msg"], root["message"], data["msg"]} {
			if message = clip(v); message != "" {
				break
			}
		}
	}
	if message == "" {
		message = "WorkBuddy 上游拒绝请求"
	}
	reason, _ := extra["message"].(string)
	parameter, _ := extra["param"].(string)
	said, param := clip(reason), clip(parameter)
	if said != "" && strings.Contains(strings.ToLower(message), strings.ToLower(said)) {
		said = ""
	}
	if said != "" {
		message += "：" + said
	}
	var fields []string
	if param != "" {
		fields = append(fields, "参数 "+param)
	}
	if (said != "" || param != "") && clip(extra["code"]) != "" && clip(extra["code"]) != fault.Code {
		fields = append(fields, "模型侧错误码 "+clip(extra["code"]))
	}
	if len(fields) > 0 {
		message += "（" + strings.Join(fields, "，") + "）"
	}
	typ, _ := inner["type"].(string)
	if typ == "" {
		typ = "upstream_error"
	}
	detail := map[string]any{"message": message, "type": typ}
	if code, err := strconv.Atoi(fault.Code); err == nil {
		detail["code"] = code
	}
	for _, obj := range []map[string]any{root, inner, innerData, data} {
		for _, name := range []string{"requestId", "request_id"} {
			if id, ok := obj[name].(string); ok && strings.TrimSpace(id) != "" {
				detail["request_id"] = clip(id)
				return detail
			}
		}
	}
	return detail
}

// ConvUsage maps converter usage (prompt/completion or input/output) to a
// usage map for logging.
func ConvUsage(u map[string]any) map[string]any { return u }

func ToStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return Itoa(int(x))
		}
	}
	return ""
}

func OrDash(v any) string {
	s := ToStr(v)
	if s == "" {
		return "-"
	}
	return s
}

func Itoa(n int) string {
	return strconv.Itoa(n)
}
