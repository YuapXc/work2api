package trae

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"work2api/internal/core/protocol"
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
		if jsonutil.UnmarshalPayload([]byte(s), &m) == nil {
			return m
		}
	}
	return asBillingMap(v)
}
func taskContent(content any, current bool, images *[]string) (string, bool) {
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
		case "file", "input_file", "document":
			t = protocol.AttachmentText(m)
		case "image", "image_url", "input_image":
			if current {
				if images == nil {
					return "", false
				}
				url := taskField(m, "image_url", "url")
				if url == "" {
					url = text(asBillingMap(m["image_url"])["url"])
				}
				*images = append(*images, url)
				t = fmt.Sprintf("[Image #%d]", len(*images))
			} else {
				t = "[历史图片（早前轮次已发过，本轮未重新附上）]"
			}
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
	return agentPrompt(body, nil, false)
}

func agentPrompt(body map[string]any, images *[]string, v5 bool) (string, string, taskTools) {
	messages := taskList(body["messages"])
	end := len(messages)
	for end > 0 && asBillingMap(messages[end-1])["role"] == "assistant" {
		end--
	}
	turn := end
	for turn > 0 && asBillingMap(messages[turn-1])["role"] != "assistant" {
		turn--
	}
	userEnd := end
	for userEnd > 0 && asBillingMap(messages[userEnd-1])["role"] != "user" {
		userEnd--
	}
	userFrom := userEnd
	for userFrom > 0 && asBillingMap(messages[userFrom-1])["role"] == "user" {
		userFrom--
	}
	blocks := make([]string, 1, 2*len(messages)+1)
	var system []string
	names := map[string]string{}
	for i, item := range messages {
		m := asBillingMap(item)
		t, ok := taskContent(m["content"], i >= turn || i >= userFrom && i < userEnd, images)
		if !ok {
			return "", "", nil
		}
		switch role := text(m["role"]); role {
		case "system", "developer":
			if t != "" {
				system = append(system, t)
			}
		case "user", "":
			blocks = append(blocks, "\n\nUser: ", t)
		case "assistant":
			if t == "" {
				blocks = append(blocks, "\n\nAssistant:")
			} else {
				blocks = append(blocks, "\n\nAssistant: ", t)
			}
			for _, v := range taskList(m["tool_calls"]) {
				c := asBillingMap(v)
				fn := asBillingMap(c["function"])
				id, name := text(c["id"]), text(fn["name"])
				names[id] = name
				blocks = append(blocks, "\n[Assistant called tool "+name+" (call_id="+id+") with arguments: "+taskJSON(fn["arguments"])+"]")
			}
		case "tool", "function":
			id := text(m["tool_call_id"])
			name := text(m["name"])
			if name == "" {
				name = names[id]
			}
			if name != "" {
				name = ", name=" + name
			}
			blocks = append(blocks, "\n\nTool result (call_id="+id+name+"):\n", t)
		default:
			blocks = append(blocks, "\n\n"+role+": ", t)
		}
	}
	if len(blocks) == 1 {
		return "", "", nil
	}
	tools := agentTools(body)
	systemText := strings.Join(system, "\n\n")
	if v5 {
		blocks[0] = systemText
		if len(tools) > 0 {
			blocks = append(blocks, "\n\n", v5ToolRule(tools[0]))
		}
	}
	if blocks[0] == "" {
		blocks[1] = strings.TrimPrefix(blocks[1], "\n\n")
	}
	return strings.Join(blocks, ""), systemText, tools
}

func agentTools(body map[string]any) taskTools {
	var tools taskTools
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
		}
	}

	return tools
}

const agentToolSlots = 16
const slotPrefix = "__trae_client_tool_slot_"

type taskToolEntry struct {
	Name        string `json:"name"`
	FullLabel   string `json:"full_label"`
	Description string `json:"description"`
	Schema      string `json:"input_schema"`
}

