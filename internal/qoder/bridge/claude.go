package bridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"

	"work2api/internal/qoder/cosy"
	"work2api/internal/qoder/logger"
)

func (b *Bridge) HandleClaudeMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		WriteClaudeErr(w, err)
		return
	}
	var req map[string]interface{}
	if err := jsonutil.UnmarshalPayload(body, &req); err != nil {
		WriteClaudeErr(w, err)
		return
	}
	_, _ = b.ServeClaude(r.Context(), w, req)
}

// ServeClaude runs the Anthropic Messages conversion + streaming against an
// already-parsed client body, writing the client response to w. The conversion
// and streaming logic is byte-identical to the original HTTP handler.
func (b *Bridge) ServeClaude(ctx context.Context, w http.ResponseWriter, req map[string]interface{}) (ServeResult, error) {
	startTime := time.Now()
	var result ServeResult

	reqID := cosy.NewUUID()[:8]

	stream, _ := req["stream"].(bool)
	model := StrValDefault(req, "model", "auto")
	if jsonutil.StringAt(req, "tool_choice", "type") == "tool" {
		req = protocol.ExpandInlineTools(req)
	}
	incomingMsgs, _ := req["messages"].([]interface{})

	// Claude format: tools use name+input_schema directly
	// Convert to OpenAI-style for Qoder upstream
	tools, opts, choiceErr := callableTools(w, req, protocol.Anthropic)
	if choiceErr != nil {
		return result, choiceErr
	}
	toolsEnabled := req["tools"] != nil

	// If there's a system field, prepend it as a system message
	if sys := req["system"]; sys != nil {
		sysText := ""
		switch v := sys.(type) {
		case string:
			sysText = v
		case []interface{}:
			sysText = textBlocks(v, "\n")
		}
		if sysText != "" {
			sysMsg := map[string]interface{}{"role": "system", "content": sysText}
			incomingMsgs = append([]interface{}{sysMsg}, incomingMsgs...)
		}
	}

	prompt := ExtractLatestUserPrompt(incomingMsgs)
	messages := BuildQoderMessages(b.templateMessages(), incomingMsgs, prompt, toolsEnabled)

	logger.Info("[Claude][%s] model=%s stream=%v tools=%v thinking=%v max_tokens=%d msgs=%d", reqID, model, stream, toolsEnabled, opts.IsReasoning, opts.MaxTokens, len(incomingMsgs))

	msgId := "msg_" + cosy.NewRequestID()

	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var writeErr error
		opened := false
		send := func(text string) {
			if writeErr != nil {
				return
			}
			opened = true
			_, writeErr = io.WriteString(w, text)
			if writeErr == nil {
				writeErr = http.NewResponseController(w).Flush()
				if writeErr == http.ErrNotSupported {
					writeErr = nil
				}
			}
			if writeErr != nil {
				writeErr = &ClientDeliveryError{Err: writeErr}
				cancel()
			}
		}

		writeSse := func(eventType string, data interface{}) {
			d, _ := json.Marshal(data)
			send("event: " + eventType + "\ndata: " + string(d) + "\n\n")
		}

		callCtx = withQueueHeartbeat(callCtx, func() { send(": queued\n\n") })

		begun := false
		begin := func() {
			if begun {
				return
			}
			begun = true
			writeSse("message_start", map[string]interface{}{
				"type": "message_start",
				"message": map[string]interface{}{
					"id": msgId, "type": "message", "role": "assistant", "model": model,
					"stop_reason": nil, "stop_sequence": nil,
					"content": []interface{}{},
					"usage":   map[string]interface{}{"input_tokens": 0, "output_tokens": 0},
				},
			})
			writeSse("content_block_start", map[string]interface{}{
				"type": "content_block_start", "index": 0,
				"content_block": map[string]interface{}{"type": "text", "text": ""},
			})
			writeSse("ping", map[string]interface{}{"type": "ping"})
		}

		var merged toolFragments
		contentBlockIndex := 0
		streamContentLen := 0
		var totalInputTokens, totalOutputTokens int

		// thinking block 状态追踪
		thinkingBlockOpen := false
		thinkingBuf := provider.NewLogCapture(ctx)
		streamFull := provider.NewLogCapture(ctx)

		err := b.CallQoderWithOpts(callCtx, "claude", messages, model, tools, opts, func(d Delta) {
			if d.Err != nil {
				return
			}
			begin()
			result.updateUsage(d, &totalInputTokens, &totalOutputTokens)
			if d.Reasoning != "" && opts.IsReasoning {
				if !thinkingBlockOpen {
					// 先关闭默认的 text block，再开 thinking block
					writeSse("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": contentBlockIndex})
					contentBlockIndex++
					writeSse("content_block_start", map[string]interface{}{
						"type": "content_block_start", "index": contentBlockIndex,
						"content_block": map[string]interface{}{"type": "thinking", "thinking": ""},
					})
					thinkingBlockOpen = true
				}
				thinkingBuf.WriteString(d.Reasoning)
				writeSse("content_block_delta", map[string]interface{}{
					"type": "content_block_delta", "index": contentBlockIndex,
					"delta": map[string]interface{}{"type": "thinking_delta", "thinking": d.Reasoning},
				})
			}
			if d.Content != "" {
				if thinkingBlockOpen {
					// 关闭 thinking block，开新 text block
					writeSse("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": contentBlockIndex})
					contentBlockIndex++
					writeSse("content_block_start", map[string]interface{}{
						"type": "content_block_start", "index": contentBlockIndex,
						"content_block": map[string]interface{}{"type": "text", "text": ""},
					})
					thinkingBlockOpen = false
				}
				streamContentLen += len(d.Content)
				streamFull.WriteString(d.Content)
				writeSse("content_block_delta", map[string]interface{}{
					"type": "content_block_delta", "index": contentBlockIndex,
					"delta": map[string]interface{}{"type": "text_delta", "text": d.Content},
				})
			}
			if d.ToolCalls != nil {
				merged.add(d.ToolCalls)
			}
		})
		result.InputTokens = totalInputTokens
		result.OutputTokens = totalOutputTokens
		result.Output = streamFull.String()
		result.Reasoning = thinkingBuf.String()
		if writeErr != nil {
			return result, writeErr
		}
		if err != nil {
			logger.Error("[Claude][%s] stream 请求失败: %T (耗时 %dms)", reqID, err, time.Since(startTime).Milliseconds())
			detail := wireError(err, "api_error")
			if !opened && (detail["type"] == ErrTypeContentFilter || detail["type"] == ErrTypeContextLength) {
				WriteClaudeErr(w, err)
				return result, err
			}
			// Claude SSE 协议要求 error 事件的 data 为 JSON；纯文本会被客户端解析失败
			payload, _ := json.Marshal(map[string]interface{}{
				"type":  "error",
				"error": detail,
			})
			send("event: error\ndata: " + string(payload) + "\n\n")
			return result, err
		}

		begin()
		// Close text block
		writeSse("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": contentBlockIndex})

		// If there were tool calls, emit them as tool_use blocks
		mergedTools := SortedToolCalls(merged.calls)
		for i, tcMap := range mergedTools {
			blockIdx := contentBlockIndex + 1 + i
			fn, _ := tcMap["function"].(map[string]interface{})
			toolId, _ := tcMap["id"].(string)
			if toolId == "" {
				toolId = "toolu_" + cosy.NewRequestID()
			}
			name, _ := fn["name"].(string)
			argsStr, _ := fn["arguments"].(string)
			var input interface{}
			jsonutil.UnmarshalPayload([]byte(argsStr), &input)
			if input == nil {
				input = map[string]interface{}{}
			}

			writeSse("content_block_start", map[string]interface{}{
				"type": "content_block_start", "index": blockIdx,
				"content_block": map[string]interface{}{
					"type": "tool_use", "id": toolId, "name": name, "input": map[string]interface{}{},
				},
			})
			writeSse("content_block_delta", map[string]interface{}{
				"type": "content_block_delta", "index": blockIdx,
				"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": argsStr},
			})
			writeSse("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": blockIdx})
		}

		stopReason := "end_turn"
		if len(mergedTools) > 0 {
			stopReason = "tool_use"
		}

		writeSse("message_delta", map[string]interface{}{
			"type":  "message_delta",
			"delta": map[string]interface{}{"stop_reason": result.anthropicStop(stopReason), "stop_sequence": nil},
			"usage": result.anthropicUsage(),
		})
		writeSse("message_stop", map[string]interface{}{"type": "message_stop"})
		logger.Info("[Claude][%s] stream 完成 stop=%s content_len=%d tool_calls=%d 耗时=%dms", reqID, stopReason, streamContentLen, len(mergedTools), time.Since(startTime).Milliseconds())
		return result, writeErr
	} else {
		var full strings.Builder
		var reasoningBuf strings.Builder
		var merged toolFragments
		var totalInputTokens, totalOutputTokens int
		err := b.CallQoderWithOpts(ctx, "claude", messages, model, tools, opts, func(d Delta) {
			if d.Err != nil {
				return
			}
			result.updateUsage(d, &totalInputTokens, &totalOutputTokens)
			if d.Reasoning != "" {
				reasoningBuf.WriteString(d.Reasoning)
			}
			if d.Content != "" {
				full.WriteString(d.Content)
			}
			if d.ToolCalls != nil {
				merged.add(d.ToolCalls)
			}
		})
		result.InputTokens = totalInputTokens
		result.OutputTokens = totalOutputTokens
		result.Output = full.String()
		result.Reasoning = reasoningBuf.String()
		if err != nil {
			logger.Error("[Claude][%s] 请求失败: %T (耗时 %dms)", reqID, err, time.Since(startTime).Milliseconds())
			WriteClaudeErr(w, err)
			return result, err
		}

		content := []interface{}{}
		if reasoningBuf.Len() > 0 && opts.IsReasoning {
			content = append(content, map[string]interface{}{"type": "thinking", "thinking": reasoningBuf.String()})
		}
		if full.Len() > 0 {
			content = append(content, map[string]interface{}{"type": "text", "text": full.String()})
		}
		for _, tcMap := range SortedToolCalls(merged.calls) {
			if tcMap == nil {
				continue
			}
			fn, _ := tcMap["function"].(map[string]interface{})
			toolId, _ := tcMap["id"].(string)
			if toolId == "" {
				toolId = "toolu_" + cosy.NewRequestID()
			}
			name, _ := fn["name"].(string)
			argsStr, _ := fn["arguments"].(string)
			var input interface{}
			jsonutil.UnmarshalPayload([]byte(argsStr), &input)
			if input == nil {
				input = map[string]interface{}{}
			}
			content = append(content, map[string]interface{}{
				"type": "tool_use", "id": toolId, "name": name, "input": input,
			})
		}

		stopReason := "end_turn"
		if len(merged.calls) > 0 {
			stopReason = "tool_use"
		}

		resp := map[string]interface{}{
			"id": msgId, "type": "message", "role": "assistant", "model": model,
			"stop_reason": result.anthropicStop(stopReason), "stop_sequence": nil,
			"content": content,
			"usage":   result.anthropicUsage(),
		}
		logger.Info("[Claude][%s] 完成 stop=%s content_len=%d tool_calls=%d 耗时=%dms", reqID, stopReason, full.Len(), len(merged.calls), time.Since(startTime).Milliseconds())
		WriteJSON(w, resp)
		return result, nil
	}
}

