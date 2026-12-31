package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/provider"
)

// ---- 每模型一键测试 ----
//
// 设计要点（与用户确认的口径）：
//   - 只做单模型单次测试，没有批量/全模型入口——避免对上游形成批量探测流量。
//   - 测试走与用户请求完全相同的推理链路，验证的是真实可用性，消耗真实积分。
//   - 后端频控：同一时刻只允许一个测试在跑，且两次测试间隔 ≥5s，防手抖连点。
//   - 请求 max_tokens=64，prompt 限 200 字符，减少单次测试用量；上游不保证严格遵守输出预算。

var (
	testMu       sync.Mutex
	testLastDone time.Time
	testRunning  bool
)

const (
	testMinInterval = 5 * time.Second
	testMaxTokens   = 64
	testMaxPrompt   = 200
	testTimeout     = 90 * time.Second
)

type testChoice struct {
	Finish  string `json:"finish_reason"`
	Message struct {
		Content       string `json:"content"`
		Reasoning     string `json:"reasoning_content"`
		ReasoningAlt  string `json:"reasoning"`
		ReasoningText string `json:"reasoning_text"`
	} `json:"message"`
}

type testResponse struct {
	Error   any            `json:"error"`
	Choices []testChoice   `json:"choices"`
	Usage   map[string]any `json:"usage"`
}

func (c testChoice) warning() string {
	switch strings.ToLower(strings.TrimSpace(c.Finish)) {
	case "length":
		return "模型已响应，但测试输出预算耗尽"
	case "content_filter", "content-filter", "error", "failed", "failure", "network_error", "server_error":
		return "模型测试未正常结束（" + c.Finish + "）"
	}
	m := c.Message
	if strings.TrimSpace(m.Content) != "" {
		return ""
	}
	if strings.TrimSpace(m.Reasoning) != "" || strings.TrimSpace(m.ReasoningAlt) != "" || strings.TrimSpace(m.ReasoningText) != "" {
		return "模型仅返回思考，未确认正文生成"
	}
	return "模型返回空回复，未确认正文生成"
}

func (s *Server) adminModelTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, 400, errBody(400, "bad json", "invalid_request_error").Body)
		return
	}
	if rejectLongModel(w, body.Model) {
		return
	}
	model := strings.TrimSpace(body.Model)
	if model == "" {
		writeJSON(w, 400, errBody(400, "缺少 model", "invalid_request_error").Body)
		return
	}
	prompt := strings.TrimSpace(body.Prompt)
	if prompt == "" {
		prompt = "hi"
	}
	if chars := []rune(prompt); len(chars) > testMaxPrompt {
		prompt = string(chars[:testMaxPrompt])
	}

	// 频控：单飞 + 最小间隔
	testMu.Lock()
	if testRunning {
		testMu.Unlock()
		writeJSON(w, 429, errBody(429, "已有测试在进行，请稍候", "diagnostic_busy").Body)
		return
	}
	if since := time.Since(testLastDone); since < testMinInterval {
		wait := int((testMinInterval - since).Seconds()) + 1
		testMu.Unlock()
		writeJSON(w, 429, errBody(429, fmt.Sprintf("测试过于频繁，请 %d 秒后再试", wait), "diagnostic_busy").Body)
		return
	}
	testRunning = true
	testMu.Unlock()
	defer func() {
		testMu.Lock()
		testRunning = false
		testLastDone = time.Now()
		testMu.Unlock()
	}()

	chatBody := map[string]any{
		"model":      model,
		"messages":   []any{map[string]any{"role": "user", "content": prompt}},
		"stream":     false,
		"max_tokens": testMaxTokens,
	}
	raw, _ := json.Marshal(chatBody)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(raw)))
	ctx, cancel := context.WithTimeout(r.Context(), testTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	// 内部发起：以内部 principal 走完整推理链路（与用户请求同路径），
	// 不经过 API key 鉴权。会话键留空，不粘住任何账号。
	principal := &Principal{AppName: "model-test"}
	if aerr := s.prepareModel(principal, chatBody); aerr != nil {
		writeAPIErr(w, aerr)
		return
	}
	if principal.RouteModel == "" {
		id := physicalModel(principal.EffectiveModel)
		rt, _ := s.o.runtimes.Resolve(id)
		if catalog, ok := rt.(provider.SelectedCatalog); ok {
			for _, m := range catalog.SelectedModels(ctx, map[string]bool{id: true}) {
				if physicalModel(m.ID) == id && !chatTestModel(m.Extra) {
					writeAPIErr(w, errBody(400, "该模型不支持聊天测试，请使用对应的专用接口", "invalid_request_error"))
					return
				}
			}
		}
	}
	req, release, admitted := s.admitModel(w, req, principal)
	if !admitted {
		return
	}
	defer release()
	rec := &checkWriter{header: make(http.Header), cancel: cancel}

	t0 := time.Now()
	if !s.dispatchRuntimeTo(rec, req, "chat", chatBody, principal) {
		// default workbuddy path
		s.runChatPath(rec, req, chatBody, principal)
	}
	latency := time.Since(t0).Milliseconds()

	resp := map[string]any{
		"ok":         false,
		"model":      model,
		"latency_ms": latency,
	}
	if status, message := rec.failure(ctx); message != "" {
		resp["status"] = status
		resp["error"] = message
		writeJSON(w, 200, resp)
		return
	}
	var payload testResponse
	parseOK := json.Unmarshal(rec.body, &payload) == nil
	if rec.code >= 400 {
		msg := ""
		if parseOK {
			if e, ok := payload.Error.(map[string]any); ok {
				msg, _ = e["message"].(string)
				resp["error_type"] = e["type"]
				if code := e["code"]; code != nil {
					resp["code"] = code
				}
				if source := testErrorSource(e); source != "" {
					resp["source"] = source
				}
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", rec.code)
		}
		if retry := rec.Header().Get("Retry-After"); retry != "" {
			resp["retry_after"] = retry
			msg += "（Retry-After: " + retry + "）"
		}
		resp["status"] = rec.code
		resp["error"] = msg
		writeJSON(w, 200, resp)
		return
	}
	if parseOK && payload.Error != nil {
		if e, ok := payload.Error.(map[string]any); ok {
			resp["error"], _ = e["message"].(string)
		} else {
			resp["error"] = fmt.Sprintf("%v", payload.Error)
		}
		writeJSON(w, 200, resp)
		return
	}

	if !parseOK || len(payload.Choices) == 0 {
		resp["error"] = "上游未返回有效的模型响应"
		writeJSON(w, 200, resp)
		return
	}
	choice := payload.Choices[0]
	resp["finish_reason"] = choice.Finish
	resp["usage"] = payload.Usage
	if message := choice.warning(); message != "" {
		resp["error"] = message
		writeJSON(w, 200, resp)
		return
	}
	content := strings.TrimSpace(choice.Message.Content)
	if chars := []rune(content); len(chars) > 200 {
		content = string(chars[:200])
	}
	resp["ok"] = true
	resp["content"] = content
	writeJSON(w, 200, resp)
}

func testErrorSource(detail map[string]any) string {
	if detail["type"] == "account_cooldown" {
		return "gateway_cooldown"
	}
	if detail["type"] == "model_cooldown" || detail["source"] == "gateway_selection" {
		return "gateway_selection"
	}
	if detail["type"] == "channel_rejected" || detail["type"] == "rate_limit_exceeded" {
		switch detail["code"] {
		case int64(4011), float64(4011), "4011", 4011:
			return "upstream"
		}
	}
	return ""
}
