package chatstream

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/identity"
	"work2api/internal/jsonutil"
	"work2api/internal/tokenusage"
)

// AnthropicStreamConverter converts an OpenAI Chat SSE stream into an Anthropic
// Messages SSE event stream in real time.
type AnthropicStreamConverter struct {
	toolIndexes protocol.ToolCallIndexes
	observeOnly bool
	msgID       string
	model       string
	createdAt   int64

	nonstream    bool
	emittedStart bool
	logPolicy    *provider.LogCapturePolicy
	textLog      *provider.LogCapture
	thinkingLog  *provider.LogCapture
	toolLogBytes int
	toolLogFull  bool

	textContent   strings.Builder
	textBlockOpen bool
	textBlockIdx  int

	// thinking 追踪：上游 reasoning_content 增量 → Anthropic thinking block。
	// 不产出 signature：本网关的请求转换器本就会剥掉 thinking 签名回传，客户端
	// 多轮带上无签名 thinking block 是安全形态。
	thinkingContent   strings.Builder
	thinkingBlockOpen bool
	thinkingBlockIdx  int

	toolUses     map[int]*toolUseSlot
	toolOrder    []int
	nextBlockIdx int

	finishReason string
	usage        map[string]any
}

type toolUseSlot struct {
	id       string
	name     string
	args     strings.Builder
	blockIdx int
	open     bool
}

// NewAnthropicStreamConverter creates a converter for the given model.
func NewAnthropicStreamConverter(model string) *AnthropicStreamConverter {
	if model == "" {
		model = "unknown"
	}
	return &AnthropicStreamConverter{
		msgID:     identity.RandomID("msg", 12),
		model:     model,
		createdAt: time.Now().Unix(),
		toolUses:  map[int]*toolUseSlot{},
	}
}

// FeedLine processes one SSE line and returns Anthropic SSE event text.
func (c *AnthropicStreamConverter) FeedLine(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || !strings.HasPrefix(line, "data:") {
		return ""
	}
	data := strings.TrimSpace(line[5:])
	if data == "[DONE]" {
		return ""
	}
	var chunk map[string]any
	if json.Unmarshal([]byte(data), &chunk) != nil {
		return ""
	}
	return c.FeedChunk(chunk)
}

func (c *AnthropicStreamConverter) FeedChunk(chunk map[string]any) string {
	if chunk == nil {
		return ""
	}
	return c.processChunk(chunk)
}

// Finish emits the closing events.
func (c *AnthropicStreamConverter) Finish() string {
	var events strings.Builder
	if c.thinkingBlockOpen {
		events.WriteString(c.evt("content_block_stop", map[string]any{"index": c.thinkingBlockIdx}))
		c.thinkingBlockOpen = false
	}
	if c.textBlockOpen {
		events.WriteString(c.evt("content_block_stop", map[string]any{"index": c.textBlockIdx}))
		c.textBlockOpen = false
	}
	for _, idx := range c.toolOrder {
		tc := c.toolUses[idx]
		if tc.open {
			events.WriteString(c.evt("content_block_stop", map[string]any{"index": tc.blockIdx}))
			tc.open = false
		}
	}
	stopReason := mapStopReason(c.finishReason)
	delta := map[string]any{"stop_reason": stopReason, "stop_sequence": nil}
	var usage any
	if c.usage != nil {
		usage = anthropicUsage(c.usage)
	}
	events.WriteString(c.evt("message_delta", map[string]any{"delta": delta, "usage": usage}))
	events.WriteString(c.evt("message_stop", map[string]any{}))
	return events.String()
}

