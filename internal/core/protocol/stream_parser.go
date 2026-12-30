package protocol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"unicode/utf8"

	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/tokenusage"
)

type bridgeStreamParser struct {
	kept                     streamwatch.ReplyBudget
	limitErr                 error
	argumentsGuard           ToolArgumentGuard
	chatIndexes              ToolCallIndexes
	chatOutput, chatFinish   bool
	chatNeedsDone            bool
	captureResponsesEvent    func(string, map[string]any)
	usageSnapshot            map[string]any
	responseReasonHashes     map[string]hash.Hash
	responseReasoningDone    map[string]bool
	anthropicThinking        map[string]bool
	generationCtx            context.Context
	rewrite                  func(map[string]any) error
	protocol                 Protocol
	started                  bool
	tools                    map[string]bool
	toolIDs                  map[string]string
	toolNames                map[string]string
	toolOrder                []string
	responseArgs             map[string]bool
	responseTextSeen         map[responseTextKey]bool
	refusals                 *responseRefusals
	translateResponseCalls   bool
	peekResponseTools        bool
	responseCustomCalls      map[string]*responseCustomCall
	responseCustomIndexes    map[int]*responseCustomCall
	responseReasoning        map[string]bool
	responseSummaryParts     map[string]responseSummaryPart
	captureResponsesTerminal func(map[string]any)
}

type responseTextKey struct {
	item, part int
	refusal    bool
}

type refusalSpan struct {
	start int
	done  bool
}

type responseRefusals struct {
	sent  strings.Builder
	spans map[responseTextKey]refusalSpan
}

func (p *bridgeStreamParser) refusal(key responseTextKey, value string, delta bool) []bridgeStreamEvent {
	if value == "" || p.limitErr != nil {
		return nil
	}
	if p.refusals == nil {
		p.refusals = &responseRefusals{spans: make(map[responseTextKey]refusalSpan)}
	}
	r := p.refusals
	item := responseTextKey{item: key.item, refusal: true, part: -1}
	parent, exists := r.spans[item]
	if !exists {
		if p.limitErr = p.kept.Keep(0, 0, 1); p.limitErr != nil {
			return nil
		}
		parent.start = r.sent.Len()
		r.spans[item] = parent
	}
	if parent.done && key != item {
		return nil
	}
	span, ok := r.spans[key]
	if !ok {
		if p.limitErr = p.kept.Keep(0, 0, 1); p.limitErr != nil {
			return nil
		}
		span.start = r.sent.Len()
	}
	if delta {
		if span.done {
			return nil
		}
	} else {
		value, ok = strings.CutPrefix(value, r.sent.String()[span.start:])
		if !ok {
			return nil
		}
		span.done = true
	}
	r.spans[key] = span
	if value == "" {
		return nil
	}
	if p.limitErr = p.kept.Keep(len(value), 0, 0); p.limitErr != nil {
		return nil
	}
	r.sent.WriteString(value)
	return []bridgeStreamEvent{{Kind: "text", Text: value}}
}

func (p *bridgeStreamParser) responseText(key responseTextKey, value string, delta bool) []bridgeStreamEvent {
	if key.refusal && p.translateResponseCalls {
		return p.refusal(key, value, delta)
	}
	if value == "" || !delta && p.responseTextSeen[key] {
		return nil
	}
	if p.translateResponseCalls {
		if p.responseTextSeen == nil {
			p.responseTextSeen = make(map[responseTextKey]bool)
		}
		p.responseTextSeen[key] = true
	}
	return []bridgeStreamEvent{{Kind: "text", Text: value}}
}

type responseSummaryPart struct {
	index          int
	indexed, added bool
}

type responseCustomCall struct {
	key                  string
	emittedInput, closed bool
}

func (parser *bridgeStreamParser) confirmedChatFinish(stop string) bool {
	if parser == nil || parser.protocol != Chat || !parser.chatFinish || parser.chatNeedsDone {
		return false
	}
	switch stop {
	case "stop", "tool_calls", "function_call", "length", "content_filter", "content-filter":
		return true
	default:
		return false
	}
}

func (parser *bridgeStreamParser) Parse(eventName, data string) ([]bridgeStreamEvent, error) {
	if data == "[DONE]" {
		if parser.protocol != Chat {
			return nil, fmt.Errorf("unexpected [DONE] terminator for %s stream", parser.protocol)
		}
		if parser.rewrite != nil {
			if err := parser.rewrite(nil); err != nil {
				return nil, err
			}
		}
		if !parser.chatOutput && !parser.chatFinish {
			return []bridgeStreamEvent{{Kind: "error", Error: "upstream returned an empty Chat stream without finish_reason", ErrorType: "empty_response"}}, nil
		}
		return []bridgeStreamEvent{{Kind: "done"}}, nil
	}
	if parser.protocol == Chat && parser.started && !parser.chatFinish && parser.rewrite == nil && eventName != "error" {
		if ev, ok := parser.simpleChatDelta(data); ok {
			return []bridgeStreamEvent{ev}, nil
		}
	}
	var value map[string]any
	if err := jsonutil.UnmarshalPayload([]byte(data), &value); err != nil {
		return nil, fmt.Errorf("invalid upstream SSE JSON: %w", err)
	}
	parser.observeGeneration(eventName, value)
	if parser.rewrite != nil {
		if err := parser.rewrite(value); err != nil {
			return nil, err
		}
	}
	var events []bridgeStreamEvent
	var err error
	switch parser.protocol {
	case Chat:
		events = parser.parseChatEvent(eventName, value)
	case Anthropic:
		events, err = parser.parseAnthropicEvent(eventName, value)
	case Responses:
		events = parser.parseResponses(eventName, value)
	default:
		return nil, fmt.Errorf("unsupported stream protocol %q", parser.protocol)
	}
	if len(events) == 1 && events[0].Kind == "error" {
		if counts := jsonutil.MapAt(value, "usage"); len(counts) > 0 {
			usage := parser.readUsage(counts, parser.protocol == Anthropic)
			events = []bridgeStreamEvent{{Kind: "usage", Usage: &usage}, events[0]}
		}
	}
	if parser.limitErr != nil || parser.chatIndexes.Err() != nil ||
		len(parser.tools)+len(parser.anthropicThinking)+len(parser.responseTextSeen)+max(len(parser.responseReasoning), len(parser.responseReasoningDone)) > streamwatch.MaxReplyItems ||
		max(len(parser.responseCustomCalls), len(parser.responseCustomIndexes), len(parser.responseArgs)) > streamwatch.MaxReplyItems {
		return events, streamwatch.ErrReplyLimit
	}
	for i := range events {
		if events[i].SealSource == "" {
			events[i].SealSource = parser.protocol
		}
	}
	if !parser.peekResponseTools && parser.argumentsGuard.frame(parser.protocol, eventName, value) {
		return []bridgeStreamEvent{toolLoopEvent()}, nil
	}
	return events, err
}

