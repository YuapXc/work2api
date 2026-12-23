package trae

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"work2api/internal/jsonutil"
)

type taskTools []map[string]any

func taskList(v any) []any { x, _ := v.([]any); return x }
func taskJSON(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := jsonutil.MarshalWire(v)
	return string(b)
}
func taskObject(v any) map[string]any {
	if s, ok := v.(string); ok {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil {
			return m
		}
	}
	return asBillingMap(v)
}
func taskContent(content any, current bool) (string, bool) {
	if s, ok := content.(string); ok {
		return strings.TrimSpace(s), true
	}
	parts := taskList(content)
	if parts == nil && content != nil {
		parts = []any{content}
	}
	var lines []string
	for _, p := range parts {
		m := asBillingMap(p)
		t := text(p)
		switch text(m["type"]) {
		case "image", "image_url", "input_image":
			if current {
				return "", false
			}
			t = "[历史图片（早前轮次已发过，本轮未重新附上）]"
		case "", "text", "input_text", "output_text":
			if m["image_url"] != nil {
				if current {
					return "", false
				}
				t = "[历史图片（早前轮次已发过，本轮未重新附上）]"
			} else if m != nil {
				t = text(m["text"])
				if t == "" {
					t = text(m["content"])
				}
			}
		default:
			return "", false
		}
		if t != "" {
			lines = append(lines, t)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), true
}

func taskPrompt(body map[string]any) (string, string, taskTools) {
	messages := taskList(body["messages"])
	turn := len(messages)
	for turn > 0 && asBillingMap(messages[turn-1])["role"] == "user" {
		turn--
	}
	var blocks, system []string
	names := map[string]string{}
	for i, item := range messages {
		m := asBillingMap(item)
		t, ok := taskContent(m["content"], i >= turn)
		if !ok {
			return "", "", nil
		}
		switch role := text(m["role"]); role {
		case "system", "developer":
			if t != "" {
				system = append(system, t)
			}
		case "user", "":
			blocks = append(blocks, "User: "+t)
		case "assistant":
			var buf strings.Builder
			buf.WriteString("Assistant:")
			if t != "" {
				buf.WriteString(" " + t)
			}
			for _, v := range taskList(m["tool_calls"]) {
				c := asBillingMap(v)
				fn := asBillingMap(c["function"])
				id, name := text(c["id"]), text(fn["name"])
				names[id] = name
				fmt.Fprintf(&buf, "\n[Assistant called tool %s (call_id=%s) with arguments: %s]", name, id, taskJSON(fn["arguments"]))
			}
			blocks = append(blocks, buf.String())
		case "tool", "function":
			id := text(m["tool_call_id"])
			name := text(m["name"])
			if name == "" {
				name = names[id]
			}
			if name != "" {
				name = ", name=" + name
			}
			blocks = append(blocks, "Tool result (call_id="+id+name+"):\n"+t)
		default:
			blocks = append(blocks, role+": "+t)
		}
	}
	if len(blocks) == 0 {
		return "", "", nil
	}
	var tools taskTools
	var offered []string
	only := text(asBillingMap(asBillingMap(body["tool_choice"])["function"])["name"])
	if body["tool_choice"] != "none" {
		seen := map[string]bool{}
		for _, item := range taskList(body["tools"]) {
			fn := asBillingMap(asBillingMap(item)["function"])
			name := text(fn["name"])
			if name == "" || seen[name] || only != "" && name != only {
				continue
			}
			seen[name] = true
			tools = append(tools, fn)
			offered = append(offered, name)
		}
	}
	if len(offered) > 0 {
		blocks = append(blocks, "Available tools: "+strings.Join(offered, ", ")+".\nOnly these can be run in this conversation. Call one through run_mcp, with server_name \"client\" and tool_name exactly as written here. A call to any other name fails, even if an earlier turn made one.")
	}
	return strings.Join(blocks, "\n\n"), strings.Join(system, "\n\n"), tools
}

func (tools taskTools) wire() ([]any, map[string][]string) {
	list := []any{}
	names := map[string][]string{}
	if len(tools) == 0 {
		return list, names
	}
	var entries []any
	for _, fn := range tools {
		name := text(fn["name"])
		schema := taskJSON(fn["parameters"])
		if schema == "" {
			schema = `{"type":"object","properties":{}}`
		}
		entries = append(entries, map[string]string{"name": name, "full_label": "client_" + name, "description": text(fn["description"]), "input_schema": schema})
		names["client"] = append(names["client"], name)
	}
	return append(list, map[string]any{"server_name": "client", "defer_loading_server_name": "client", "tools": entries}), names
}

var taskSeparators = regexp.MustCompile(`[\s_.-]+`)
var taskAgentName = regexp.MustCompile(`(?i)^(task|((spawn|run|start|launch)[_-]?)?(sub[_-]?)?agent)$`)
var taskInherits = regexp.MustCompile(`(?i)\b(fork|inherit|already sees)`)

func plainTaskName(s string) string { return taskSeparators.ReplaceAllString(strings.ToLower(s), "") }

func taskTakes(prop map[string]any, v any) bool {
	types := taskList(prop["type"])
	if t := text(prop["type"]); t != "" {
		types = []any{t}
	}
	ok := len(types) == 0
	for _, typ := range types {
		switch n := v.(type) {
		case string:
			ok = typ == "string"
		case float64:
			ok = typ == "number" || typ == "integer" && n == float64(int64(n))
		case bool:
			ok = typ == "boolean"
		case nil:
			ok = typ == "null"
		case []any:
			ok = typ == "array"
		case map[string]any:
			ok = typ == "object"
		}
		if ok {
			break
		}
	}
	if enum := taskList(prop["enum"]); enum != nil {
		return ok && slices.ContainsFunc(enum, func(e any) bool { return reflect.DeepEqual(e, v) })
	}
	return ok
}
func taskFits(args, schema map[string]any) bool {
	props := asBillingMap(schema["properties"])
	for _, k := range taskList(schema["required"]) {
		if _, ok := args[text(k)]; !ok {
			return false
		}
	}
	for k, v := range args {
		p, ok := props[k]
		if !ok || !taskTakes(asBillingMap(p), v) {
			return false
		}
	}
	return true
}

func (tools taskTools) resolve(name string, args map[string]any) (string, map[string]any) {
	declared := func(s string) bool {
		return slices.ContainsFunc(tools, func(fn map[string]any) bool { return fn["name"] == s })
	}
	if name == "run_mcp" {
		inner := text(args["tool_name"])
		if inner == "" {
			inner = text(args["name"])
		}
		if inner != "" {
			name = inner
			if !declared(name) && declared(strings.TrimPrefix(name, "client_")) {
				name = strings.TrimPrefix(name, "client_")
			}
			raw := args["args"]
			if raw == nil {
				raw = args["arguments"]
			}
			args = taskObject(raw)
			if args == nil {
				args = map[string]any{}
				if s, ok := raw.(string); ok && !json.Valid([]byte(s)) {
					args["arguments"] = s
				}
			}
		}
	}
	if declared(name) {
		return name, args
	}
	plain := plainTaskName(name)
	var same, agents taskTools
	for _, fn := range tools {
		n := text(fn["name"])
		if plainTaskName(n) == plain {
			same = append(same, fn)
		}
		if plain != "task" || !taskAgentName.MatchString(n) {
			continue
		}
		props := asBillingMap(taskObject(fn["parameters"])["properties"])
		prompt := asBillingMap(props["prompt"])
		if prompt == nil || !taskTakes(prompt, "") || taskInherits.MatchString(text(fn["description"])) || taskInherits.MatchString(text(prompt["description"])) {
			continue
		}
		fork := false
		for k := range props {
			if strings.Contains(strings.ToLower(k), "fork") {
				fork = true
			}
		}
		if !fork {
			agents = append(agents, fn)
		}
	}
	if len(same) == 1 && taskFits(args, taskObject(same[0]["parameters"])) {
		return text(same[0]["name"]), args
	}
	if len(agents) != 1 {
		return name, args
	}
	schema := taskObject(agents[0]["parameters"])
	props := asBillingMap(schema["properties"])
	prompt := text(args["prompt"])
	if q := text(args["query"]); q != "" {
		if prompt != "" && prompt != q {
			return name, args
		}
		prompt = q
	}
	if strings.TrimSpace(prompt) == "" {
		return name, args
	}
	out := map[string]any{"prompt": prompt}
	for k, v := range args {
		if v != nil && v != "" && k != "query" && k != "subagent_type" && (k != "response_language" || props[k] != nil) {
			out[k] = v
		}
	}
	if kind := text(args["subagent_type"]); kind != "" {
		for _, k := range []string{"subagent_type", "agent_type", "agent_preset", "agent"} {
			if props[k] == nil {
				continue
			}
			allowed := taskList(asBillingMap(props[k])["enum"])
			if out[k] == nil && (slices.Contains(allowed, any(kind)) || allowed == nil && k == "subagent_type" && !slices.Contains([]string{"search", "generalpurposetask", "linuxoperationexpert"}, plainTaskName(kind))) {
				out[k] = kind
			}
			break
		}
	}
	if taskFits(out, schema) {
		return text(agents[0]["name"]), out
	}
	return name, args
}