// HandleListModels 实现 GET /v1/models，返回 OpenAI 兼容格式的模型列表。
// Claude Code / OpenCode 等客户端通过此接口获取 context_window 大小。
func (b *Bridge) HandleListModels(w http.ResponseWriter, r *http.Request) {
	models, err := b.ListAvailableModels()
	if err != nil {
		logger.Error("[models] listAvailableModels failed: %T, using fallback", err)
		models = nil
	}
	const fallbackContextWindow = 180000
	const defaultMaxOutputTokens = 16384
	data := make([]interface{}, 0, len(models))
	for _, m := range models {
		ctxWin := m.ContextWindow
		if ctxWin == 0 {
			ctxWin = m.MaxInputTokens
		}
		if ctxWin == 0 {
			ctxWin = fallbackContextWindow
		}
		maxOut := defaultMaxOutputTokens
		if m.IsReasoning {
			maxOut = 32768
		}
		modality := "text"
		if m.IsVL {
			modality = "multimodal"
		}
		entry := map[string]interface{}{
			"id":                m.Key,
			"object":            "model",
			"created":           1687864820,
			"owned_by":          "qoder",
			"display_name":      m.DisplayName,
			"context_window":    ctxWin,
			"max_output_tokens": maxOut,
			"enable":            m.Enable,
			"is_default":        m.IsDefault,
			"is_reasoning":      m.IsReasoning,
			"is_vl":             m.IsVL,
			"modality":          modality,
			"supportsImages":    m.IsVL,
			"price_factor":      m.PriceFactor,
		}
		if reasoning := m.ReasoningMetadata(); reasoning != nil {
			entry["reasoning"] = reasoning
		}
		data = append(data, entry)
	}
	if len(data) == 0 {
		for _, key := range []string{"auto", "qmodel_38max", "qfmodel", "qmodel_latest", "qmodel", "q37fmodel", "dmodel", "dfmodel", "gmodel", "gfmodel", "kmodel_latest"} {
			data = append(data, map[string]interface{}{
				"id":             key,
				"object":         "model",
				"created":        1687864820,
				"owned_by":       "qoder",
				"display_name":   key,
				"context_window": fallbackContextWindow,
			})
		}
	}
	WriteJSON(w, map[string]interface{}{"object": "list", "data": data})
}

