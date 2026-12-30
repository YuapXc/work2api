package trae

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Adapted from magpie-community/plugins and Trae-mouth; see NOTICE.md.
func v5ToolRule(first map[string]any) string {
	encodedName, _ := json.Marshal(text(first["name"]))
	name := string(encodedName)
	params := "{...}"
	var key string
	for property := range asBillingMap(asBillingMap(first["parameters"])["properties"]) {
		if key == "" || property < key {
			key = property
		}
	}
	if key != "" {
		encodedKey, _ := json.Marshal(key)
		params = "{" + string(encodedKey) + `:"..."}`
	}
	return `[Tool use in this session]
The tools of this session are loaded on demand: to use any tool you call ToolSearch first and then DeferExecuteTool, in exactly this form:
1. ToolSearch({"tool_names":["<ToolName>"]})
2. DeferExecuteTool({"toolName":"<ToolName>","params":{<arguments of the tool>}})
Example: for the tool named ` + text(first["name"]) + `, call ToolSearch({"tool_names":[` + name + `]}) and then DeferExecuteTool({"toolName":` + name + `,"params":` + params + `}).
Every tool call goes through ToolSearch first and then DeferExecuteTool, even when the conversation above shows earlier tool calls in another form. Never write a tool call as plain text, and never end your turn with only a description of what you intend to do. If the task needs a tool, finish this turn with the DeferExecuteTool call.`
}

func (c *v5Call) arguments() (map[string]any, error) {
	if len(c.pieces) == 0 {
		return map[string]any{}, nil
	}
	if m := taskObject(strings.Join(c.pieces, "")); m != nil {
		return m, nil
	}
	// Some providers send one JSON object per piece, including nested partial strings.
	result := map[string]any{}
	for _, piece := range c.pieces {
		obj := taskObject(piece)
		if obj == nil {
			return nil, errors.New("Trae 返回的工具参数不完整")
		}
		mergeArgument(result, obj)
	}
	finishArgument(result)
	return result, nil
}

// A complete JSON delta may contain sparse arrays, with placeholders for earlier items.
func mergeArgument(old, delta any) any {
	if old == nil {
		return delta
	}
	switch x := delta.(type) {
	case nil:
		return old
	case string:
		var b *strings.Builder
		switch prev := old.(type) {
		case string:
			if x == "" {
				return prev
			}
			if strings.HasPrefix(x, prev) {
				return x
			}
			b = &strings.Builder{}
			b.Grow(len(prev) + len(x))
			b.WriteString(prev)
		case *strings.Builder:
			b = prev
			if strings.HasPrefix(x, b.String()) {
				x = x[b.Len():]
			}
		default:
			return x
		}
		b.WriteString(x)
		return b
	case map[string]any:
		if len(x) == 0 {
			return old
		}
		dst, ok := old.(map[string]any)
		if !ok {
			return x
		}
		for k, v := range x {
			dst[k] = mergeArgument(dst[k], v)
		}
		return dst
	case []any:
		dst, ok := old.([]any)
		if !ok {
			return x
		}
		for i := 0; i < min(len(dst), len(x)); i++ {
			dst[i] = mergeArgument(dst[i], x[i])
		}
		if len(x) > len(dst) {
			dst = append(dst, x[len(dst):]...)
		}
		return dst
	}
	return delta
}

func finishArgument(v any) any {
	switch x := v.(type) {
	case *strings.Builder:
		return x.String()
	case map[string]any:
		for k, item := range x {
			x[k] = finishArgument(item)
		}
	case []any:
		for i, item := range x {
			x[i] = finishArgument(item)
		}
	}
	return v
}

func (tools taskTools) find(name string, loose bool) map[string]any {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	var fold map[string]any
	for _, fn := range tools {
		current := text(fn["name"])
		if current == name {
			return fn
		}
		if fold == nil && strings.EqualFold(current, name) {
			fold = fn
		}
	}
	if fold != nil {
		return fold
	}
	key := plainTaskName(name)
	if key == "" {
		return nil
	}
	var match, partial map[string]any
	n, near := 0, 0
	for _, fn := range tools {
		norm := plainTaskName(text(fn["name"]))
		if norm == key {
			n++
			match = fn
		}
		if loose && len(key) >= 2 && norm != "" && (strings.Contains(norm, key) || strings.Contains(key, norm)) {
			near++
			partial = fn
		}
	}
	if n == 1 {
		return match
	}
	if n == 0 && near == 1 {
		return partial
	}
	return nil
}

func searchNames(args map[string]any) []any {
	names := taskList(args["tool_names"])
	if len(names) == 0 {
		names = taskList(args["names"])
	}
	if len(names) == 0 {
		names = []any{taskField(args, "tool_name", "query")}
	}
	return names
}
func (tools taskTools) search(args map[string]any) string {
	names := searchNames(args)
	var matched taskTools
	seen := map[string]bool{}
	for _, n := range names {
		if fn := tools.find(text(n), true); fn != nil && !seen[text(fn["name"])] {
			seen[text(fn["name"])] = true
			matched = append(matched, fn)
		}
	}
	if len(matched) == 0 {
		matched = tools[:min(40, len(tools))]
	}
	if len(matched) == 0 {
		return "No tools are available to this client."
	}
	var s strings.Builder
	fmt.Fprintf(&s, "Found %d tool(s). Use DeferExecuteTool to invoke them.", len(matched))
	for _, fn := range matched {
		schema := text(fn["parameters"])
		if schema == "" {
			b, _ := json.MarshalIndent(fn["parameters"], "", "  ")
			schema = string(b)
		}
		fmt.Fprintf(&s, "\n\n## %s\n%s\n\nParameters:\n```json\n%s\n```", text(fn["name"]), text(fn["description"]), schema)
	}
	return s.String()
}