// anthropicUsage 把上游 OpenAI 风格 usage 转成 Anthropic 官方语义：
//
//	Anthropic: input_tokens = 非缓存的新鲜输入；总输入 = input + cache_read + cache_creation
//	OpenAI/上游: prompt_tokens = cached + 非cached（总输入）
//
// 直接把 prompt_tokens 填给 input_tokens 会让 Claude Code 把"总输入"记成 input，
// 下游统计工具（cc-switch 扫描本地日志）的 Input 列随之虚高、与 Cache 列重复相加。
// 因此 input_tokens = prompt_tokens - cached - creation；cache_creation 用上游的
// write/creation 字段（如无则为 0）。上游未报缓存字段时保持 input=prompt 原语义。
func anthropicUsage(u map[string]any) map[string]any {
	input, output := tokenusage.Totals(u)
	out := map[string]any{"input_tokens": input, "output_tokens": output}
	read, write := tokenusage.ValidCacheForInput(u, input)
	fresh := input
	if read != nil {
		fresh -= *read
		out["cache_read_input_tokens"] = *read
	}
	if write != nil {
		fresh -= *write
		out["cache_creation_input_tokens"] = *write
		tokenusage.CreationBreakdown(u).WriteTo(out)
	}
	out["input_tokens"] = fresh
	return out
}

// GetNonstreamResponse returns the full non-streaming Message response object.
func (c *AnthropicStreamConverter) GetNonstreamResponse() map[string]any {
	content := c.buildContentBlocks()
	resp := map[string]any{
		"id":            c.msgID,
		"type":          "message",
		"role":          "assistant",
		"content":       content,
		"model":         c.model,
		"stop_reason":   mapStopReason(c.finishReason),
		"stop_sequence": nil,
	}
	if c.usage != nil {
		resp["usage"] = anthropicUsage(c.usage)
	}
	return resp
}

func (c *AnthropicStreamConverter) Err() error { return c.toolIndexes.Err() }