func (parser *bridgeStreamParser) observeGeneration(eventName string, value map[string]any) {
	if parser.generationCtx == nil {
		return
	}
	generated, visible := false, false
	kind := jsonutil.FirstString(jsonutil.StringAt(value, "type"), eventName)
	switch parser.protocol {
	case Chat:
		generated, visible = streamwatch.ChatGeneration(value)
	case Anthropic:
		if kind == "content_block_delta" {
			delta := jsonutil.MapAt(value, "delta")
			visible = strings.TrimSpace(jsonutil.StringAt(delta, "text")) != ""
			for _, key := range []string{"text", "thinking", "partial_json"} {
				generated = generated || jsonutil.StringAt(delta, key) != ""
			}
		}
	case Responses:
		switch kind {
		case "response.output_text.delta", "response.refusal.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			generated = jsonutil.StringAt(value, "delta") != ""
			visible = (kind == "response.output_text.delta" || kind == "response.refusal.delta") && strings.TrimSpace(jsonutil.StringAt(value, "delta")) != ""
		}
	}
	if generated {
		streamwatch.Generation(parser.generationCtx, visible)
	}
}

func (parser *bridgeStreamParser) parseChat(value map[string]any) []bridgeStreamEvent {
	return parser.parseChatEvent("", value)
}

func (parser *bridgeStreamParser) parseChatEvent(eventName string, value map[string]any) []bridgeStreamEvent {
	parser.chatIndexes.NormalizeChunk(value)
	events := make([]bridgeStreamEvent, 0, 4)
	if eventName == "error" {
		return []bridgeStreamEvent{streamFault(value, "upstream Chat stream error")}
	}
	if rawError, exists := value["error"]; exists && rawError != nil {
		return []bridgeStreamEvent{streamFault(value, "upstream Chat stream error")}
	}
	if !parser.started {
		if id := jsonutil.StringAt(value, "id"); id != "" {
			parser.started = true
			events = append(events, bridgeStreamEvent{Kind: "start", ResponseID: id, Model: jsonutil.StringAt(value, "model")})
		}
	}
	if usageMap := jsonutil.MapAt(value, "usage"); len(usageMap) > 0 {
		usage := parser.readUsage(usageMap, false)
		events = append(events, bridgeStreamEvent{Kind: "usage", Usage: &usage})
	}
	choices := jsonutil.SliceAt(value, "choices")
	if parser.chatIndexes.Err() != nil || len(choices) > streamwatch.MaxReplyItems {
		parser.limitErr = streamwatch.ErrReplyLimit
		return events
	}
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		if parser.chatFinish || len(choices) != 1 || choice == nil || choice["index"] != nil && choice["index"] != float64(0) && choice["index"] != 0 {
			parser.chatNeedsDone = true
		}
		delta := jsonutil.MapAt(choice, "delta")
		if !parser.chatOutput {
			for _, key := range []string{"content", "refusal", "reasoning", "reasoning_content", "reasoning_text", "reasoning_details", "tool_calls", "function_call"} {
				switch v := delta[key].(type) {
				case string:
					parser.chatOutput = parser.chatOutput || v != ""
				case []any:
					parser.chatOutput = parser.chatOutput || len(v) > 0
				case map[string]any:
					parser.chatOutput = parser.chatOutput || len(v) > 0
				}
			}
		}
		reasoning := jsonutil.StringAt(delta, "reasoning_content")
		if reasoning == "" {
			reasoning = jsonutil.StringAt(delta, "reasoning")
			if reasoning == "" {
				reasoning = jsonutil.StringAt(delta, "reasoning_text")
			}
		}
		if reasoning != "" {
			events = append(events, bridgeStreamEvent{Kind: "reasoning", Text: reasoning})
		}
		if text := jsonutil.StringAt(delta, "content"); text != "" {
			events = append(events, bridgeStreamEvent{Kind: "text", Text: text})
		}
		if refusal := jsonutil.StringAt(delta, "refusal"); refusal != "" {
			events = append(events, bridgeStreamEvent{Kind: "text", Text: refusal})
		}
		for _, rawCall := range jsonutil.SliceAt(delta, "tool_calls") {
			call, _ := rawCall.(map[string]any)
			key := fmt.Sprint(jsonutil.FirstAny(call["index"], jsonutil.StringAt(call, "id")))
			function := jsonutil.MapAt(call, "function")
			id := jsonutil.StringAt(call, "id")
			if _, seen := parser.tools[key]; !seen {
				parser.tools[key] = false
				parser.toolOrder = append(parser.toolOrder, key)
			}
			if id != "" {
				parser.toolIDs[key] = id
			}
			if name := jsonutil.StringAt(function, "name"); name != "" {
				if parser.kept.Keep(0, len(name), 0) != nil {
					parser.limitErr = streamwatch.ErrReplyLimit
					return events
				}
				parser.toolNames[key] = mergeToolName(parser.toolNames[key], name)
			}
			if arguments := jsonutil.StringAt(function, "arguments"); arguments != "" {
				if !parser.tools[key] && parser.toolNames[key] != "" {
					parser.tools[key] = true
					events = append(events, bridgeStreamEvent{Kind: "tool_start", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key]})
				}
				events = append(events, bridgeStreamEvent{Kind: "tool_delta", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key], Text: arguments})
			}
		}
		if stop := jsonutil.StringAt(choice, "finish_reason"); stop != "" {
			parser.chatFinish = true
			if isStreamErrorFinish(stop) {
				events = append(events, streamFault(choice, "upstream Chat stream failed", value))
				continue
			}
			for _, key := range parser.toolOrder {
				if !parser.tools[key] && parser.toolNames[key] != "" {
					parser.tools[key] = true
					events = append(events, bridgeStreamEvent{Kind: "tool_start", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key]})
				}
			}
			events = append(events, bridgeStreamEvent{Kind: "finish", Stop: stop})
		}
	}
	return events
}