func WriteClaudeErr(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	// 友好中文消息 + 分类类型（内容审核/瞬时/普通）
	body, _ := json.Marshal(map[string]interface{}{
		"type":  "error",
		"error": wireError(err, "api_error"),
	})
	writeErrorHeaders(w, err)
	w.WriteHeader(ErrorStatus(err))
	w.Write(body)
}

type toolFragments struct {
	calls map[int]map[string]any
	args  map[int]*strings.Builder
}

// deltaDispatcher has already assigned stable, distinct indices.
func (f *toolFragments) add(chunks []any) {
	if f.calls == nil {
		f.calls = map[int]map[string]any{}
		f.args = map[int]*strings.Builder{}
	}
	mergeToolFragments(f.calls, chunks, f.args)
}

// MergeToolCallChunks 将流式 tool_call 增量 chunk 按 index 合并。
func MergeToolCallChunks(merged map[int]map[string]interface{}, chunks []interface{}, trackers ...*protocol.ToolCallIndexes) {
	var local protocol.ToolCallIndexes
	tracker := &local
	if len(trackers) > 0 && trackers[0] != nil {
		tracker = trackers[0]
	} else {
		indices := make([]int, 0, len(merged))
		for index := range merged {
			indices = append(indices, index)
		}
		sort.Ints(indices)
		for _, index := range indices {
			existing := merged[index]
			id, _ := existing["id"].(string)
			local.Resolve(0, index, id)
		}
		for _, raw := range chunks {
			call, _ := raw.(map[string]any)
			if call == nil || call["index"] != nil {
				continue
			}
			id, _ := call["id"].(string)
			if id == "" {
				continue
			}
			index := 0
			for key := range merged {
				if key >= index {
					index = key + 1
				}
			}
			for key, existing := range merged {
				if existing["id"] == id {
					index = key
					break
				}
			}
			call["index"] = index
		}
	}
	tracker.NormalizeTools(0, chunks)
	mergeToolFragments(merged, chunks, nil)
}

