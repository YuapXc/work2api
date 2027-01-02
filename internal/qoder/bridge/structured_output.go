package bridge

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/httpx"
	"work2api/internal/jsonutil"
)

const formatTool = "StructuredOutput"
const requireFunction = "You must call an available function in this response."

// Qoder has no native tool_choice. Limit this turn's declarations before
// preparing structured output, keeping past calls and results intact.
func callableTools(w http.ResponseWriter, req map[string]any, from protocol.Protocol) (any, CallOpts, error) {
	reject := func(message string) (any, CallOpts, error) {
		err := provider.NewAPIError(400, message, "invalid_request_error")
		httpx.WriteJSONStatus(w, err.Status, err.Body)
		return nil, CallOpts{}, err
	}
	body, err := protocol.PrepareToolSelection(req, from)
	if err != nil {
		return reject(err.Error())
	}
	opts := requestCallOpts(body)
	opts.restrictTextTools = jsonutil.StringAt(req, "tool_choice", "type") == "allowed_tools"
	choice := jsonutil.MapAt(body, "tool_choice")
	mode := jsonutil.FirstString(jsonutil.StringAt(body, "tool_choice"), jsonutil.StringAt(choice, "type"))
	if mode == "none" {
		opts.restrictTextTools = true
		return nil, opts, nil
	}
	tools := body["tools"]
	switch from {
	case protocol.Anthropic:
		tools = ConvertClaudeToolsToOpenAI(tools)
	case protocol.Responses:
		tools = ConvertResponsesToolsToOpenAI(tools)
	}
	name := ""
	switch mode {
	case "function", "tool":
		opts.restrictTextTools = true
		name = jsonutil.StringAt(choice, "name")
		if from == protocol.Chat || name == "" {
			name = jsonutil.StringAt(choice, "function", "name")
		}
		if name == "" {
			return reject("tool_choice requires a function name")
		}
		opts.requireFunction = true
	case "any", "required":
		opts.requireFunction = true
	case "", "auto":
	default:
		return reject("unsupported Qoder tool_choice")
	}
	list, _ := tools.([]any)
	var kept []any
	for i, raw := range list {
		tool, _ := raw.(map[string]any)
		fn := jsonutil.StringAt(tool, "function", "name")
		if tool["type"] != "function" || fn == "" || name != "" && name != fn {
			if kept == nil {
				kept = make([]any, i, len(list))
				copy(kept, list[:i])
			}
		} else if kept != nil {
			kept = append(kept, raw)
		}
	}
	if kept != nil {
		list = kept
	}
	if name != "" && len(list) != 1 {
		return reject("tool_choice requires one declared function")
	}
	if len(list) == 0 {
		if opts.requireFunction && !(opts.format.kind == "json_schema" && opts.format.schema["type"] == "object") {
			return reject("tool_choice requires an available function")
		}
		return nil, opts, nil
	}
	return list, opts, nil
}

type responseFormat struct {
	kind, description string
	schema            map[string]any
	toolsDisabled     bool
}

func requestFormat(req map[string]any) responseFormat {
	format := jsonutil.MapAt(req, "response_format")
	if format == nil {
		format = jsonutil.MapAt(req, "text", "format")
	}
	if format == nil {
		format = jsonutil.MapAt(req, "output_config", "format")
	}
	kind := jsonutil.StringAt(format, "type")
	if kind != "json_schema" && kind != "json_object" {
		return responseFormat{}
	}
	schema := jsonutil.MapAt(format, "json_schema", "schema")
	if schema == nil {
		schema = jsonutil.MapAt(format, "schema")
	}
	return responseFormat{kind: kind, schema: schema,
		description:   strings.TrimSpace(jsonutil.FirstString(jsonutil.StringAt(format, "json_schema", "description"), jsonutil.StringAt(format, "description"))),
		toolsDisabled: req["tool_choice"] == "none" || jsonutil.StringAt(req, "tool_choice", "type") == "none"}
}

func (f responseFormat) prepare(tools any) (any, string, bool) {
	if f.kind == "" {
		return tools, "", false
	}
	list, _ := tools.([]any)
	own := !f.toolsDisabled && slices.ContainsFunc(list, func(item any) bool {
		m, _ := item.(map[string]any)
		return m["type"] == "function" && jsonutil.StringAt(m, "function", "name") != ""
	})
	if f.kind == "json_schema" && f.schema["type"] == "object" && !own {
		description := "Return the answer as this tool's arguments. You MUST call this tool exactly once."
		if f.description != "" {
			description += " " + f.description
		}
		return []any{map[string]any{"type": "function", "function": map[string]any{
			"name": formatTool, "description": description, "parameters": f.schema,
		}}}, requireFunction, true
	}
	if f.toolsDisabled {
		tools = nil
	}
	if f.kind == "json_schema" && f.schema != nil {
		if schema, err := json.Marshal(f.schema); err == nil {
			return tools, "Respond with a single JSON value and nothing else, matching this JSON schema:\n" + string(schema) + ".", false
		}
	}
	return tools, "Respond with a single JSON object and nothing else.", false
}

func appendFormatInstruction(messages []any, instruction string) []any {
	out := slices.Clone(messages)
	for i, raw := range out {
		m, _ := raw.(map[string]any)
		if m["role"] != "system" {
			continue
		}
		entry := DeepCopyMap(m)
		switch content := entry["content"].(type) {
		case string:
			entry["content"] = content + "\n\n" + instruction
		case []any:
			entry["content"] = append(content, map[string]any{"type": "text", "text": "\n\n" + instruction})
		default:
			continue
		}
		out[i] = entry
		return out
	}
	return append([]any{BuildStructuredMessage("system", instruction)}, out...)
}

type formatAnswer struct {
	held     strings.Builder
	limit    int64
	index    int
	hasCall  bool
	tooLarge bool
}

func (a *formatAnswer) flush(out func(Delta)) {
	if text := a.held.String(); text != "" {
		out(Delta{Content: text})
		a.held.Reset()
	}
}

func (a *formatAnswer) feed(d Delta, out func(Delta)) {
	if a.tooLarge {
		return
	}
	if !a.hasCall && d.Content != "" {
		if int64(a.held.Len())+int64(len(d.Content)) > a.limit {
			a.tooLarge = true
			return
		}
		a.held.WriteString(d.Content)
	}
	d.Content = ""
	for _, raw := range d.ToolCalls {
		call, _ := raw.(map[string]any)
		index := jsonutil.IntAt(call, "index")
		if !a.hasCall {
			a.hasCall, a.index = true, index
			a.held.Reset()
		}
		if index == a.index {
			if args := jsonutil.StringAt(call, "function", "arguments"); args != "" {
				out(Delta{Content: args})
			}
		}
	}
	d.ToolCalls = nil
	if d.FinishReason != "" || d.Err != nil {
		a.flush(out)
		if d.FinishReason == "tool_calls" {
			d.FinishReason = "stop"
		}
	}
	if !d.isEmpty() {
		out(d)
	}
}
