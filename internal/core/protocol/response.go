package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"work2api/internal/identity"
	"work2api/internal/jsonutil"
	"work2api/internal/tokenusage"
)

func ConvertResponse(from, to Protocol, body []byte) ([]byte, error) {
	if from == to {
		return append([]byte(nil), body...), nil
	}
	var input map[string]any
	if err := jsonutil.UnmarshalPayload(body, &input); err != nil {
		return nil, err
	}
	response, err := decodeBridgeResponse(from, input)
	if err != nil {
		return nil, err
	}
	if response.Error != "" || response.Stop == "error" {
		return nil, fmt.Errorf("upstream response failed: %s", jsonutil.FirstString(response.Error, "upstream response failed"))
	}
	return json.Marshal(encodeBridgeResponse(to, response))
}

func decodeBridgeResponse(protocol Protocol, input map[string]any) (bridgeResponse, error) {
	response := bridgeResponse{
		ID:      jsonutil.StringAt(input, "id"),
		Model:   jsonutil.StringAt(input, "model"),
		Created: jsonutil.Int64At(input, "created"),
	}
	if response.Created == 0 {
		response.Created = jsonutil.Int64At(input, "created_at")
	}
	if response.Created == 0 {
		response.Created = time.Now().Unix()
	}
	switch protocol {
	case Chat:
		if message := jsonutil.StringAt(input, "error", "message"); message != "" {
			response.Error = message
		}
		if response.Error != "" {
			return response, nil
		}
		choices := jsonutil.SliceAt(input, "choices")
		if len(choices) == 0 {
			return response, fmt.Errorf("chat response contains no choices")
		}
		choice, _ := choices[0].(map[string]any)
		message := jsonutil.MapAt(choice, "message")
		response.Reasoning = decodeChatReasoning(message)
		blocks, err := decodeOpenAIBlocksChecked(message["content"])
		if err != nil {
			return response, fmt.Errorf("chat response content: %w", err)
		}
		response.Text, err = responseTextBlocks(blocks, "Chat")
		if err != nil {
			return response, err
		}
		response.Text += jsonutil.StringAt(message, "refusal")
		for _, raw := range jsonutil.SliceAt(message, "tool_calls") {
			call, _ := raw.(map[string]any)
			function := jsonutil.MapAt(call, "function")
			response.Tools = append(response.Tools, bridgeBlock{
				Kind:          "tool_call",
				ID:            jsonutil.StringAt(call, "id"),
				Name:          jsonutil.StringAt(function, "name"),
				ArgumentsJSON: jsonutil.StringAt(function, "arguments"),
			})
		}
		response.Stop = canonicalChatStop(jsonutil.StringAt(choice, "finish_reason"))
		response.Usage = decodeOpenAIUsage(jsonutil.MapAt(input, "usage"))
	case Responses:
		for _, raw := range jsonutil.SliceAt(input, "output") {
			item, _ := raw.(map[string]any)
			switch jsonutil.StringAt(item, "type") {
			case "reasoning":
				response.Reasoning = append(response.Reasoning, decodeResponsesReasoning(item, true)...)
			case "message":
				blocks, err := decodeOpenAIBlocksChecked(item["content"])
				if err != nil {
					return response, fmt.Errorf("Responses response content: %w", err)
				}
				text, err := responseTextBlocks(blocks, "Responses")
				if err != nil {
					return response, err
				}
				response.Text += text
			case "function_call", "custom_tool_call":
				name, arguments := responsesCallName(item), jsonutil.StringAt(item, "arguments")
				if item["type"] == "custom_tool_call" {
					args, _ := json.Marshal(map[string]string{"input": jsonutil.StringAt(item, "input")})
					arguments = string(args)
				}
				response.Tools = append(response.Tools, bridgeBlock{
					Kind:          "tool_call",
					ID:            jsonutil.FirstString(jsonutil.StringAt(item, "call_id"), jsonutil.StringAt(item, "id")),
					Name:          name,
					ArgumentsJSON: arguments,
				})
			default:
				if !serverResponsesItem(item) {
					return response, fmt.Errorf("Responses response has unsupported output item type %q", jsonutil.StringAt(item, "type"))
				}
			}
		}
		response.Stop = "stop"
		if len(response.Tools) > 0 {
			response.Stop = "tool_calls"
		}
		if jsonutil.StringAt(input, "status") == "incomplete" {
			response.Stop = canonicalResponsesIncomplete(jsonutil.StringAt(input, "incomplete_details", "reason"))
		} else if jsonutil.StringAt(input, "status") == "failed" {
			response.Stop = "error"
			response.Error = jsonutil.FirstString(jsonutil.StringAt(input, "error", "message"), "upstream Responses request failed")
		}
		response.Usage = decodeOpenAIUsage(jsonutil.MapAt(input, "usage"))
	case Anthropic:
		if jsonutil.StringAt(input, "type") == "error" {
			response.Error = jsonutil.FirstString(jsonutil.StringAt(input, "error", "message"), "upstream Anthropic request failed")
		}
		blocks, err := decodeAnthropicBlocksChecked(input["content"])
		if err != nil {
			return response, fmt.Errorf("Anthropic response content: %w", err)
		}
		for _, block := range blocks {
			if block.Kind == "reasoning" {
				response.Reasoning = append(response.Reasoning, block)
			} else if block.Kind == "text" {
				response.Text += block.Text
			} else if block.Kind == "tool_call" {
				response.Tools = append(response.Tools, block)
			} else if block.Kind != "text" {
				return response, fmt.Errorf("Anthropic response contains unsupported %s content block", block.Kind)
			}
		}
		response.Stop = canonicalAnthropicStop(jsonutil.StringAt(input, "stop_reason"))
		response.Usage = decodeAnthropicUsage(jsonutil.MapAt(input, "usage"))
	default:
		return response, fmt.Errorf("unsupported response protocol %q", protocol)
	}
	return response, nil
}

