package protocol

import (
	"fmt"
	"strings"

	"work2api/internal/jsonutil"
)

// Chat-shaped functions also occur on /v1/responses. Match Magpie's
// precedence: a flat name selects the entire flat definition.
func flatResponseFunction(tool map[string]any) map[string]any {
	fn, _ := tool["function"].(map[string]any)
	out := copyCustomMap(tool)
	delete(out, "function")
	if jsonutil.StringAt(tool, "name") == "" {
		for _, key := range []string{"name", "description", "parameters", "strict"} {
			if v, ok := fn[key]; ok {
				out[key] = v
			}
		}
	}
	return out
}

func normalizeResponseTools(body map[string]any) (map[string]any, bool, error) {
	tools := jsonutil.SliceAt(body, "tools")
	var changed []any
	namespace := false
	for i, raw := range tools {
		item, _ := raw.(map[string]any)
		switch item["type"] {
		case "namespace":
			namespace = true
		case "function":
			if _, nested := item["function"].(map[string]any); nested {
				if changed == nil {
					changed = append([]any(nil), tools...)
				}
				flat := flatResponseFunction(item)
				if strings.TrimSpace(jsonutil.StringAt(flat, "name")) == "" {
					return nil, false, fmt.Errorf("tools[%d] must specify a function name", i)
				}
				changed[i] = flat
			}
		}
	}
	if changed != nil {
		body = copyCustomMap(body)
		body["tools"] = changed
		tools = changed
	}
	choice := jsonutil.MapAt(body, "tool_choice")
	switch choice["type"] {
	case "function":
		if _, nested := choice["function"].(map[string]any); nested {
			if changed == nil {
				body = copyCustomMap(body)
			}
			flat := flatResponseFunction(choice)
			if strings.TrimSpace(jsonutil.StringAt(flat, "name")) == "" {
				return nil, false, fmt.Errorf("tool_choice must specify a function name")
			}
			body["tool_choice"] = flat
		}
	case "allowed_tools":
		restricted, err := restrictAllowedTools(body, choice, tools, Responses)
		return restricted, false, err
	}
	return body, namespace, nil
}

// Lower a function allowlist before adapting tools. Never turn a missing,
// ambiguous or unrepresentable selection into unrestricted automatic choice.
func restrictAllowedTools(body, choice map[string]any, tools []any, from Protocol) (map[string]any, error) {
	if body["functions"] != nil || body["function_call"] != nil {
		return nil, fmt.Errorf("allowed_tools cannot be combined with legacy functions")
	}
	if nested, ok := choice["allowed_tools"]; ok {
		choice, _ = nested.(map[string]any)
	}
	mode := jsonutil.StringAt(choice, "mode")
	list := jsonutil.SliceAt(choice, "tools")
	if (mode != "auto" && mode != "required") || len(list) == 0 {
		return nil, fmt.Errorf("allowed_tools requires auto or required and a non-empty tools list")
	}
	wanted := make(map[string]bool, len(list))
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		name := jsonutil.FirstString(jsonutil.StringAt(item, "name"), jsonutil.StringAt(item, "function", "name"))
		if item["type"] != "function" || strings.TrimSpace(name) == "" || item["namespace"] != nil || jsonutil.MapAt(item, "function")["namespace"] != nil {
			return nil, fmt.Errorf("allowed_tools only supports named functions")
		}
		if wanted[name] {
			return nil, fmt.Errorf("allowed_tools lists a function more than once")
		}
		wanted[name] = true
	}
	kept := make([]any, 0, len(wanted))
	for _, raw := range tools {
		item, _ := raw.(map[string]any)
		name := jsonutil.StringAt(item, "name")
		if from == Chat {
			name = jsonutil.StringAt(item, "function", "name")
		}
		if allowed, requested := wanted[name]; requested {
			if !allowed || item["type"] != "function" || item["namespace"] != nil || jsonutil.MapAt(item, "function")["namespace"] != nil {
				return nil, fmt.Errorf("allowed_tools selects an ambiguous or unsupported function")
			}
			wanted[name] = false
			kept = append(kept, item)
		}
	}
	if len(kept) != len(wanted) {
		return nil, fmt.Errorf("allowed_tools selects an unavailable function")
	}
	out := copyCustomMap(body)
	out["tools"], out["tool_choice"] = kept, mode
	return out, nil
}

// PrepareToolSelection applies the same function restrictions before native
// dispatch and protocol translation, without changing tools in past messages.
func PrepareToolSelection(body map[string]any, from Protocol) (map[string]any, error) {
	choice, ok := body["tool_choice"].(map[string]any)
	if !ok || from == SystemOne {
		return body, nil
	}
	tools := jsonutil.SliceAt(body, "tools")
	if choice["type"] == "allowed_tools" {
		if from != Chat && from != Responses {
			return nil, fmt.Errorf("allowed_tools requires Chat or Responses")
		}
		return restrictAllowedTools(body, choice, tools, from)
	}
	if choice["type"] != "function" && !(from == Anthropic && choice["type"] == "tool") {
		return body, nil
	}
	name := jsonutil.StringAt(choice, "name")
	if from == Chat {
		name = jsonutil.StringAt(choice, "function", "name")
	}
	found := false
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		candidate := jsonutil.StringAt(tool, "name")
		if from == Chat || candidate == "" {
			candidate = jsonutil.StringAt(tool, "function", "name")
		}
		if candidate == name && (tool["type"] == "function" || from == Anthropic) {
			if found {
				return nil, fmt.Errorf("tool_choice selects an ambiguous function")
			}
			found = true
		}
	}
	// A Messages ToolSearch can declare the requested tool inline. Leave
	// native history intact and expand only for validation on a miss.
	if !found && from == Anthropic && strings.TrimSpace(name) != "" {
		inline := jsonutil.SliceAt(ExpandInlineTools(body), "tools")
		for _, raw := range inline[len(tools):] {
			tool, _ := raw.(map[string]any)
			if tool["name"] == name {
				return body, nil
			}
		}
	}
	if !found || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("tool_choice selects an unavailable function")
	}
	return body, nil
}