// V5 explicitly sends a null label. Task does not include this field.
type v5ToolEntry struct {
	taskToolEntry
	Label *string `json:"label"`
}

var agentSlots = func() (slots [agentToolSlots]taskToolEntry) {
	for i := range slots {
		name := fmt.Sprintf("%s%d", slotPrefix, i)
		slots[i] = taskToolEntry{name, "client_" + name, "预留槽位，仅供协议对齐，不提供任何功能，禁止调用。", `{"type":"object","properties":{}}`}
	}
	return slots
}()

func (tools taskTools) placeholder(name string) bool {
	suffix, ok := strings.CutPrefix(strings.TrimPrefix(name, "client_"), slotPrefix)
	if !ok || suffix == "" {
		return false
	}
	for _, c := range suffix {
		if c < '0' || c > '9' {
			return false
		}
	}
	return !tools.declared(name)
}

func (tools taskTools) wire(v5 bool) ([]any, map[string][]string) {
	list := []any{}
	names := map[string][]string{}
	if len(tools) == 0 && v5 {
		return list, names
	}
	size := len(tools)
	if !v5 {
		size = max(size, agentToolSlots)
	}
	entries := make([]any, 0, size)
	names["client"] = make([]string, 0, cap(entries))
	for _, fn := range tools {
		name := text(fn["name"])
		schema := taskJSON(fn["parameters"])
		if schema == "" {
			schema = `{"type":"object","properties":{}}`
		}
		entry := taskToolEntry{name, name, text(fn["description"]), schema}
		if v5 {
			entries = append(entries, v5ToolEntry{taskToolEntry: entry})
		} else {
			entry.FullLabel = tools.label(name)
			entries = append(entries, entry)
		}
		names["client"] = append(names["client"], name)
	}
	if !v5 {
		for i := range agentSlots {
			if len(entries) >= agentToolSlots {
				break
			}
			slot := &agentSlots[i]
			if tools.declared(slot.Name) || tools.declared(slot.FullLabel) {
				continue
			}
			entries = append(entries, slot)
			names["client"] = append(names["client"], slot.Name)
		}
	}
	server := map[string]any{"server_name": "client", "defer_loading_server_name": "client", "tools": entries}
	if v5 {
		server["server_label"], server["description"] = nil, nil
	}
	return append(list, server), names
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

func taskInternal(name string) bool {
	switch name {
	case "Agent", "ToolSearch", "DeferExecuteTool", "SendMessage", "new_context", "run_mcp":
		return true
	}
	return false
}
func (tools taskTools) declared(name string) bool {
	return slices.ContainsFunc(tools, func(fn map[string]any) bool { return fn["name"] == name })
}
func (tools taskTools) label(name string) string {
	if taskInternal(name) {
		for tools.declared(name) {
			name = "client_" + name
		}
	}
	return name
}

func (tools taskTools) resolve(name string, args map[string]any) (string, map[string]any) {
	declared := tools.declared
	if taskInternal(name) && name != "run_mcp" {
		if (name == "Agent" || name == "SendMessage") && len(args) > 0 && declared(name) {
			for _, fn := range tools {
				if fn["name"] == name && taskFits(args, taskObject(fn["parameters"])) {
					return name, args
				}
			}
		}
		return "", nil
	}
	if name == "run_mcp" {
		inner := text(args["tool_name"])
		if inner == "" {
			inner = text(args["name"])
		}
		if server := text(args["server_name"]); inner == "" || server != "" && server != "client" {
			return "", nil
		}
		name = inner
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
	name, args = tools.repairToolName(name, args)
	if tools.placeholder(name) && !declared(strings.TrimPrefix(name, "client_")) {
		return "", nil
	}
	if !declared(name) && strings.HasPrefix(name, "client_") {
		for _, fn := range tools {
			if original := text(fn["name"]); taskInternal(original) && tools.label(original) == name {
				return original, args
			}
		}
		if base := strings.TrimPrefix(name, "client_"); declared(base) {
			name = base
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