func responsesCallName(item map[string]any) string {
	name := jsonutil.StringAt(item, "name")
	if namespace := jsonutil.StringAt(item, "namespace"); namespace != "" && name != "" {
		return namespace + "__" + name
	}
	return name
}

func serverResponsesItem(item map[string]any) bool {
	switch jsonutil.StringAt(item, "type") {
	case "web_search_call", "tool_search_output", "file_search_call", "code_interpreter_call", "image_generation_call",
		"mcp_call", "mcp_list_tools", "x_search_call", "compaction":
		return true
	case "tool_search_call":
		return jsonutil.StringAt(item, "execution") == "server"
	default:
		return false
	}
}

func encodeBridgeResponse(protocol Protocol, response bridgeResponse) map[string]any {
	if response.ID == "" || protocol == Responses && strings.TrimPrefix(response.ID, "resp_") == "chatcmpl" {
		response.ID = identity.RandomID("resp", 12)
	}
	if isToolStop(response.Stop) {
		response.Tools = usableToolBlocks(response.Tools)
		if len(response.Tools) == 0 {
			// The turn ended as a tool call upstream, but no usable tool block
			// was ever assembled (for example, the name was missing). A
			// tool_use stop reason with no usable tool blocks makes strict
			// clients end the turn running nothing and reporting no error.
			// Demote to a plain stop so the client treats it as text
			// end-of-turn and continues.
			response.Stop = "stop"
		}
	}
	switch protocol {
	case Chat:
		message := map[string]any{"role": "assistant", "content": response.Text}
		if value, ok := bridgeReasoningText(response.Reasoning); ok {
			message["reasoning_content"] = value
		}
		if signature := bridgeReasoningSignature(response.Reasoning); signature != "" {
			message["reasoning_signature"] = signature
		}
		if len(response.Tools) > 0 {
			calls := make([]any, 0, len(response.Tools))
			for _, tool := range response.Tools {
				calls = append(calls, map[string]any{
					"id":   tool.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tool.Name,
						"arguments": bridgeArgumentsJSON(tool),
					},
				})
			}
			message["tool_calls"] = calls
		}
		return map[string]any{
			"id":      asPrefix(response.ID, "chatcmpl"),
			"object":  "chat.completion",
			"created": response.Created,
			"model":   response.Model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": chatStop(response.Stop),
			}},
			"usage": openAIUsage(response.Usage),
		}
	case Responses:
		output := make([]any, 0, len(response.Reasoning)+len(response.Tools)+1)
		for _, reasoning := range response.Reasoning {
			output = append(output, encodeResponsesReasoning(reasoning, true))
		}
		if response.Text != "" {
			output = append(output, map[string]any{
				"id":     identity.RandomID("msg", 12),
				"type":   "message",
				"status": "completed",
				"role":   "assistant",
				"content": []any{map[string]any{
					"type":        "output_text",
					"text":        response.Text,
					"annotations": []any{},
				}},
			})
		}
		for _, tool := range response.Tools {
			output = append(output, map[string]any{
				"id":        identity.RandomID("fc", 12),
				"type":      "function_call",
				"status":    "completed",
				"call_id":   tool.ID,
				"name":      tool.Name,
				"arguments": bridgeArgumentsJSON(tool),
			})
		}
		status := "completed"
		var incomplete any
		if response.Stop == "length" || response.Stop == "content_filter" {
			status = "incomplete"
			incomplete = map[string]any{"reason": responsesIncompleteReason(response.Stop)}
		} else if response.Stop == "error" {
			status = "failed"
		}
		return map[string]any{
			"id":                 asPrefix(response.ID, "resp"),
			"object":             "response",
			"created_at":         response.Created,
			"status":             status,
			"model":              response.Model,
			"output":             output,
			"error":              nil,
			"incomplete_details": incomplete,
			"usage":              responsesUsage(response.Usage),
		}
	case Anthropic:
		content := make([]any, 0, len(response.Reasoning)+len(response.Tools)+1)
		content = append(content, encodeAnthropicBlocks(response.Reasoning)...)
		if response.Text != "" {
			content = append(content, map[string]any{"type": "text", "text": response.Text})
		}
		for _, tool := range response.Tools {
			input := tool.Arguments
			if input == nil {
				input = jsonutil.ParseJSONOrString(tool.ArgumentsJSON)
			}
			content = append(content, map[string]any{"type": "tool_use", "id": tool.ID, "name": tool.Name, "input": input})
		}
		return map[string]any{
			"id":            asPrefix(response.ID, "msg"),
			"type":          "message",
			"role":          "assistant",
			"model":         response.Model,
			"content":       content,
			"stop_reason":   anthropicStop(response.Stop),
			"stop_sequence": nil,
			"usage":         anthropicUsage(response.Usage),
		}
	default:
		return map[string]any{}
	}
}

