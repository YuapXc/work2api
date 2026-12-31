package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"work2api/internal/identity"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

type bridgeStreamTool struct {
	Key              string
	ID               string
	ItemID           string
	Name             string
	Arguments        strings.Builder
	Index            int
	AnthropicIndex   int
	Started          bool
	EmittedArguments int
}

type chatToolFragment struct {
	Function struct {
		Arguments string `json:"arguments"`
	} `json:"function"`
	Index int `json:"index"`
}
type chatFragment struct {
	Content   string             `json:"content,omitempty"`
	Reasoning string             `json:"reasoning_content,omitempty"`
	Tools     []chatToolFragment `json:"tool_calls,omitempty"`
}
type chatFrame struct {
	Choices [1]struct {
		Delta  chatFragment `json:"delta"`
		Finish *string      `json:"finish_reason"`
		Index  int          `json:"index"`
	} `json:"choices"`
	Created int64  `json:"created"`
	ID      string `json:"id"`
	Model   string `json:"model"`
	Object  string `json:"object"`
}
type chatFrameWriter struct {
	buf     bytes.Buffer
	encoder *json.Encoder
	frame   chatFrame
	tool    [1]chatToolFragment
}

type responseDeltaFrame struct {
	ContentIndex   *int   `json:"content_index,omitempty"`
	Delta          string `json:"delta"`
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	SequenceNumber int    `json:"sequence_number"`
	SummaryIndex   *int   `json:"summary_index,omitempty"`
	Type           string `json:"type"`
}

type responseFrameWriter struct {
	buf     bytes.Buffer
	encoder *json.Encoder
	frame   responseDeltaFrame
	zero    int
}

func (e *bridgeStreamEmitter) emitFragment(delta chatFragment, tool *bridgeStreamTool, arg string) error {
	if e.fragment == nil {
		f := &chatFrameWriter{frame: chatFrame{Created: e.created, ID: asPrefix(e.id, "chatcmpl"), Model: e.model, Object: "chat.completion.chunk"}}
		f.encoder = json.NewEncoder(&f.buf)
		e.fragment = f
	}
	f := e.fragment
	if tool != nil {
		f.tool[0].Index = tool.Index
		f.tool[0].Function.Arguments = arg
		delta.Tools = f.tool[:]
	}
	f.frame.Choices[0].Delta = delta
	f.buf.Reset()
	f.buf.WriteString("data: ")
	err := f.encoder.Encode(&f.frame)
	f.frame.Choices[0].Delta = chatFragment{}
	f.tool[0].Function.Arguments = ""
	if err != nil {
		return err
	}
	f.buf.WriteByte('\n')
	if _, err = e.w.Write(f.buf.Bytes()); err != nil {
		return downstreamStreamError{err}
	}
	if f.buf.Cap() > 64<<10 {
		e.fragment = nil
	}
	if err = e.flush(); err != nil {
		return downstreamStreamError{err}
	}
	return nil
}

type bridgeStreamEmitter struct {
	kept               streamwatch.ReplyBudget
	fragment           *chatFrameWriter
	responseFragment   *responseFrameWriter
	reasoningNative    map[string]any
	reasoningSource    Protocol
	reasoningSignature strings.Builder
	w                  io.Writer
	flush              func() error
	target             Protocol
	model              string
	id                 string
	created            int64
	started            bool
	done               bool
	stop               string
	usage              Usage
	usageReported      bool
	reasoningEncrypted string
	text               strings.Builder
	reasoning          strings.Builder

	tools map[string]*bridgeStreamTool
	order []string

	sequence        int
	nextOutput      int
	textOpen        bool
	reasoningOpen   bool
	reasoningClosed bool
	reasoningItemID string
	reasoningOutput int
	reasoningIndex  int
	textIndex       int
	nextAnthropic   int
	textItemID      string
	textOutput      int
	responseOutput  []any
}