func (c *AnthropicStreamConverter) processChunk(chunk map[string]any) string {
	c.toolIndexes.NormalizeChunk(chunk)
	if c.Err() != nil {
		return ""
	}
	var events strings.Builder

	if m, ok := chunk["model"].(string); ok && m != "" {
		c.model = m
	}
	if !c.emittedStart {
		events.WriteString(c.evt("message_start", map[string]any{
			"message": map[string]any{
				"id":      c.msgID,
				"type":    "message",
				"role":    "assistant",
				"content": []any{},
				"model":   c.model,
				"usage":   map[string]any{"input_tokens": 0, "output_tokens": 0},
			},
		}))
		c.emittedStart = true
	}
	if u, ok := chunk["usage"].(map[string]any); ok && u != nil {
		c.usage = tokenusage.Merge(c.usage, u)
	}

	choices, _ := chunk["choices"].([]any)
	for _, ch := range choices {
		choice, ok := ch.(map[string]any)
		if !ok {
			continue
		}
		delta, _ := choice["delta"].(map[string]any)
		finish, _ := choice["finish_reason"].(string)

		if delta != nil {
			// thinking 增量：上游 reasoning_content → thinking block（先于正文）。
			// thinking 与 text 交替时按 Anthropic 语义切换 block：开 thinking 前先
			// 关掉打开中的 text block，正文出现时先关 thinking 再开新 text。
			if reasoning, ok := delta["reasoning_content"].(string); ok && reasoning != "" {
				if c.thinkingLog != nil && (!c.nonstream || c.observeOnly) {
					c.thinkingLog.WriteString(reasoning)
				} else {
					c.thinkingContent.WriteString(reasoning)
				}
				if !c.thinkingBlockOpen {
					if c.textBlockOpen {
						events.WriteString(c.evt("content_block_stop", map[string]any{"index": c.textBlockIdx}))
						c.textBlockOpen = false
					}
					c.thinkingBlockIdx = c.nextBlockIdx
					c.nextBlockIdx++
					events.WriteString(c.evt("content_block_start", map[string]any{
						"index":         c.thinkingBlockIdx,
						"content_block": map[string]any{"type": "thinking", "thinking": ""},
					}))
					c.thinkingBlockOpen = true
				}
				events.WriteString(c.evt("content_block_delta", map[string]any{
					"index": c.thinkingBlockIdx,
					"delta": map[string]any{"type": "thinking_delta", "thinking": reasoning},
				}))
			}
			// Messages has no refusal content block; retain the upstream refusal
			// explanation as text instead of silently completing an empty reply.
			content, _ := delta["content"].(string)
			if refusal, ok := delta["refusal"].(string); ok {
				content += refusal
			}
			if content != "" {
				if c.textLog != nil && (!c.nonstream || c.observeOnly) {
					c.textLog.WriteString(content)
				} else {
					c.textContent.WriteString(content)
				}
				if !c.textBlockOpen {
					if c.thinkingBlockOpen {
						events.WriteString(c.evt("content_block_stop", map[string]any{"index": c.thinkingBlockIdx}))
						c.thinkingBlockOpen = false
					}
					c.textBlockIdx = c.nextBlockIdx
					c.nextBlockIdx++
					events.WriteString(c.evt("content_block_start", map[string]any{
						"index":         c.textBlockIdx,
						"content_block": map[string]any{"type": "text", "text": ""},
					}))
					c.textBlockOpen = true
				}
				events.WriteString(c.evt("content_block_delta", map[string]any{
					"index": c.textBlockIdx,
					"delta": map[string]any{"type": "text_delta", "text": content},
				}))
			}
			tcs, _ := delta["tool_calls"].([]any)
			for _, t := range tcs {
				tc, ok := t.(map[string]any)
				if !ok {
					continue
				}
				idx := 0
				if n, ok := toInt(tc["index"]); ok {
					idx = n
				}
				slot, exists := c.toolUses[idx]
				if !exists {
					slot = &toolUseSlot{blockIdx: c.nextBlockIdx}
					c.nextBlockIdx++
					c.toolUses[idx] = slot
					c.toolOrder = append(c.toolOrder, idx)
				}
				if id, ok := tc["id"].(string); ok && id != "" {
					slot.id = id
				}
				fn, _ := tc["function"].(map[string]any)
				if fn != nil {
					if name, ok := fn["name"].(string); ok && name != "" {
						slot.name = name
					}
				}
				if !slot.open {
					events.WriteString(c.evt("content_block_start", map[string]any{
						"index":         slot.blockIdx,
						"content_block": map[string]any{"type": "tool_use", "id": slot.id, "name": slot.name, "input": map[string]any{}},
					}))
					slot.open = true
				}
				if fn != nil {
					if args, ok := fn["arguments"].(string); ok && args != "" {
						if c.logPolicy != nil && (!c.nonstream || c.observeOnly) {
							c.appendToolLog(slot, args)
						} else {
							slot.args.WriteString(args)
						}
						events.WriteString(c.evt("content_block_delta", map[string]any{
							"index": slot.blockIdx,
							"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
						}))
					}
				}
			}
		}

		if finish != "" {
			c.finishReason = finish
			if c.thinkingBlockOpen {
				events.WriteString(c.evt("content_block_stop", map[string]any{"index": c.thinkingBlockIdx}))
				c.thinkingBlockOpen = false
			}
			if c.textBlockOpen {
				events.WriteString(c.evt("content_block_stop", map[string]any{"index": c.textBlockIdx}))
				c.textBlockOpen = false
			}
			for _, i := range c.toolOrder {
				tc := c.toolUses[i]
				if tc.open {
					events.WriteString(c.evt("content_block_stop", map[string]any{"index": tc.blockIdx}))
					tc.open = false
				}
			}
		}
	}
	return events.String()
}

func (c *AnthropicStreamConverter) SetNonstream() { c.nonstream = true; c.observeOnly = false }

// SetObserveOnly captures bounded diagnostics when native events own delivery.
func (c *AnthropicStreamConverter) SetObserveOnly(p provider.LogCapturePolicy) {
	c.nonstream, c.observeOnly = true, true
	c.SetStreamingLogPolicy(p)
}

func (c *AnthropicStreamConverter) appendToolLog(slot *toolUseSlot, args string) {
	p := *c.logPolicy
	if !p.Enabled || c.toolLogFull {
		return
	}
	if p.Limit > 0 && len(args) > p.Limit-c.toolLogBytes {
		cut := p.Limit - c.toolLogBytes
		for cut > 0 && !utf8.RuneStart(args[cut]) {
			cut--
		}
		args = args[:cut]
		c.toolLogFull = true
	}
	c.toolLogBytes += len(args)
	slot.args.WriteString(args)
}