func decodeOpenAIUsage(usage map[string]any) Usage {
	input := jsonutil.FirstNonZero(jsonutil.IntAt(usage, "prompt_tokens"), jsonutil.IntAt(usage, "input_tokens"))
	output := jsonutil.FirstNonZero(jsonutil.IntAt(usage, "completion_tokens"), jsonutil.IntAt(usage, "output_tokens"))
	total := jsonutil.IntAt(usage, "total_tokens")
	if total == 0 {
		total = input + output
	}
	out := Usage{Input: input, Output: output, Total: total}
	out.InputKnown, out.OutputKnown = tokenusage.KnownTotals(usage)
	read, write := tokenusage.ValidCacheForInput(usage, input)
	if read != nil {
		out.Cached, out.CachedKnown = *read, true
	}
	if write != nil {
		out.CacheCreation, out.CacheCreationKnown = *write, true
		out.CreationBreakdown = tokenusage.CreationBreakdown(usage)
	}
	if observed := tokenusage.Reasoning(usage); observed != nil {
		out.Reasoning, out.ReasoningKnown = *observed, true
	}
	return out
}

func decodeAnthropicUsage(usage map[string]any) Usage {
	input := jsonutil.IntAt(usage, "input_tokens")
	cached := jsonutil.IntAt(usage, "cache_read_input_tokens")
	created := tokenusage.Created(usage)
	cacheCreation := 0
	if created != nil {
		cacheCreation = *created
	}
	output := jsonutil.IntAt(usage, "output_tokens")
	input += cached + cacheCreation
	inputKnown, outputKnown := tokenusage.KnownTotals(usage)
	return Usage{
		InputKnown:         inputKnown,
		OutputKnown:        outputKnown,
		Input:              input,
		Output:             output,
		Total:              input + output,
		Cached:             cached,
		CachedKnown:        tokenusage.Cached(usage) != nil,
		CacheCreation:      cacheCreation,
		CacheCreationKnown: created != nil,
		CreationBreakdown:  tokenusage.CreationBreakdown(usage),
	}
}