// WriteTextReply terminates a locally resolved turn in the requested protocol.
func WriteTextReply(w http.ResponseWriter, target Protocol, model, text string, usage Usage, stream bool) error {
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(encodeBridgeResponse(target, bridgeResponse{Model: model, Text: text, Stop: "stop", Usage: usage, Created: time.Now().Unix()}))
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	emitter := newBridgeStreamEmitter(w, w, target, model)
	emitter.usage = usage
	if err := emitter.Emit(bridgeStreamEvent{Kind: "text", Text: text}); err != nil {
		return err
	}
	return emitter.Finish()
}

func newBridgeStreamEmitter(writer io.Writer, response http.ResponseWriter, target Protocol, model string) *bridgeStreamEmitter {
	return &bridgeStreamEmitter{
		w:              writer,
		flush:          http.NewResponseController(response).Flush,
		target:         target,
		model:          model,
		created:        time.Now().Unix(),
		tools:          map[string]*bridgeStreamTool{},
		responseOutput: []any{},
	}
}

func (emitter *bridgeStreamEmitter) Emit(event bridgeStreamEvent) error {
	if emitter.target == Responses {
		if err := emitter.kept.Keep(len(event.Text), len(event.Signature)+len(event.Encrypted), 0); err != nil {
			return err
		}
	}
	if event.Kind == "tool_start" || event.Kind == "tool_delta" {
		if emitter.tools[event.ToolKey] == nil {
			if err := emitter.kept.Keep(0, len(event.ToolKey)+len(event.ToolName)+len(event.ToolID), 1); err != nil {
				return err
			}
		}
	}
	if event.ResponseID != "" && emitter.id == "" {
		emitter.id = event.ResponseID
	}
	if event.Model != "" {
		emitter.model = event.Model
	}
	if !emitter.started && (event.Kind == "start" || event.Kind == "reasoning" || event.Kind == "reasoning_signature" || event.Kind == "reasoning_state" || event.Kind == "text" || event.Kind == "tool_start" || event.Kind == "tool_delta") {
		if err := emitter.start(); err != nil {
			return err
		}
	}
	switch event.Kind {
	case "reasoning_start":
		if err := emitter.finishReasoning(); err != nil {
			return err
		}
		emitter.reopenReasoning()
		emitter.reasoningSource = event.SealSource
		emitter.reasoningNative = event.NativeThinking
		return nil
	case "reasoning_end":
		return emitter.finishReasoning()
	case "reasoning_state":
		emitter.reopenReasoning()
		emitter.reasoningSource = event.SealSource
		emitter.reasoningNative = event.NativeThinking
		emitter.reasoningEncrypted = event.Encrypted
		if event.Signature != "" && emitter.target == Responses {
			emitter.reasoningSignature.WriteString(event.Signature)
		}
		if event.Text != "" {
			if emitter.target == Responses {
				emitter.reasoning.WriteString(event.Text)
			}
			if err := emitter.emitReasoning(event.Text); err != nil {
				return err
			}
		}
		if event.Encrypted != "" && event.SealSource == Anthropic && emitter.target == Anthropic {
			return emitter.emitRedactedThinking(event.Encrypted)
		}
		if event.Signature != "" && emitter.target == Anthropic {
			return emitter.emitReasoningSignature(event.Signature)
		}
		if emitter.target == Responses && (event.Encrypted != "" || event.Signature != "") {
			return emitter.startReasoning()
		}
		return nil
	case "reasoning":
		if event.Text == "" && event.Encrypted == "" {
			return nil
		}
		emitter.reopenReasoning()
		emitter.reasoningSource = event.SealSource
		if event.Encrypted != "" {
			if event.SealSource == Anthropic && emitter.target == Anthropic {
				return emitter.emitRedactedThinking(event.Encrypted)
			}
			if event.SealSource == Responses && emitter.target == Anthropic && event.Text == "" {
				return nil
			}
			emitter.reasoningEncrypted = event.Encrypted
			if emitter.target != Responses && event.Text == "" {
				event.Text = anthropicRedactedThinkingPlaceholder
			}
			if emitter.target == Responses && event.Text == "" {
				return emitter.startReasoning()
			}
		}
		if event.Text == "" {
			return nil
		}
		if emitter.target == Responses {
			emitter.reasoning.WriteString(event.Text)
		}
		return emitter.emitReasoning(event.Text)
	case "reasoning_signature":
		if event.Signature == "" {
			return nil
		}
		emitter.reopenReasoning()
		emitter.reasoningSource = event.SealSource
		if emitter.target == Responses {
			emitter.reasoningSignature.WriteString(event.Signature)
		}
		return emitter.emitReasoningSignature(event.Signature)
	case "text":
		if event.Text == "" {
			return nil
		}
		if emitter.target == Responses {
			emitter.text.WriteString(event.Text)
		}
		return emitter.emitText(event.Text)
	case "tool_start":
		tool := emitter.tool(event.ToolKey)
		if event.ToolID != "" {
			tool.ID = event.ToolID
		}
		if event.ToolName != "" {
			tool.Name = event.ToolName
		}
		if err := emitter.startTool(tool); err != nil {
			return err
		}
		return emitter.emitPendingToolArguments(tool)
	case "tool_delta":
		tool := emitter.tool(event.ToolKey)
		if emitter.target != Responses && !tool.Started && event.ToolName == "" {
			if err := emitter.kept.Keep(len(event.Text), 0, 0); err != nil {
				return err
			}
		}
		if event.ToolID != "" {
			tool.ID = event.ToolID
		}
		if event.ToolName != "" {
			tool.Name = event.ToolName
		}
		tool.Arguments.WriteString(event.Text)
		if err := emitter.startTool(tool); err != nil {
			return err
		}
		return emitter.emitPendingToolArguments(tool)
	case "usage":
		if event.Usage != nil {
			emitter.usageReported = true
			mergeBridgeUsage(&emitter.usage, *event.Usage)
		}
	case "finish":
		emitter.stop = event.Stop
		emitter.usage.FinishReason = event.Stop
	case "error":
		emitter.done = true
		if err := emitter.emitError(event); err != nil {
			return err
		}
		return errStreamUpstreamFailure
	case "done":
		return emitter.Finish()
	}
	return nil
}