func (parser *bridgeStreamParser) parseAnthropic(value map[string]any) ([]bridgeStreamEvent, error) {
	return parser.parseAnthropicEvent("", value)
}

func (parser *bridgeStreamParser) readUsage(usage map[string]any, native bool) Usage {
	if parser.usageSnapshot != nil {
		usage = tokenusage.Merge(parser.usageSnapshot, usage)
	}
	parser.usageSnapshot = usage
	if native {
		return decodeAnthropicUsage(usage)
	}
	return decodeOpenAIUsage(usage)
}

func (parser *bridgeStreamParser) parseAnthropicEvent(eventName string, value map[string]any) ([]bridgeStreamEvent, error) {
	typeName := jsonutil.StringAt(value, "type")
	if typeName == "" {
		typeName = eventName
	}
	switch typeName {
	case "message_start":
		message := jsonutil.MapAt(value, "message")
		events := []bridgeStreamEvent{{Kind: "start", ResponseID: jsonutil.StringAt(message, "id"), Model: jsonutil.StringAt(message, "model")}}
		if usageMap := jsonutil.MapAt(message, "usage"); len(usageMap) > 0 {
			usage := parser.readUsage(usageMap, true)
			events = append(events, bridgeStreamEvent{Kind: "usage", Usage: &usage})
		}
		return events, nil
	case "content_block_start":
		block := jsonutil.MapAt(value, "content_block")
		key := fmt.Sprint(value["index"])
		switch jsonutil.StringAt(block, "type") {
		case "thinking":
			if parser.anthropicThinking == nil {
				parser.anthropicThinking = map[string]bool{}
			}
			parser.anthropicThinking[key] = true
			events := []bridgeStreamEvent{{Kind: "reasoning_start", NativeThinking: block}}
			if thinking := jsonutil.StringAt(block, "thinking"); thinking != "" {
				events = append(events, bridgeStreamEvent{Kind: "reasoning", Text: thinking})
			}
			if signature := jsonutil.StringAt(block, "signature"); signature != "" {
				events = append(events, bridgeStreamEvent{Kind: "reasoning_signature", Signature: signature})
			}
			return events, nil
		case "redacted_thinking":
			if parser.anthropicThinking == nil {
				parser.anthropicThinking = map[string]bool{}
			}
			parser.anthropicThinking[key] = true
			return []bridgeStreamEvent{{Kind: "reasoning_start", NativeThinking: block}, {Kind: "reasoning", Encrypted: jsonutil.StringAt(block, "data")}}, nil
		case "tool_use":
			parser.tools[key] = true
			return []bridgeStreamEvent{{Kind: "tool_start", ToolKey: key, ToolID: jsonutil.StringAt(block, "id"), ToolName: jsonutil.StringAt(block, "name")}}, nil
		case "text":
			if text := jsonutil.StringAt(block, "text"); text != "" {
				return []bridgeStreamEvent{{Kind: "text", Text: text}}, nil
			}
		}
	case "content_block_delta":
		delta := jsonutil.MapAt(value, "delta")
		key := fmt.Sprint(value["index"])
		switch jsonutil.StringAt(delta, "type") {
		case "thinking_delta":
			return []bridgeStreamEvent{{Kind: "reasoning", Text: jsonutil.StringAt(delta, "thinking")}}, nil
		case "signature_delta":
			return []bridgeStreamEvent{{Kind: "reasoning_signature", Signature: jsonutil.StringAt(delta, "signature")}}, nil
		case "text_delta":
			return []bridgeStreamEvent{{Kind: "text", Text: jsonutil.StringAt(delta, "text")}}, nil
		case "input_json_delta":
			return []bridgeStreamEvent{{Kind: "tool_delta", ToolKey: key, Text: jsonutil.StringAt(delta, "partial_json")}}, nil
		}
	case "content_block_stop":
		key := fmt.Sprint(value["index"])
		if parser.anthropicThinking[key] {
			delete(parser.anthropicThinking, key)
			return []bridgeStreamEvent{{Kind: "reasoning_end"}}, nil
		}
	case "message_delta":
		events := make([]bridgeStreamEvent, 0, 2)
		if usageMap := jsonutil.MapAt(value, "usage"); len(usageMap) > 0 {
			usage := parser.readUsage(usageMap, true)
			events = append(events, bridgeStreamEvent{Kind: "usage", Usage: &usage})
		}
		if stop := jsonutil.StringAt(value, "delta", "stop_reason"); stop != "" {
			if isStreamErrorFinish(stop) {
				events = append(events, bridgeStreamEvent{Kind: "error", Error: "upstream Anthropic stream failed", ErrorType: "upstream_error"})
				return events, nil
			}
			events = append(events, bridgeStreamEvent{Kind: "finish", Stop: canonicalAnthropicStop(stop)})
		}
		return events, nil
	case "message_stop":
		return []bridgeStreamEvent{{Kind: "done"}}, nil
	case "error":
		return []bridgeStreamEvent{streamFault(value, "upstream Anthropic stream error")}, nil
	}
	return nil, nil
}