// SetStreamingLogPolicy bounds only diagnostic copies. Wire deltas and the
// upstream stream validator still receive the complete tool arguments.
// Configure before feeding chunks; non-stream replies always retain content.
func (c *AnthropicStreamConverter) SetStreamingLogPolicy(p provider.LogCapturePolicy) {
	c.logPolicy = &p
	c.textLog = provider.NewLogCaptureWithPolicy(p)
	c.thinkingLog = provider.NewLogCaptureWithPolicy(p)
}

func (c *AnthropicStreamConverter) evt(eventType string, data map[string]any) string {
	if c.nonstream {
		return ""
	}
	payload := map[string]any{"type": eventType}
	for k, v := range data {
		payload[k] = v
	}
	b, _ := json.Marshal(payload)
	return "event: " + eventType + "\ndata: " + string(b) + "\n\n"
}

func (c *AnthropicStreamConverter) buildContentBlocks() []any {
	var blocks []any
	if c.thinkingContent.Len() > 0 || c.thinkingBlockOpen {
		blocks = append(blocks, map[string]any{"type": "thinking", "thinking": c.thinkingContent.String()})
	}
	if c.textContent.Len() > 0 || c.textBlockOpen {
		blocks = append(blocks, map[string]any{"type": "text", "text": c.textContent.String()})
	}
	idxs := make([]int, len(c.toolOrder))
	copy(idxs, c.toolOrder)
	sort.Ints(idxs)
	for _, i := range idxs {
		tc := c.toolUses[i]
		block := map[string]any{"type": "tool_use", "id": tc.id, "name": tc.name, "input": map[string]any{}}
		var parsed any
		if jsonutil.UnmarshalPayload([]byte(tc.args.String()), &parsed) == nil {
			block["input"] = parsed
		} else {
			block["input"] = tc.args.String()
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// ToolsSummary returns a compact tool-call summary for usage logging.
func (c *AnthropicStreamConverter) ToolsSummary() string { return c.ToolsSummaryLimited(0) }

func (c *AnthropicStreamConverter) ToolsSummaryLimited(limit int) string {
	idxs := make([]int, len(c.toolOrder))
	copy(idxs, c.toolOrder)
	sort.Ints(idxs)
	var parts strings.Builder
	for _, i := range idxs {
		tc := c.toolUses[i]
		name := tc.name
		if name == "" {
			name = "?"
		}
		for _, part := range []string{"<tool_call:", name, " ", tc.args.String(), ">"} {
			if limit > 0 {
				remaining := limit - parts.Len()
				if remaining <= 0 {
					return parts.String()
				}
				if len(part) > remaining {
					part = part[:remaining]
				}
			}
			parts.WriteString(part)
		}
	}
	return parts.String()
}

// TextContent returns the accumulated assistant text (for usage logging).
func (c *AnthropicStreamConverter) TextContent() string {
	if c.textLog != nil && (!c.nonstream || c.observeOnly) {
		return c.textLog.String()
	}
	return c.textContent.String()
}

// Reasoning returns the accumulated thinking text (for usage logging).
func (c *AnthropicStreamConverter) Reasoning() string {
	if c.thinkingLog != nil && (!c.nonstream || c.observeOnly) {
		return c.thinkingLog.String()
	}
	return c.thinkingContent.String()
}

// Usage returns the merged usage map (may be nil).
func (c *AnthropicStreamConverter) Usage() map[string]any { return c.usage }

func (c *AnthropicStreamConverter) CompletionStatus() string { return completionStatus(c.finishReason) }

func mapStopReason(sr string) string {
	switch sr {
	case "stop":
		return "end_turn"
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "content_filter", "content-filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

func intOr(m map[string]any, key string) int {
	if n, ok := toInt(m[key]); ok {
		return n
	}
	return 0
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case int:
		return x, true
	default:
		return 0, false
	}
}