func (emitter *bridgeStreamEmitter) emitError(event bridgeStreamEvent) error {
	message := jsonutil.FirstString(event.Error, "upstream stream failed")
	errorType := jsonutil.FirstString(event.ErrorType, "upstream_error")
	detail := map[string]any{"message": message}
	if event.ErrorStatus != 0 {
		detail["status"] = event.ErrorStatus
	}
	if event.ErrorCode != nil {
		detail["code"] = event.ErrorCode
	}
	switch emitter.target {
	case Anthropic:
		detail["type"] = errorType
		return emitter.sse("error", map[string]any{
			"type":  "error",
			"error": detail,
		})
	case Responses:
		response := emitter.responsesBase("failed", []any{})
		if event.ErrorCode == nil {
			detail["code"] = errorType
		}
		response["error"] = detail
		return emitter.sse("response.failed", map[string]any{
			"type":            "response.failed",
			"response":        response,
			"sequence_number": emitter.nextSequence(),
		})
	default:
		detail["type"], detail["param"], detail["code"] = errorType, nil, event.ErrorCode
		if err := emitter.sse("", map[string]any{"error": detail}); err != nil {
			return err
		}
		return emitter.rawSSE("", "[DONE]")
	}
}

func (emitter *bridgeStreamEmitter) tool(key string) *bridgeStreamTool {
	if key == "" {
		key = fmt.Sprintf("tool-%d", len(emitter.order))
	}
	if current := emitter.tools[key]; current != nil {
		return current
	}
	tool := &bridgeStreamTool{
		Key:    key,
		ID:     identity.RandomID("call", 12),
		ItemID: identity.RandomID("fc", 12),
		Index:  len(emitter.order),
	}
	emitter.tools[key] = tool
	emitter.order = append(emitter.order, key)
	return tool
}

// anyToolStarted reports whether at least one tool block was actually opened
// downstream. Tools stuck without a name never start; their stop promise must
// not be advertised as a tool stop.
func (emitter *bridgeStreamEmitter) anyToolStarted() bool {
	for _, key := range emitter.order {
		if tool := emitter.tools[key]; tool != nil && tool.Started {
			return true
		}
	}
	return false
}