func mergeToolFragments(merged map[int]map[string]any, chunks []any, builders map[int]*strings.Builder) {
	for _, chunk := range chunks {
		tc, ok := chunk.(map[string]interface{})
		if !ok {
			continue
		}
		idx := 0
		if idxF, ok := tc["index"].(float64); ok {
			idx = int(idxF)
		} else if idxI, ok := tc["index"].(int); ok {
			idx = idxI
		} else if id, ok := tc["id"].(string); ok && id != "" {
			for key := range merged {
				if key >= idx {
					idx = key + 1
				}
			}
			for key, existing := range merged {
				if existing["id"] == id {
					idx = key
					break
				}
			}
		}
		existing, exists := merged[idx]
		if !exists {
			existing = map[string]interface{}{}
			merged[idx] = existing
		}
		if id, ok := tc["id"].(string); ok && id != "" && existing["id"] == nil {
			existing["id"] = id
		}
		if t, ok := tc["type"].(string); ok && t != "" {
			existing["type"] = t
		}
		if fn, ok := tc["function"].(map[string]interface{}); ok {
			existingFn, _ := existing["function"].(map[string]interface{})
			if existingFn == nil {
				existingFn = map[string]interface{}{}
				existing["function"] = existingFn
			}
			if name, ok := fn["name"].(string); ok && name != "" {
				existingFn["name"] = name
			}
			if args, ok := fn["arguments"].(string); ok {
				if builders == nil {
					prev, _ := existingFn["arguments"].(string)
					existingFn["arguments"] = prev + args
					continue
				}
				b := builders[idx]
				if b == nil {
					b = &strings.Builder{}
					builders[idx] = b
				}
				b.WriteString(args)
				existingFn["arguments"] = b.String()
			}
		}
	}
}

// SortedToolCalls 按 index 排序返回合并后的 tool calls。
func SortedToolCalls(merged map[int]map[string]interface{}) []map[string]interface{} {
	if len(merged) == 0 {
		return nil
	}
	indices := make([]int, 0, len(merged))
	for idx := range merged {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	result := make([]map[string]interface{}, 0, len(merged))
	for _, i := range indices {
		if tc, ok := merged[i]; ok {
			if id, _ := tc["id"].(string); id == "" {
				tc["id"] = "call_" + cosy.NewRequestID()
			}
			result = append(result, tc)
		}
	}
	return result
}

func ConvertClaudeToolsToOpenAI(raw interface{}) interface{} {
	tools, ok := raw.([]interface{})
	if !ok || len(tools) == 0 {
		return nil
	}
	converted := make([]interface{}, 0, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		// 如果已经是 OpenAI 格式（有 type 字段），直接保留
		if _, hasType := tm["type"]; hasType {
			converted = append(converted, tm)
			continue
		}
		// Claude 格式转 OpenAI 格式
		fn := map[string]interface{}{
			"name": tm["name"],
		}
		if desc, ok := tm["description"]; ok {
			fn["description"] = desc
		}
		if schema, ok := tm["input_schema"]; ok {
			fn["parameters"] = schema
		}
		converted = append(converted, map[string]interface{}{
			"type":     "function",
			"function": fn,
		})
	}
	if len(converted) == 0 {
		return nil
	}
	return converted
}