func (p *bridgeStreamParser) messageParts(item map[string]any, index int, refusals *strings.Builder) []bridgeStreamEvent {
	var events []bridgeStreamEvent
	for i, raw := range jsonutil.SliceAt(item, "content") {
		part, _ := raw.(map[string]any)
		switch jsonutil.StringAt(part, "type") {
		case "output_text", "text":
			key := responseTextKey{item: index, part: i}
			events = append(events, p.responseText(key, jsonutil.StringAt(part, "text"), false)...)
		case "refusal":
			text := jsonutil.StringAt(part, "refusal")
			if len(text) > streamwatch.MaxReplyText-refusals.Len() {
				p.limitErr = streamwatch.ErrReplyLimit
				return nil
			}
			refusals.WriteString(text)
		}
	}
	return events
}

func (parser *bridgeStreamParser) parseResponses(eventName string, value map[string]any) []bridgeStreamEvent {
	if parser.limitErr != nil {
		return nil
	}
	typeName := jsonutil.StringAt(value, "type")
	if typeName == "" {
		typeName = eventName
	}
	if parser.captureResponsesEvent != nil {
		parser.captureResponsesEvent(typeName, value)
	}
	switch typeName {
	case "response.output_item.added", "response.output_item.done", "response.function_call_arguments.delta",
		"response.function_call_arguments.done", "response.reasoning_summary_text.delta",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		item := jsonutil.MapAt(value, "item")
		n := len(jsonutil.StringAt(value, "item_id")) + len(jsonutil.StringAt(item, "id")) + len(jsonutil.StringAt(item, "call_id")) + len(jsonutil.StringAt(item, "name"))
		if n > 0 {
			parser.limitErr = parser.kept.Keep(0, n, 0)
		}
		if parser.limitErr != nil || len(jsonutil.SliceAt(item, "content")) > streamwatch.MaxReplyItems {
			parser.limitErr = streamwatch.ErrReplyLimit
			return nil
		}
	}
	if parser.translateResponseCalls {
		switch typeName {
		case "response.output_item.added", "response.output_item.done":
			item := jsonutil.MapAt(value, "item")
			kind := jsonutil.StringAt(item, "type")
			if kind == "custom_tool_call" {
				return parser.translateResponseCall(value, item, typeName)
			}
			if clientOnlyResponsesItem(item) {
				return []bridgeStreamEvent{unsupportedResponsesItem(kind)}
			}
		case "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
			return parser.translateResponseCall(value, nil, typeName)
		}
	}
	switch typeName {
	case "error":
		return []bridgeStreamEvent{streamFault(value, "upstream Responses stream error")}
	case "response.created", "response.in_progress":
		response := jsonutil.MapAt(value, "response")
		var events []bridgeStreamEvent
		if typeName == "response.created" {
			events = append(events, bridgeStreamEvent{Kind: "start", ResponseID: jsonutil.StringAt(response, "id"), Model: jsonutil.StringAt(response, "model")})
		}
		if u := jsonutil.MapAt(response, "usage"); len(u) > 0 {
			usage := parser.readUsage(u, false)
			events = append(events, bridgeStreamEvent{Kind: "usage", Usage: &usage})
		}
		return events
	case "response.output_text.delta", "response.refusal.delta":
		key := responseTextKey{jsonutil.IntAt(value, "output_index"), jsonutil.IntAt(value, "content_index"), typeName == "response.refusal.delta"}
		return parser.responseText(key, jsonutil.StringAt(value, "delta"), true)
	case "response.content_part.done":
		part := jsonutil.MapAt(value, "part")
		if parser.translateResponseCalls && jsonutil.StringAt(part, "type") == "refusal" {
			key := responseTextKey{jsonutil.IntAt(value, "output_index"), jsonutil.IntAt(value, "content_index"), true}
			return parser.refusal(key, jsonutil.StringAt(part, "refusal"), false)
		}
	case "response.output_text.done", "response.refusal.done":
		if parser.translateResponseCalls {
			key := responseTextKey{jsonutil.IntAt(value, "output_index"), jsonutil.IntAt(value, "content_index"), typeName == "response.refusal.done"}
			if key.refusal {
				return parser.responseText(key, jsonutil.StringAt(value, "refusal"), false)
			}
			return parser.responseText(key, jsonutil.StringAt(value, "text"), false)
		}
	case "response.reasoning_summary_part.added":
		key := responseToolKey(value, nil)
		if parser.responseReasoning[key] && !parser.responseReasoningDone[key] {
			part := parser.responseSummaryParts[key]
			part.added = true
			parser.responseSummaryParts[key] = part
		}
	case "response.reasoning_summary_text.delta":
		key := responseToolKey(value, nil)
		text := jsonutil.StringAt(value, "delta")
		if text == "" || parser.responseReasoningDone[key] {
			return nil
		}
		i, ok := value["summary_index"].(float64)
		indexed := ok && i >= 0 && i == float64(int(i))
		part := parser.responseSummaryParts[key]
		if part.added || part.indexed && indexed && part.index != int(i) {
			text = "\n\n" + text
		}
		if parser.responseSummaryParts == nil {
			parser.responseSummaryParts = map[string]responseSummaryPart{}
		}
		parser.responseSummaryParts[key] = responseSummaryPart{index: int(i), indexed: indexed}
		parser.responseReasoning[key] = true
		if parser.responseReasonHashes == nil {
			parser.responseReasonHashes = map[string]hash.Hash{}
		}
		if parser.responseReasonHashes[key] == nil {
			parser.responseReasonHashes[key] = sha256.New()
		}
		_, _ = parser.responseReasonHashes[key].Write([]byte(text))
		return []bridgeStreamEvent{{Kind: "reasoning", Text: text}}
	case "response.output_item.added":
		item := jsonutil.MapAt(value, "item")
		if parser.peekResponseTools && jsonutil.StringAt(item, "type") == "custom_tool_call" {
			return []bridgeStreamEvent{{Kind: "tool_start", ToolID: jsonutil.StringAt(item, "call_id"), ToolName: responsesCallName(item)}}
		}
		if jsonutil.StringAt(item, "type") == "function_call" {
			key := responseToolKey(value, item)
			parser.rememberTool(key, jsonutil.FirstString(jsonutil.StringAt(item, "call_id"), jsonutil.StringAt(item, "id")), responsesCallName(item))
			if parser.toolNames[key] != "" {
				parser.tools[key] = true
				return []bridgeStreamEvent{{Kind: "tool_start", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key]}}
			}
		}
	case "response.function_call_arguments.delta":
		key := responseToolKey(value, nil)
		parser.responseArgs[key] = true
		return []bridgeStreamEvent{{Kind: "tool_delta", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key], Text: jsonutil.StringAt(value, "delta")}}
	case "response.function_call_arguments.done":
		key := responseToolKey(value, nil)
		if !parser.responseArgs[key] {
			parser.responseArgs[key] = true
			return []bridgeStreamEvent{{Kind: "tool_delta", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key], Text: jsonutil.StringAt(value, "arguments")}}
		}
	case "response.output_item.done":
		item := jsonutil.MapAt(value, "item")
		if parser.translateResponseCalls && jsonutil.StringAt(item, "type") == "message" {
			var refusals strings.Builder
			index := jsonutil.IntAt(value, "output_index")
			events := parser.messageParts(item, index, &refusals)
			key := responseTextKey{item: index, part: -1, refusal: true}
			return append(events, parser.refusal(key, refusals.String(), false)...)
		}
		if jsonutil.StringAt(item, "type") == "reasoning" {
			key := responseToolKey(value, item)
			if parser.responseReasoningDone[key] {
				return nil
			}
			if parser.responseReasoningDone == nil {
				parser.responseReasoningDone = map[string]bool{}
			}
			parser.responseReasoningDone[key] = true
			delete(parser.responseSummaryParts, key)
			blocks := decodeResponsesReasoning(item, true)
			seen := parser.responseReasonHashes[key]
			delete(parser.responseReasonHashes, key)
			if len(blocks) > 0 {
				text := blocks[0].Text
				var events []bridgeStreamEvent
				if parser.responseReasoning[key] {
					different := false
					if blocks[0].SealSource == Anthropic && blocks[0].Signature != "" {
						expected := sha256.Sum256([]byte(text))
						different = seen == nil || !bytes.Equal(seen.Sum(nil), expected[:])
					}
					if different {
						events = append(events, bridgeStreamEvent{Kind: "reasoning_start"})
					} else {
						text = ""
					}
				}
				return append(events, bridgeStreamEvent{Kind: "reasoning_state", Text: text, Encrypted: blocks[0].Encrypted, Signature: blocks[0].Signature, SealSource: blocks[0].SealSource, NativeThinking: blocks[0].NativeThinking}, bridgeStreamEvent{Kind: "reasoning_end"})
			}
			return nil
		}
		if jsonutil.StringAt(item, "type") == "function_call" {
			key := responseToolKey(value, item)
			parser.rememberTool(key, jsonutil.FirstString(jsonutil.StringAt(item, "call_id"), jsonutil.StringAt(item, "id")), responsesCallName(item))
			events := make([]bridgeStreamEvent, 0, 2)
			if !parser.tools[key] {
				parser.tools[key] = true
				events = append(events, bridgeStreamEvent{Kind: "tool_start", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key]})
			}
			if !parser.responseArgs[key] {
				if arguments := jsonutil.StringAt(item, "arguments"); arguments != "" {
					parser.responseArgs[key] = true
					events = append(events, bridgeStreamEvent{Kind: "tool_delta", ToolKey: key, Text: arguments})
				}
			}
			return events
		}
	case "response.completed", "response.incomplete", "response.failed", "response.done":
		response := jsonutil.MapAt(value, "response")
		usageMap := jsonutil.MapAt(response, "usage")
		if typeName == "response.failed" || jsonutil.StringAt(response, "status") == "failed" {
			fault := streamFault(response, streamErrorMessage(value, "upstream Responses request failed"), value)
			events := []bridgeStreamEvent{fault}
			if len(usageMap) > 0 {
				usage := parser.readUsage(usageMap, false)
				events = append([]bridgeStreamEvent{{Kind: "usage", Usage: &usage}}, events...)
			}
			return events
		}
		if parser.captureResponsesTerminal != nil {
			parser.captureResponsesTerminal(response)
		}
		var stop string
		if typeName == "response.incomplete" || jsonutil.StringAt(response, "status") == "incomplete" {
			stop = canonicalResponsesIncomplete(jsonutil.StringAt(response, "incomplete_details", "reason"))
		} else {
			stop = parser.responsesCompletedStop(response)
		}
		events := make([]bridgeStreamEvent, 0, 3)
		output := jsonutil.SliceAt(response, "output")
		if len(output) > streamwatch.MaxReplyItems {
			parser.limitErr = streamwatch.ErrReplyLimit
			if len(usageMap) > 0 {
				u := parser.readUsage(usageMap, false)
				return []bridgeStreamEvent{{Kind: "usage", Usage: &u}}
			}
			return nil
		}
		var terminalRefusal strings.Builder
		priorRefusal := parser.refusals
		known := len(output) == 0
		for i, raw := range output {
			item, _ := raw.(map[string]any)
			kind := jsonutil.StringAt(item, "type")
			if kind == "reasoning" {
				events = append(events, parser.parseResponses("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})...)
			}
			if !parser.translateResponseCalls {
				continue
			}
			if clientOnlyResponsesItem(item) {
				return []bridgeStreamEvent{unsupportedResponsesItem(kind)}
			}
			switch kind {
			case "message", "reasoning", "function_call", "custom_tool_call":
				known = true
			default:
				known = known || serverResponsesItem(item)
			}
			if kind == "message" && priorRefusal != nil {
				if len(jsonutil.SliceAt(item, "content")) > streamwatch.MaxReplyItems {
					parser.limitErr = streamwatch.ErrReplyLimit
					return nil
				}
				events = append(events, parser.messageParts(item, i, &terminalRefusal)...)
			} else if kind == "function_call" || kind == "custom_tool_call" || kind == "message" {
				events = append(events, parser.parseResponses("response.output_item.done", map[string]any{"output_index": float64(i), "item": item})...)
			}
		}
		if priorRefusal != nil && terminalRefusal.Len() > 0 {
			if tail, ok := strings.CutPrefix(terminalRefusal.String(), priorRefusal.sent.String()); ok && tail != "" {
				priorRefusal.sent.WriteString(tail)
				events = append(events, bridgeStreamEvent{Kind: "text", Text: tail})
			}
		}
		if parser.translateResponseCalls && !known {
			item, _ := output[0].(map[string]any)
			return []bridgeStreamEvent{unsupportedResponsesItem(jsonutil.StringAt(item, "type"))}
		}
		if parser.translateResponseCalls && stop != "length" && stop != "content_filter" {
			for _, call := range parser.responseCustomCalls {
				if !call.closed || parser.toolNames[call.key] == "" {
					return []bridgeStreamEvent{unsupportedResponsesItem("incomplete custom_tool_call")}
				}
			}
		}
		if len(usageMap) > 0 {
			usage := parser.readUsage(usageMap, false)
			events = append(events, bridgeStreamEvent{Kind: "usage", Usage: &usage})
		}
		return append(events, bridgeStreamEvent{Kind: "finish", Stop: stop, ReasoningContext: reasoningContext(response)}, bridgeStreamEvent{Kind: "done"})
	}
	return nil
}