func (emitter *bridgeStreamEmitter) start() error {
	if emitter.started {
		return nil
	}
	emitter.started = true
	if emitter.id == "" || emitter.target == Responses && strings.TrimPrefix(emitter.id, "resp_") == "chatcmpl" {
		emitter.id = identity.RandomID("resp", 12)
	}
	switch emitter.target {
	case Chat:
		return emitter.sse("", map[string]any{
			"id":      asPrefix(emitter.id, "chatcmpl"),
			"object":  "chat.completion.chunk",
			"created": emitter.created,
			"model":   emitter.model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": ""},
				"finish_reason": nil,
			}},
		})
	case Anthropic:
		return emitter.sse("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            asPrefix(emitter.id, "msg"),
				"type":          "message",
				"role":          "assistant",
				"model":         emitter.model,
				"content":       []any{},
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         anthropicUsage(Usage{}),
			},
		})
	case Responses:
		response := emitter.responsesBase("in_progress", []any{})
		if err := emitter.sse("response.created", map[string]any{"type": "response.created", "response": response, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		return emitter.sse("response.in_progress", map[string]any{"type": "response.in_progress", "response": response, "sequence_number": emitter.nextSequence()})
	default:
		return fmt.Errorf("unsupported stream target %q", emitter.target)
	}
}

func (emitter *bridgeStreamEmitter) emitText(delta string) error {
	if emitter.target == Anthropic || emitter.target == Responses {
		if err := emitter.finishReasoning(); err != nil {
			return err
		}
	}
	switch emitter.target {
	case Chat:
		return emitter.emitFragment(chatFragment{Content: delta}, nil, "")
	case Anthropic:
		if !emitter.textOpen {
			emitter.textOpen = true
			emitter.textIndex = emitter.nextAnthropic
			emitter.nextAnthropic++
			if err := emitter.sse("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         emitter.textIndex,
				"content_block": map[string]any{"type": "text", "text": ""},
			}); err != nil {
				return err
			}
		}
		return emitter.sse("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": emitter.textIndex,
			"delta": map[string]any{"type": "text_delta", "text": delta},
		})
	case Responses:
		if !emitter.textOpen {
			if err := emitter.kept.Keep(0, 0, 1); err != nil {
				return err
			}
			emitter.textOpen = true
			emitter.textItemID = identity.RandomID("msg", 12)
			emitter.textOutput = emitter.nextOutput
			emitter.nextOutput++
			item := map[string]any{"id": emitter.textItemID, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}
			if err := emitter.sse("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": emitter.textOutput, "item": item, "sequence_number": emitter.nextSequence()}); err != nil {
				return err
			}
			part := map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
			if err := emitter.sse("response.content_part.added", map[string]any{"type": "response.content_part.added", "item_id": emitter.textItemID, "output_index": emitter.textOutput, "content_index": 0, "part": part, "sequence_number": emitter.nextSequence()}); err != nil {
				return err
			}
		}
		return emitter.responseDelta("response.output_text.delta", emitter.textItemID, emitter.textOutput, delta)
	}
	return nil
}

func (emitter *bridgeStreamEmitter) emitReasoning(delta string) error {
	if err := emitter.startReasoning(); err != nil {
		return err
	}
	switch emitter.target {
	case Chat:
		return emitter.emitFragment(chatFragment{Reasoning: delta}, nil, "")
	case Anthropic:
		return emitter.sse("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": emitter.reasoningIndex,
			"delta": map[string]any{"type": "thinking_delta", "thinking": delta},
		})
	case Responses:
		return emitter.responseDelta("response.reasoning_summary_text.delta", emitter.reasoningItemID, emitter.reasoningOutput, delta)
	}
	return nil
}

func (emitter *bridgeStreamEmitter) emitReasoningSignature(signature string) error {
	if err := emitter.startReasoning(); err != nil {
		return err
	}
	switch emitter.target {
	case Chat:
		return emitter.chatChunk(map[string]any{"reasoning_signature": signature}, nil)
	case Anthropic:
		return emitter.sse("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": emitter.reasoningIndex,
			"delta": map[string]any{"type": "signature_delta", "signature": signature},
		})
	}
	return nil
}