func openAIUsage(usage Usage) map[string]any {
	out := map[string]any{
		"prompt_tokens":     usage.Input,
		"completion_tokens": usage.Output,
		"total_tokens":      usage.Total,
	}
	// Both detail objects are optional and describe observations. Emitting an
	// invented zero would claim an upstream measurement that never happened,
	// and a Chat document that invents one re-enters the bridge as a real
	// observation when it is converted again for Responses.
	details := cacheDetails(usage)
	if usage.CacheCreationKnown {
		details["cache_write_tokens"] = usage.CacheCreation
	}
	usage.CreationBreakdown.WriteTo(out)
	if len(details) > 0 {
		out["prompt_tokens_details"] = details
	}
	if usage.ReasoningKnown {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": usage.Reasoning}
	}
	return out
}

// responsesUsage renders the Responses usage object. Codex decodes
// input_tokens_details and output_tokens_details as complete structures, so a
// detail object is emitted only when the upstream actually reported its
// contents. When an upstream omits cache or reasoning counters, an
// empty input_tokens_details used to fail the whole response.completed parse
// with "missing field `cached_tokens`".
func responsesUsage(usage Usage) map[string]any {
	out := map[string]any{
		"input_tokens":  usage.Input,
		"output_tokens": usage.Output,
		"total_tokens":  usage.Total,
	}
	if details := cacheDetails(usage); len(details) > 0 {
		out["input_tokens_details"] = details
	}
	if usage.CacheCreationKnown {
		out["cache_creation_input_tokens"] = usage.CacheCreation
	}
	usage.CreationBreakdown.WriteTo(out)
	if usage.ReasoningKnown {
		out["output_tokens_details"] = map[string]any{"reasoning_tokens": usage.Reasoning}
	}
	return out
}

func cacheDetails(usage Usage) map[string]any {
	out := map[string]any{}
	if usage.CachedKnown || usage.Cached != 0 {
		out["cached_tokens"] = usage.Cached
	}
	return out
}

func anthropicUsage(usage Usage) map[string]any {
	out := map[string]any{
		"input_tokens":  max(usage.Input-usage.Cached-usage.CacheCreation, 0),
		"output_tokens": usage.Output,
	}
	if usage.CacheCreationKnown || usage.CacheCreation != 0 {
		out["cache_creation_input_tokens"] = usage.CacheCreation
	}
	usage.CreationBreakdown.WriteTo(out)
	if usage.CachedKnown || usage.Cached != 0 {
		out["cache_read_input_tokens"] = usage.Cached
	}
	return out
}

func chatStop(stop string) string {
	switch stop {
	case "tool_use", "tool_calls":
		return "tool_calls"
	case "max_tokens", "length":
		return "length"
	case "content_filter", "error":
		return stop
	default:
		return "stop"
	}
}

func anthropicStop(stop string) string {
	switch stop {
	case "content_filter":
		return "refusal"
	case "tool_use", "tool_calls":
		return "tool_use"
	case "max_tokens", "length":
		return "max_tokens"
	case "stop_sequence", "pause_turn", "refusal":
		return stop
	default:
		return "end_turn"
	}
}

func canonicalChatStop(stop string) string {
	switch stop {
	case "tool_calls", "function_call":
		return "tool_calls"
	case "length":
		return "length"
	case "content_filter", "content-filter":
		return "content_filter"
	case "error", "failed", "failure", "network_error", "server_error":
		return "error"
	default:
		return "stop"
	}
}