func clientOnlyResponsesItem(item map[string]any) bool {
	switch jsonutil.StringAt(item, "type") {
	case "local_shell_call", "shell_call", "apply_patch_call", "computer_call", "mcp_approval_request":
		return true
	case "tool_search_call":
		return !serverResponsesItem(item)
	}
	return false
}

func unsupportedResponsesItem(kind string) bridgeStreamEvent {
	return bridgeStreamEvent{Kind: "error", ErrorType: "upstream_error", ErrorStatus: 502,
		Error: fmt.Sprintf("Responses output item %q cannot be delivered in the requested protocol", kind)}
}

func (parser *bridgeStreamParser) translateResponseCall(event, item map[string]any, kind string) []bridgeStreamEvent {
	if parser.responseCustomCalls == nil {
		parser.responseCustomCalls = map[string]*responseCustomCall{}
		parser.responseCustomIndexes = map[int]*responseCustomCall{}
	}
	key := responseToolKey(event, item)
	index, indexed := event["output_index"].(float64)
	call := parser.responseCustomCalls[key]
	if call == nil && indexed && kind != "response.output_item.added" {
		call = parser.responseCustomIndexes[int(index)]
	}
	if call == nil && item == nil && !indexed && jsonutil.StringAt(event, "item_id") == "" {
		for _, candidate := range parser.responseCustomCalls {
			if !candidate.closed {
				if call != nil && call != candidate {
					return []bridgeStreamEvent{unsupportedResponsesItem("ambiguous custom_tool_call input")}
				}
				call = candidate
			}
		}
	}
	if call == nil {
		call = &responseCustomCall{key: "custom:" + key}
	}
	parser.responseCustomCalls[key] = call
	if indexed {
		parser.responseCustomIndexes[int(index)] = call
	}
	key = call.key
	var events []bridgeStreamEvent
	if item != nil {
		parser.rememberTool(key, jsonutil.FirstString(jsonutil.StringAt(item, "call_id"), jsonutil.StringAt(item, "id")), responsesCallName(item))
		if !parser.tools[key] && parser.toolNames[key] != "" {
			parser.tools[key] = true
			events = append(events, bridgeStreamEvent{Kind: "tool_start", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key]})
		}
	}
	if call.closed {
		return events
	}
	args := ""
	switch kind {
	case "response.custom_tool_call_input.delta":
		value := jsonutil.StringAt(event, "delta")
		if value == "" {
			return events
		}
		encoded, _ := json.Marshal(value)
		if !call.emittedInput {
			args = `{"input":"`
		}
		args += string(encoded[1 : len(encoded)-1])
		call.emittedInput = true
	case "response.custom_tool_call_input.done", "response.output_item.done":
		if call.emittedInput {
			args = `"}`
		} else {
			input := jsonutil.StringAt(event, "input")
			if item != nil {
				input = jsonutil.StringAt(item, "input")
			}
			encoded, _ := json.Marshal(map[string]string{"input": input})
			args = string(encoded)
		}
		call.closed = true
	}
	if args != "" {
		events = append(events, bridgeStreamEvent{Kind: "tool_delta", ToolKey: key, ToolID: parser.toolIDs[key], ToolName: parser.toolNames[key], Text: args})
	}
	return events
}