func (emitter *bridgeStreamEmitter) reopenReasoning() {
	if emitter.reasoningClosed {
		emitter.reasoningClosed, emitter.reasoningOpen = false, false
		emitter.reasoning.Reset()
		emitter.reasoningEncrypted = ""
		emitter.reasoningSource = ""
		emitter.reasoningNative = nil
		emitter.reasoningSignature.Reset()
	}
}

func (emitter *bridgeStreamEmitter) startReasoning() error {
	if emitter.reasoningOpen || emitter.reasoningClosed {
		return nil
	}
	emitter.reasoningOpen = true
	switch emitter.target {
	case Anthropic:
		if emitter.textOpen {
			if err := emitter.sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": emitter.textIndex}); err != nil {
				return err
			}
			emitter.textOpen = false
		}
		emitter.reasoningIndex = emitter.nextAnthropic
		emitter.nextAnthropic++
		return emitter.sse("content_block_start", map[string]any{
			"type":          "content_block_start",
			"index":         emitter.reasoningIndex,
			"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""},
		})
	case Responses:
		if err := emitter.kept.Keep(0, 0, 1); err != nil {
			return err
		}
		emitter.reasoningItemID = identity.RandomID("rs", 12)
		emitter.reasoningOutput = emitter.nextOutput
		emitter.nextOutput++
		item := map[string]any{"id": emitter.reasoningItemID, "type": "reasoning", "status": "in_progress", "summary": []any{}}
		if err := emitter.sse("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": emitter.reasoningOutput, "item": item, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		part := map[string]any{"type": "summary_text", "text": ""}
		return emitter.sse("response.reasoning_summary_part.added", map[string]any{"type": "response.reasoning_summary_part.added", "item_id": emitter.reasoningItemID, "output_index": emitter.reasoningOutput, "summary_index": 0, "part": part, "sequence_number": emitter.nextSequence()})
	}
	return nil
}

func (emitter *bridgeStreamEmitter) finishReasoning() error {
	if !emitter.reasoningOpen || emitter.reasoningClosed {
		return nil
	}
	emitter.reasoningClosed = true
	text := emitter.reasoning.String()
	switch emitter.target {
	case Anthropic:
		return emitter.sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": emitter.reasoningIndex})
	case Responses:
		if err := emitter.sse("response.reasoning_summary_text.done", map[string]any{"type": "response.reasoning_summary_text.done", "text": text, "item_id": emitter.reasoningItemID, "output_index": emitter.reasoningOutput, "summary_index": 0, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		part := map[string]any{"type": "summary_text", "text": text}
		if err := emitter.sse("response.reasoning_summary_part.done", map[string]any{"type": "response.reasoning_summary_part.done", "item_id": emitter.reasoningItemID, "output_index": emitter.reasoningOutput, "summary_index": 0, "part": part, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		item := encodeResponsesReasoning(bridgeBlock{Kind: "reasoning", ID: emitter.reasoningItemID, Text: text, SealSource: emitter.reasoningSource, NativeThinking: emitter.reasoningNative, Signature: emitter.reasoningSignature.String(), Encrypted: emitter.reasoningEncrypted}, true)
		emitter.recordResponseItem(emitter.reasoningOutput, item)
		return emitter.sse("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": emitter.reasoningOutput, "item": item, "sequence_number": emitter.nextSequence()})
	}
	return nil
}

func (emitter *bridgeStreamEmitter) startTool(tool *bridgeStreamTool) error {
	if tool.Started || tool.Name == "" {
		return nil
	}
	if emitter.target == Responses || emitter.target == Anthropic {
		if err := emitter.finishReasoning(); err != nil {
			return err
		}
	}
	if emitter.target == Anthropic && emitter.textOpen {
		if err := emitter.sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": emitter.textIndex}); err != nil {
			return err
		}
		emitter.textOpen = false
	}
	tool.Started = true
	switch emitter.target {
	case Chat:
		return emitter.chatChunk(map[string]any{"tool_calls": []any{map[string]any{
			"index": tool.Index,
			"id":    tool.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      tool.Name,
				"arguments": "",
			},
		}}}, nil)
	case Responses:
		tool.Index = emitter.nextOutput
		emitter.nextOutput++
		item := map[string]any{"id": tool.ItemID, "type": "function_call", "status": "in_progress", "arguments": "", "call_id": tool.ID, "name": tool.Name}
		return emitter.sse("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": tool.Index, "item": item, "sequence_number": emitter.nextSequence()})
	case Anthropic:
		tool.AnthropicIndex = emitter.nextAnthropic
		emitter.nextAnthropic++
		return emitter.sse("content_block_start", map[string]any{
			"type": "content_block_start", "index": tool.AnthropicIndex,
			"content_block": map[string]any{"type": "tool_use", "id": tool.ID, "name": tool.Name, "input": map[string]any{}},
		})
	}
	return nil
}