func canonicalAnthropicStop(stop string) string {
	switch stop {
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	case "content_filter", "content-filter", "refusal":
		return "content_filter"
	case "stop_sequence", "pause_turn":
		return stop
	case "error", "failed", "failure", "network_error", "server_error":
		return "error"
	default:
		return "stop"
	}
}

// isToolStop reports whether a canonical bridge stop reason promises tool
// calls downstream.
func isToolStop(stop string) bool {
	switch stop {
	case "tool_calls", "tool_use", "function_call":
		return true
	default:
		return false
	}
}

// usableToolBlocks drops phantom tool blocks that cannot be executed by a
// downstream client. Empty arguments are valid, so the tool name is the
// minimum required signal here; the streaming emitter uses the same rule.
func usableToolBlocks(tools []bridgeBlock) []bridgeBlock {
	if len(tools) == 0 {
		return nil
	}
	usable := tools[:0]
	for _, tool := range tools {
		if strings.TrimSpace(tool.Name) == "" {
			continue
		}
		usable = append(usable, tool)
	}
	return usable
}

func canonicalResponsesIncomplete(reason string) string {
	switch reason {
	case "content_filter", "content-filter":
		return "content_filter"
	default:
		return "length"
	}
}

func responsesIncompleteReason(stop string) string {
	if stop == "content_filter" {
		return "content_filter"
	}
	return "max_output_tokens"
}

func responseTextBlocks(blocks []bridgeBlock, protocol string) (string, error) {
	for _, block := range blocks {
		if block.Kind != "text" {
			return "", fmt.Errorf("%s response contains unsupported %s content block", protocol, block.Kind)
		}
	}
	return bridgeBlocksText(blocks), nil
}

func reasoningContext(response map[string]any) string {
	if reasoning, ok := response["reasoning"].(map[string]any); ok {
		if reasoning["context"] == "all_turns" {
			return "all_turns"
		}
		return "current_turn"
	}
	return ""
}

func ResponseUsage(protocol Protocol, body []byte) (Usage, bool) {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return Usage{}, false
	}
	return ResponseUsageFromMap(protocol, payload)
}

func ResponseUsageFromMap(protocol Protocol, payload map[string]any) (Usage, bool) {
	usage := jsonutil.MapAt(payload, "usage")
	var result Usage
	if protocol == Anthropic {
		result = decodeAnthropicUsage(usage)
	} else {
		result = decodeOpenAIUsage(usage)
	}
	switch protocol {
	case Chat:
		choices := jsonutil.SliceAt(payload, "choices")
		if len(choices) > 0 {
			choice, _ := choices[0].(map[string]any)
			if reason := jsonutil.StringAt(choice, "finish_reason"); reason != "" {
				result.FinishReason = canonicalChatStop(reason)
			}
		}
	case Anthropic:
		if reason := jsonutil.StringAt(payload, "stop_reason"); reason != "" {
			result.FinishReason = canonicalAnthropicStop(reason)
		}
	case Responses:
		result.FinishReason = responsesFinishReason(payload)
		result.ReasoningContext = reasoningContext(payload)
	}
	return result, len(usage) > 0
}

// Usage observation must not decode or join response content. Native output
// items that the conversion bridge cannot express still have valid terminal
// status and usage (including custom tools).
func responsesFinishReason(payload map[string]any) string {
	switch jsonutil.StringAt(payload, "status") {
	case "incomplete":
		return canonicalResponsesIncomplete(jsonutil.StringAt(payload, "incomplete_details", "reason"))
	case "failed", "cancelled":
		return "error"
	case "completed":
		for _, raw := range jsonutil.SliceAt(payload, "output") {
			item, _ := raw.(map[string]any)
			if kind := jsonutil.StringAt(item, "type"); kind == "function_call" || kind == "custom_tool_call" {
				return "tool_calls"
			}
		}
		return "stop"
	default:
		return ""
	}
}