// responsesCompletedStop decides how a finished Responses turn is reported
// downstream. The completed event carries no stop reason, so the function_call
// items in its output — or the tool calls observed earlier on the stream — are
// the only signal that the turn ended waiting for tool results. Defaulting to
// "stop" made every tool step terminate the downstream turn instead of chaining
// inside it.
func (parser *bridgeStreamParser) responsesCompletedStop(response map[string]any) string {
	for _, raw := range jsonutil.SliceAt(response, "output") {
		item, _ := raw.(map[string]any)
		kind := jsonutil.StringAt(item, "type")
		if kind == "function_call" || (kind == "custom_tool_call" && (parser.captureResponsesTerminal != nil || parser.translateResponseCalls)) {
			return "tool_calls"
		}
	}
	if len(parser.toolOrder) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func streamErrorMessage(value map[string]any, fallback string) string {
	if message := jsonutil.StringAt(value, "error", "message"); message != "" {
		return message
	}
	if message := jsonutil.StringAt(value, "message"); message != "" {
		return message
	}
	if message, ok := value["error"].(string); ok && message != "" {
		return message
	}
	return fallback
}

func streamFault(value map[string]any, fallback string, envelope ...map[string]any) bridgeStreamEvent {
	fault := bridgeStreamEvent{Kind: "error", Error: streamErrorMessage(value, fallback)}
	nested := jsonutil.MapAt(value, "error")
	objects := []map[string]any{nested, value}
	if len(envelope) > 0 {
		outerError := jsonutil.MapAt(envelope[0], "error")
		objects = append(objects, outerError, envelope[0])
		if nested == nil {
			nested = outerError
		}
	}
	for _, obj := range objects {
		if fault.ErrorCode == nil {
			switch code := obj["code"].(type) {
			case string:
				if code != "" && len(code) <= 128 {
					fault.ErrorCode = code
				}
			case float64:
				if code == float64(int64(code)) {
					fault.ErrorCode = code
				}
			}
		}
		if fault.ErrorStatus == 0 {
			for _, key := range []string{"status", "status_code", "http_status"} {
				if n, ok := obj[key].(float64); ok && n >= 400 && n <= 599 && n == float64(int(n)) {
					fault.ErrorStatus = int(n)
					break
				}
			}
		}
	}
	code, _ := fault.ErrorCode.(string)
	fault.ErrorType = jsonutil.FirstString(jsonutil.StringAt(nested, "type"), "upstream_error")
	kind, status := "", 0
	for _, name := range []string{code, fault.ErrorType} {
		switch name {
		case "rate_limit_error", "rate_limit_exceeded", "insufficient_quota", "quota_exceeded":
			kind, status = "rate_limit_error", 429
		case "context_length_exceeded", "invalid_request_error", "invalid_request":
			kind, status = "invalid_request_error", 400
		case "authentication_error", "invalid_api_key":
			kind, status = "authentication_error", 401
		case "permission_error":
			kind, status = "permission_error", 403
		case "overloaded_error", "server_is_overloaded":
			kind, status = "overloaded_error", 529
		case "server_error":
			kind, status = "upstream_error", 502
		}
		if status != 0 {
			break
		}
	}
	if fault.ErrorStatus == 0 {
		fault.ErrorStatus = status
		if fault.ErrorStatus == 0 && jsonutil.StringAt(nested, "type") == "upstream_error" {
			fault.ErrorStatus = 502
		}
	}
	if fault.ErrorType == "upstream_error" && kind != "" {
		fault.ErrorType = kind
	}
	return fault
}

func isStreamErrorFinish(stop string) bool {
	switch strings.ToLower(strings.TrimSpace(stop)) {
	case "error", "failed", "failure", "network_error", "server_error":
		return true
	default:
		return false
	}
}

func (parser *bridgeStreamParser) rememberTool(key, id, name string) {
	if _, seen := parser.tools[key]; !seen {
		parser.tools[key] = false
		parser.toolOrder = append(parser.toolOrder, key)
	}
	if id != "" {
		parser.toolIDs[key] = id
	}
	if name != "" {
		parser.toolNames[key] = name
	}
}

func mergeToolName(current, fragment string) string {
	if current == "" || fragment == current {
		return fragment
	}
	if strings.HasPrefix(fragment, current) {
		return fragment
	}
	return current + fragment
}

func responseToolKey(event map[string]any, item map[string]any) string {
	if item != nil {
		if id := jsonutil.StringAt(item, "id"); id != "" {
			return id
		}
	}
	if id := jsonutil.StringAt(event, "item_id"); id != "" {
		return id
	}
	return fmt.Sprint(event["output_index"])
}

// Only compact, single-choice continuations qualify. The full parser handles
// new tools, mixed deltas, usage, errors, and any unexpected members.
func (p *bridgeStreamParser) simpleChatDelta(data string) (bridgeStreamEvent, bool) {
	var ev bridgeStreamEvent
	rest, ok := strings.CutPrefix(data, "{")
	if !ok {
		return ev, false
	}
	var seen uint
	var toolIndex int
	for {
		key, tail, found := strings.Cut(rest, ":")
		if !found {
			return ev, false
		}
		var field uint
		switch key {
		case `"id"`, `"model"`, `"object"`:
			field = 1
			if key == `"model"` {
				field = 2
			} else if key == `"object"` {
				field = 4
			}
			_, rest, ok = chatString(tail)
		case `"created"`:
			field = 8
			_, rest, ok = chatNumber(tail)
		case `"choices"`:
			field = 16
			ev, toolIndex, rest, ok = chatDeltaChoice(tail)
		default:
			return ev, false
		}
		if !ok || seen&field != 0 {
			return ev, false
		}
		seen |= field
		if rest == "}" {
			break
		}
		if rest, ok = strings.CutPrefix(rest, ","); !ok {
			return ev, false
		}
	}
	if ev.Text == "" {
		return ev, false
	}
	if ev.Kind == "tool_delta" {
		slot, exists := p.chatIndexes.open[[2]int{0, toolIndex}]
		key := strconv.Itoa(slot.index)
		if !exists || !p.tools[key] {
			return ev, false
		}
		ev.ToolKey, ev.ToolID, ev.ToolName = key, p.toolIDs[key], p.toolNames[key]
		if !p.peekResponseTools && p.argumentsGuard.Add("0/"+key, ev.Text, true) {
			ev = toolLoopEvent()
		}
	}
	p.chatOutput = true
	if p.generationCtx != nil {
		streamwatch.Generation(p.generationCtx, ev.Kind == "text" && strings.TrimSpace(ev.Text) != "")
	}
	return ev, true
}

func chatNumber(s string) (int, string, bool) {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	if n == 0 || n > 15 || n > 1 && s[0] == '0' {
		return 0, s, false
	}
	v, err := strconv.Atoi(s[:n])
	return v, s[n:], err == nil
}

func chatString(s string) (string, string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", s, false
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return s[1:i], s[i+1:], utf8.ValidString(s[1:i])
		case '\\':
			for ; i < len(s); i++ {
				if s[i] == '\\' {
					i++
					continue
				}
				if s[i] == '"' {
					var v string
					err := json.Unmarshal([]byte(s[:i+1]), &v)
					return v, s[i+1:], err == nil
				}
			}
		default:
			if s[i] < 32 {
				return "", s, false
			}
		}
	}
	return "", s, false
}