func (emitter *bridgeStreamEmitter) emitToolDelta(tool *bridgeStreamTool, delta string) error {
	if delta == "" {
		return nil
	}
	switch emitter.target {
	case Chat:
		return emitter.emitFragment(chatFragment{}, tool, delta)
	case Responses:
		return emitter.responseDelta("response.function_call_arguments.delta", tool.ItemID, tool.Index, delta)
	case Anthropic:
		return emitter.sse("content_block_delta", map[string]any{"type": "content_block_delta", "index": tool.AnthropicIndex, "delta": map[string]any{"type": "input_json_delta", "partial_json": delta}})
	}
	return nil
}

func (emitter *bridgeStreamEmitter) emitPendingToolArguments(tool *bridgeStreamTool) error {
	if !tool.Started {
		return nil
	}
	arguments := tool.Arguments.String()
	if tool.EmittedArguments >= len(arguments) {
		return nil
	}
	delta := arguments[tool.EmittedArguments:]
	tool.EmittedArguments = len(arguments)
	if err := emitter.emitToolDelta(tool, delta); err != nil {
		return err
	}
	// Responses needs complete arguments in its done events. Chat/Messages
	// have already sent this prefix and only need any future unsent fragment.
	if emitter.target != Responses {
		tool.Arguments.Reset()
		tool.EmittedArguments = 0
	}
	return nil
}

func (emitter *bridgeStreamEmitter) Finish() error {
	if emitter.done {
		return nil
	}
	emitter.done = true
	if !emitter.started {
		if err := emitter.start(); err != nil {
			return err
		}
	}
	if emitter.stop == "" {
		if len(emitter.order) > 0 {
			emitter.stop = "tool_calls"
		} else {
			emitter.stop = "stop"
		}
	}
	if isToolStop(emitter.stop) && !emitter.anyToolStarted() {
		// Same phantom-tool-call guard as encodeBridgeResponse, for the
		// streaming path: a tool_use stop reason with zero tool_use
		// content blocks ends the client turn silently.
		emitter.stop = "stop"
	}
	if err := emitter.finishReasoning(); err != nil {
		return err
	}
	switch emitter.target {
	case Chat:
		if err := emitter.chatChunk(map[string]any{}, chatStop(emitter.stop)); err != nil {
			return err
		}
		if err := emitter.sse("", map[string]any{
			"id":      asPrefix(emitter.id, "chatcmpl"),
			"object":  "chat.completion.chunk",
			"created": emitter.created,
			"model":   emitter.model,
			"choices": []any{},
			"usage":   openAIUsage(emitter.usage),
		}); err != nil {
			return err
		}
		return emitter.rawSSE("", "[DONE]")

	case Anthropic:
		if emitter.textOpen {
			if err := emitter.sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": emitter.textIndex}); err != nil {
				return err
			}
		}
		for _, key := range emitter.order {
			tool := emitter.tools[key]
			if err := emitter.startTool(tool); err != nil {
				return err
			}
			if err := emitter.emitPendingToolArguments(tool); err != nil {
				return err
			}
			if tool.Started {
				if err := emitter.sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": tool.AnthropicIndex}); err != nil {
					return err
				}
			}
		}
		if err := emitter.sse("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": anthropicStop(emitter.stop), "stop_sequence": nil},
			"usage": anthropicUsage(emitter.usage),
		}); err != nil {
			return err
		}
		return emitter.sse("message_stop", map[string]any{"type": "message_stop"})

	case Responses:
		if err := emitter.finishResponsesItems(); err != nil {
			return err
		}
		response := bridgeResponse{
			ID:      emitter.id,
			Model:   emitter.model,
			Stop:    emitter.stop,
			Usage:   emitter.usage,
			Created: emitter.created,
		}
		completed := encodeBridgeResponse(Responses, response)
		completed["output"] = emitter.responseOutput
		terminal := "response." + fmt.Sprint(completed["status"])
		return emitter.sse(terminal, map[string]any{"type": terminal, "response": completed, "sequence_number": emitter.nextSequence()})
	}
	return nil
}

