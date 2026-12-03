package bridge

import (
	"encoding/json"
	"slices"
	"strings"

	"work2api/internal/jsonutil"
)

const formatTool = "StructuredOutput"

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
		}}}, "You must call an available function in this response.", true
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