func chatDeltaChoice(s string) (bridgeStreamEvent, int, string, bool) {
	ev := bridgeStreamEvent{SealSource: Chat}
	s, ok := strings.CutPrefix(s, `[{`)
	if !ok {
		return ev, 0, s, false
	}
	s, indexFirst := strings.CutPrefix(s, `"index":0,`)
	s, ok = strings.CutPrefix(s, `"delta":{`)
	if !ok {
		return ev, 0, s, false
	}
	key, s, ok := strings.Cut(s, ":")
	if !ok {
		return ev, 0, s, false
	}
	idx := 0
	switch key {
	case `"content"`:
		ev.Kind = "text"
	case `"reasoning_content"`:
		ev.Kind = "reasoning"
	case `"tool_calls"`:
		ev.Kind = "tool_delta"
		s, ok = strings.CutPrefix(s, `[{`)
		if !ok {
			return ev, 0, s, false
		}
		var first bool
		if s, first = strings.CutPrefix(s, `"index":`); first {
			idx, s, ok = chatNumber(s)
			if !ok || !strings.HasPrefix(s, ",") {
				return ev, 0, s, false
			}
			s = s[1:]
		}
		s, ok = strings.CutPrefix(s, `"function":{"arguments":`)
		if !ok {
			return ev, 0, s, false
		}
		ev.Text, s, ok = chatString(s)
		if !ok || !strings.HasPrefix(s, "}") {
			return ev, 0, s, false
		}
		s = s[1:]
		if !first && strings.HasPrefix(s, `,"index":`) {
			idx, s, ok = chatNumber(s[len(`,"index":`):])
			if !ok {
				return ev, 0, s, false
			}
		}
		s, ok = strings.CutPrefix(s, "}]")
	default:
		return ev, 0, s, false
	}
	if ev.Kind != "tool_delta" {
		ev.Text, s, ok = chatString(s)
	}
	if !ok || !strings.HasPrefix(s, "}") {
		return ev, 0, s, false
	}
	s = strings.TrimPrefix(s[1:], `,"finish_reason":null`)
	if !indexFirst {
		s = strings.TrimPrefix(s, `,"index":0`)
	}
	s, ok = strings.CutPrefix(s, "}]")
	return ev, idx, s, ok
}