func (emitter *bridgeStreamEmitter) finishResponsesItems() error {
	if emitter.textOpen {
		text := emitter.text.String()
		if err := emitter.sse("response.output_text.done", map[string]any{"type": "response.output_text.done", "text": text, "item_id": emitter.textItemID, "output_index": emitter.textOutput, "content_index": 0, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
		if err := emitter.sse("response.content_part.done", map[string]any{"type": "response.content_part.done", "item_id": emitter.textItemID, "output_index": emitter.textOutput, "content_index": 0, "part": part, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		item := map[string]any{"id": emitter.textItemID, "type": "message", "status": "completed", "role": "assistant", "content": []any{part}}
		emitter.recordResponseItem(emitter.textOutput, item)
		if err := emitter.sse("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": emitter.textOutput, "item": item, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
	}
	for _, key := range emitter.order {
		tool := emitter.tools[key]
		arguments := tool.Arguments.String()
		if arguments == "" {
			arguments = "{}"
		}
		if err := emitter.startTool(tool); err != nil {
			return err
		}
		if err := emitter.emitPendingToolArguments(tool); err != nil {
			return err
		}
		if err := emitter.sse("response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "arguments": arguments, "item_id": tool.ItemID, "output_index": tool.Index, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
		item := map[string]any{"id": tool.ItemID, "type": "function_call", "status": "completed", "arguments": arguments, "call_id": tool.ID, "name": tool.Name}
		emitter.recordResponseItem(tool.Index, item)
		if err := emitter.sse("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": tool.Index, "item": item, "sequence_number": emitter.nextSequence()}); err != nil {
			return err
		}
	}
	return nil
}

func (emitter *bridgeStreamEmitter) recordResponseItem(index int, item map[string]any) {
	for len(emitter.responseOutput) <= index {
		emitter.responseOutput = append(emitter.responseOutput, nil)
	}
	emitter.responseOutput[index] = item
}

func (emitter *bridgeStreamEmitter) chatChunk(delta map[string]any, finish any) error {
	return emitter.sse("", map[string]any{
		"id":      asPrefix(emitter.id, "chatcmpl"),
		"object":  "chat.completion.chunk",
		"created": emitter.created,
		"model":   emitter.model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	})
}

func (emitter *bridgeStreamEmitter) responsesBase(status string, output []any) map[string]any {
	return map[string]any{
		"id":         asPrefix(emitter.id, "resp"),
		"object":     "response",
		"created_at": emitter.created,
		"status":     status,
		"model":      emitter.model,
		"output":     output,
		"error":      nil,
	}
}

func (emitter *bridgeStreamEmitter) nextSequence() int {
	sequence := emitter.sequence
	emitter.sequence++
	return sequence
}

func (emitter *bridgeStreamEmitter) sse(eventName string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return emitter.rawSSE(eventName, string(data))
}

func (emitter *bridgeStreamEmitter) responseDelta(eventName, itemID string, index int, delta string) error {
	if emitter.responseFragment == nil {
		f := &responseFrameWriter{}
		f.encoder = json.NewEncoder(&f.buf)
		emitter.responseFragment = f
	}
	f := emitter.responseFragment
	f.frame = responseDeltaFrame{Type: eventName, ItemID: itemID, Delta: delta, OutputIndex: index, SequenceNumber: emitter.nextSequence()}
	switch eventName {
	case "response.output_text.delta":
		f.frame.ContentIndex = &f.zero
	case "response.reasoning_summary_text.delta":
		f.frame.SummaryIndex = &f.zero
	}
	f.buf.Reset()
	f.buf.WriteString("event: ")
	f.buf.WriteString(eventName)
	f.buf.WriteString("\ndata: ")
	err := f.encoder.Encode(&f.frame)
	f.frame = responseDeltaFrame{}
	if err != nil {
		return err
	}
	f.buf.WriteByte('\n')
	if _, err := emitter.w.Write(f.buf.Bytes()); err != nil {
		return downstreamStreamError{err}
	}
	if f.buf.Cap() > 64<<10 {
		emitter.responseFragment = nil
	}
	if err := emitter.flush(); err != nil {
		return downstreamStreamError{err}
	}
	return nil
}

func (emitter *bridgeStreamEmitter) rawSSE(eventName, data string) error {
	if eventName != "" {
		if _, err := fmt.Fprintf(emitter.w, "event: %s\n", eventName); err != nil {
			return downstreamStreamError{err}
		}
	}
	if _, err := fmt.Fprintf(emitter.w, "data: %s\n\n", data); err != nil {
		return downstreamStreamError{err}
	}
	if err := emitter.flush(); err != nil {
		return downstreamStreamError{err}
	}
	return nil
}

func mergeBridgeUsage(destination *Usage, source Usage) {
	destination.consumed = destination.consumed || source.consumed || destination.Total > 0 || source.Total > 0
	destination.InvalidTokens = destination.InvalidTokens || source.InvalidTokens
	if source.FinishReason != "" {
		destination.FinishReason = source.FinishReason
	}
	if source.InputKnown || source.Input != 0 {
		destination.Input = source.Input
	}
	if source.OutputKnown || source.Output != 0 {
		destination.Output = source.Output
	}
	if source.InputKnown || source.OutputKnown {
		destination.Total = source.Total
	} else if source.Total != 0 {
		destination.Total = max(destination.Total, source.Total)
	}
	destination.InputKnown = destination.InputKnown || source.InputKnown
	destination.OutputKnown = destination.OutputKnown || source.OutputKnown
	if source.CachedKnown || source.Cached != 0 {
		destination.Cached = source.Cached
	}
	destination.CachedKnown = destination.CachedKnown || source.CachedKnown
	if source.CacheCreationKnown || source.CacheCreation != 0 {
		destination.CacheCreation = source.CacheCreation
	}
	destination.CacheCreationKnown = destination.CacheCreationKnown || source.CacheCreationKnown
	if source.CreationBreakdown.FiveMinutes != nil {
		destination.CreationBreakdown.FiveMinutes = source.CreationBreakdown.FiveMinutes
	}
	if source.CreationBreakdown.OneHour != nil {
		destination.CreationBreakdown.OneHour = source.CreationBreakdown.OneHour
	}
	if source.ReasoningKnown || source.Reasoning != 0 {
		destination.Reasoning = source.Reasoning
	}
	destination.ReasoningKnown = destination.ReasoningKnown || source.ReasoningKnown
	destination.Total = max(destination.Total, destination.Input+destination.Output)
}

func (emitter *bridgeStreamEmitter) emitRedactedThinking(data string) error {
	if err := emitter.finishReasoning(); err != nil {
		return err
	}
	index := emitter.nextAnthropic
	emitter.nextAnthropic++
	if err := emitter.sse("content_block_start", map[string]any{"type": "content_block_start", "index": index, "content_block": emitter.redactedThinkingBlock(data)}); err != nil {
		return err
	}
	return emitter.sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
}

func (emitter *bridgeStreamEmitter) redactedThinkingBlock(data string) map[string]any {
	block := maps.Clone(emitter.reasoningNative)
	if block == nil {
		block = map[string]any{}
	}
	block["type"] = "redacted_thinking"
	block["data"] = data
	return block
}
