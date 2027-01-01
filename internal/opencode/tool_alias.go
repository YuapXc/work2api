package opencode

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"work2api/internal/core/protocol"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

// Tool definitions from jasonxu114514/opencode2api a6601da and the OpenCode CLI.
//
//go:embed opencode_tools.json
var officialToolJSON []byte
var officialTools = func() map[string]struct {
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
} {
	var definitions map[string]struct {
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	}
	if err := json.Unmarshal(officialToolJSON, &definitions); err != nil {
		panic(err)
	}
	return definitions
}()

var zenToolDescriptions = map[string]string{
	"Edit an existing UTF-8 text file by replacing literal text.":                                                                                 "Replace an exact piece of text in a UTF-8 file that already exists.",
	"Read a UTF-8 text file and return line-numbered content.":                                                                                    "Read a UTF-8 text file. Each line comes back with its number.",
	"Load the full instructions for a skill. Call it before acting on a task that names or clearly matches a skill in the session skill catalog.": "Open a skill's whole instructions. Use it first when a task names a skill from the session's skill catalog, or plainly fits one.",
}

// Zen v2 recognizes these tools by name and argument shape. A namesake
// such as read(file_path) must keep using the client's opaque alias.
func nativeZenTools(input map[string]any, proto protocol.Protocol) map[string]bool {
	var native map[string]bool
	for _, raw := range jsonutil.SliceAt(input, "tools") {
		name := anonymousToolName(proto, raw)
		var key string
		switch name {
		case "read", "edit":
			key = "path"
		case "glob", "grep":
			key = "pattern"
		case "shell":
			key = "command"
		default:
			continue
		}
		fn, _ := raw.(map[string]any)
		schema := "parameters"
		if proto == protocol.Chat {
			fn = jsonutil.MapAt(fn, "function")
		}
		if proto == protocol.Anthropic {
			schema = "input_schema"
		}
		declared := jsonutil.MapAt(fn, schema, "properties")[key] != nil
		if native == nil {
			native = map[string]bool{}
		}
		old, seen := native[name]
		native[name] = declared && (!seen || old)
	}
	return native
}

// Isolate conflicting names and prefixes from compatibility tools and aliases.
// Schemas and tool argument strings stay opaque.
func aliasClientTools(input map[string]any, proto protocol.Protocol, anonymous, compatibilityTools bool, native map[string]bool) (map[string]any, map[string]string) {
	forward, reverse := map[string]string{}, map[string]string{}
	used := map[string]bool{}
	for _, raw := range jsonutil.SliceAt(input, "tools") {
		if name := anonymousToolName(proto, raw); name != "" {
			used[name] = true
		}
	}
	var reserved []string
	if compatibilityTools {
		reserved = append(reserved, anonymousCoreTools...)
	}
	for name := range used {
		if _, known := officialTools[name]; known || name == "bash" {
			reserved = append(reserved, name)
		}
	}

	reword := compatibilityTools
	for _, raw := range jsonutil.SliceAt(input, "tools") {
		tool, _ := raw.(map[string]any)
		if proto == protocol.Chat {
			tool = jsonutil.MapAt(tool, "function")
		}
		if zenToolDescriptions[strings.TrimSpace(jsonutil.StringAt(tool, "description"))] != "" {
			reword = true
			break
		}
	}
	if !anonymous && len(reserved) == 0 && !reword {
		return input, nil
	}
	sort.Strings(reserved)
	const aliasPrefix = "mcp_"
	for name := range used {
		if native[name] {
			continue
		}
		i := sort.SearchStrings(reserved, name)
		conflicts := i < len(reserved) && strings.HasPrefix(reserved[i], name)
		if !anonymous && !conflicts && !strings.HasPrefix(aliasPrefix, name) && !strings.HasPrefix(name, aliasPrefix) {
			continue
		}
		sum := sha256.Sum256([]byte("opencode-client-tool\x00" + name))
		alias := aliasPrefix + hex.EncodeToString(sum[:12])
		for used[alias] {
			alias += "_"
		}
		forward[name], reverse[alias] = alias, name
	}
	if len(forward) == 0 && !reword {
		return input, nil
	}
	out := copyAliasMap(input)
	tools := append([]any(nil), jsonutil.SliceAt(input, "tools")...)
	out["tools"] = tools
	description := func(obj map[string]any) {
		if obj == nil {
			return
		}
		value := jsonutil.StringAt(obj, "description")
		if replacement := zenToolDescriptions[strings.TrimSpace(value)]; replacement != "" {
			value = replacement
		}
		if compatibilityTools {
			value = strings.ReplaceAll(value, " ", "\u00a0")
		}
		if _, exists := obj["description"].(string); exists {
			obj["description"] = value
		}
	}
	rename := func(obj map[string]any) {
		if name := jsonutil.StringAt(obj, "name"); forward[name] != "" {
			obj["name"] = forward[name]
		}
	}
	for i, raw := range tools {
		tool, _ := raw.(map[string]any)
		tool = copyAliasMap(tool)
		tools[i] = tool
		if proto == protocol.Chat {
			fn := copyAliasMap(jsonutil.MapAt(tool, "function"))
			tool["function"] = fn
			rename(fn)
			description(fn)
		} else {
			rename(tool)
			description(tool)
		}
	}
	choice := copyAliasMap(jsonutil.MapAt(input, "tool_choice"))
	if choice != nil {
		out["tool_choice"] = choice
		if fn := jsonutil.MapAt(choice, "function"); fn != nil {
			choice["function"] = copyAliasMap(fn)
		}
	}
	if proto == protocol.Chat {
		rename(jsonutil.MapAt(choice, "function"))
	} else {
		rename(choice)
	}
	allowed := jsonutil.SliceAt(choice, "tools")
	if allowed != nil {
		allowed = append([]any(nil), allowed...)
		choice["tools"] = allowed
	}
	for i, raw := range allowed {
		tool, _ := raw.(map[string]any)
		tool = copyAliasMap(tool)
		allowed[i] = tool
		if fn := jsonutil.MapAt(tool, "function"); fn != nil {
			tool["function"] = copyAliasMap(fn)
		}
		rename(tool)
		rename(jsonutil.MapAt(tool, "function"))
	}
	if subset := jsonutil.MapAt(choice, "allowed_tools"); subset != nil {
		subset = copyAliasMap(subset)
		choice["allowed_tools"] = subset
		tools := append([]any(nil), jsonutil.SliceAt(subset, "tools")...)
		subset["tools"] = tools
		for i, raw := range tools {
			tool, _ := raw.(map[string]any)
			tool = copyAliasMap(tool)
			tools[i] = tool
			if fn := jsonutil.MapAt(tool, "function"); fn != nil {
				tool["function"] = copyAliasMap(fn)
			}
			rename(tool)
			rename(jsonutil.MapAt(tool, "function"))
		}
	}
	for _, field := range []string{"messages", "input"} {
		items, ok := input[field].([]any)
		if !ok || len(forward) == 0 {
			continue
		}
		var updated []any
		for i, raw := range items {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			content := aliasToolContent(jsonutil.SliceAt(item, "content"), forward, proto)
			calls := jsonutil.SliceAt(item, "tool_calls")
			if content == nil && len(calls) == 0 && item["type"] != "function_call" {
				continue
			}
			if updated == nil {
				updated = append([]any(nil), items...)
				out[field] = updated
			}
			item = copyAliasMap(item)
			updated[i] = item
			if content != nil {
				item["content"] = content
			}
			if item["type"] == "function_call" {
				rename(item)
			}
			if calls != nil {
				calls = append([]any(nil), calls...)
				item["tool_calls"] = calls
			}
			for j, raw := range calls {
				call, _ := raw.(map[string]any)
				call = copyAliasMap(call)
				calls[j] = call
				if fn := jsonutil.MapAt(call, "function"); fn != nil {
					call["function"] = copyAliasMap(fn)
				}
				rename(jsonutil.MapAt(call, "function"))
			}
		}
	}
	return out, reverse
}

func aliasToolContent(content []any, names map[string]string, proto protocol.Protocol) []any {
	var updated []any
	for i, raw := range content {
		block, _ := raw.(map[string]any)
		switch block["type"] {
		case "tool_use":
			alias := names[jsonutil.StringAt(block, "name")]
			if alias == "" {
				continue
			}
			block = copyAliasMap(block)
			block["name"] = alias
		case "tool_result":
			if proto != protocol.Anthropic {
				continue
			}
			refs := aliasToolReferences(jsonutil.SliceAt(block, "content"), names)
			if refs == nil {
				continue
			}
			block = copyAliasMap(block)
			block["content"] = refs
		default:
			continue
		}
		if updated == nil {
			updated = append([]any(nil), content...)
		}
		updated[i] = block
	}
	return updated
}

func aliasToolReferences(parts []any, names map[string]string) []any {
	var updated []any
	for i, raw := range parts {
		part, _ := raw.(map[string]any)
		if part["type"] != "tool_reference" {
			continue
		}
		alias := names[jsonutil.StringAt(part, "tool_name")]
		if alias == "" {
			continue
		}
		if updated == nil {
			updated = append([]any(nil), parts...)
		}
		ref := copyAliasMap(part)
		ref["tool_name"] = alias
		updated[i] = ref
	}
	return updated
}

// Visit only protocol-defined tool names, never text, schemas or arguments.
func visitToolNames(obj map[string]any, visit func(map[string]any)) {
	item := func(value map[string]any) {
		if value["type"] == "function_call" || value["type"] == "tool_use" {
			visit(value)
		}
	}
	item(obj)
	item(jsonutil.MapAt(obj, "item"))
	item(jsonutil.MapAt(obj, "content_block"))
	for _, field := range []string{"output", "content"} {
		for _, raw := range jsonutil.SliceAt(obj, field) {
			v, _ := raw.(map[string]any)
			item(v)
		}
	}
	if response := jsonutil.MapAt(obj, "response"); response != nil {
		visitToolNames(response, visit)
	}
	for _, raw := range jsonutil.SliceAt(obj, "choices") {
		choice, _ := raw.(map[string]any)
		for _, field := range []string{"delta", "message"} {
			message := jsonutil.MapAt(choice, field)
			visit(jsonutil.MapAt(message, "function_call"))
			for _, raw := range jsonutil.SliceAt(message, "tool_calls") {
				call, _ := raw.(map[string]any)
				visit(jsonutil.MapAt(call, "function"))
			}
		}
	}
}

func restoreToolNames(obj map[string]any, names map[string]string) bool {
	changed := false
	visitToolNames(obj, func(item map[string]any) {
		if original := names[jsonutil.StringAt(item, "name")]; original != "" {
			item["name"] = original
			changed = true
		}
	})
	return changed
}

type partialToolCall struct {
	name string
	args strings.Builder
}

type toolAliasWriter struct {
	http.ResponseWriter
	prior        *protocol.Usage
	external     protocol.Protocol
	names        map[string]string
	blocked      map[string]bool
	frames       protocol.SSEBuffer
	failure      error
	partialTools map[[2]int]*partialToolCall
	heldBytes    int
}

func (w *toolAliasWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *toolAliasWriter) Flush()                      { _ = w.FlushError() }

func (w *toolAliasWriter) FlushError() error {
	if w.failure != nil {
		return w.failure
	}
	w.failure = http.NewResponseController(w.ResponseWriter).Flush()
	return w.failure
}

func (w *toolAliasWriter) holdsToolPrefix(name string) bool {
	for alias := range w.names {
		if strings.HasPrefix(alias, name) {
			return true
		}
	}
	for blocked := range w.blocked {
		if strings.HasPrefix(blocked, name) {
			return true
		}
	}
	return false
}

func (w *toolAliasWriter) rewriteChatTool(key [2]int, fn map[string]any) bool {
	fragment, _ := fn["name"].(string)
	partial := w.partialTools[key]
	if fragment == "" && partial == nil {
		return false
	}
	candidate := fragment
	if partial != nil {
		candidate = partial.name + fragment
	}
	if w.blocked[candidate] {
		w.failure = fmt.Errorf("upstream selected a non-executable compatibility tool")
		return false
	}
	args, hasArgs := fn["arguments"].(string)
	hold := w.names[candidate] == "" && w.holdsToolPrefix(candidate)
	if (hold || partial != nil) && fn["arguments"] != nil && !hasArgs {
		w.failure = fmt.Errorf("invalid fragmented tool arguments")
		return false
	}
	if hold {
		if len(fragment)+len(args) > streamwatch.DefaultMaxEventBytes-w.heldBytes {
			w.failure = fmt.Errorf("unresolved tool call exceeds stream buffer limit")
			return false
		}
		if partial == nil {
			if w.partialTools == nil {
				w.partialTools = map[[2]int]*partialToolCall{}
			}
			partial = &partialToolCall{}
			w.partialTools[key] = partial
		}
		partial.name = candidate
		partial.args.WriteString(args)
		w.heldBytes += len(fragment) + len(args)
		delete(fn, "name")
		delete(fn, "arguments")
		return true
	}
	if partial == nil {
		return false
	}
	fn["name"] = candidate
	if partial.args.Len() > 0 || hasArgs {
		fn["arguments"] = partial.args.String() + args
	}
	w.heldBytes -= len(partial.name) + partial.args.Len()
	delete(w.partialTools, key)
	return true
}

func (w *toolAliasWriter) rewriteObject(obj map[string]any) bool {
	if obj == nil {
		if len(w.partialTools) > 0 {
			w.failure = fmt.Errorf("incomplete client tool name")
		}
		return false
	}
	changed := false
	for position, rawChoice := range jsonutil.SliceAt(obj, "choices") {
		choice, _ := rawChoice.(map[string]any)
		choiceIndex := position
		if choice["index"] != nil {
			choiceIndex = jsonutil.IntAt(choice, "index")
		}
		for position, rawCall := range jsonutil.SliceAt(jsonutil.MapAt(choice, "delta"), "tool_calls") {
			call, _ := rawCall.(map[string]any)
			fn := jsonutil.MapAt(call, "function")
			if fn == nil {
				continue
			}
			callIndex := position
			if call["index"] != nil {
				callIndex = jsonutil.IntAt(call, "index")
			}
			changed = w.rewriteChatTool([2]int{choiceIndex, callIndex}, fn) || changed
			if w.failure != nil {
				return false
			}
		}
		if jsonutil.StringAt(choice, "finish_reason") != "" {
			for key := range w.partialTools {
				if key[0] == choiceIndex {
					w.failure = fmt.Errorf("incomplete client tool name")
					return false
				}
			}
		}
	}
	visitToolNames(obj, func(item map[string]any) {
		if w.blocked[jsonutil.StringAt(item, "name")] {
			w.failure = fmt.Errorf("upstream selected a non-executable compatibility tool")
		}
	})
	if w.failure != nil {
		return false
	}
	return restoreToolNames(obj, w.names) || changed
}

func (w *toolAliasWriter) rewriteEvent(event map[string]any) error {
	w.rewriteObject(event)
	return w.failure
}

func (w *toolAliasWriter) rewrite(raw []byte) []byte {
	if bytes.Equal(raw, []byte("[DONE]")) {
		w.rewriteObject(nil)
		return raw
	}
	var obj map[string]any
	if jsonutil.UnmarshalPayload(raw, &obj) != nil {
		return raw
	}
	if w.prior != nil {
		if !carryZenUsage(obj, w.external, *w.prior) {
			return raw
		}
	} else if !w.rewriteObject(obj) {
		return raw
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		w.failure = err
		return raw
	}
	return encoded
}
func (w *toolAliasWriter) Write(p []byte) (int, error) {
	if w.failure != nil {
		return 0, w.failure
	}
	w.Header().Del("Content-Length")
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		rewritten := w.rewrite(p)
		if w.failure != nil {
			return 0, w.failure
		}
		_, err := w.ResponseWriter.Write(rewritten)
		return len(p), err
	}
	_, w.failure = w.frames.Feed(p, func(frame []byte) error {
		payload := protocol.SSEData(frame)
		if len(payload) > 0 {
			rewritten := w.rewrite(payload)
			if w.failure != nil {
				return w.failure
			}
			if !bytes.Equal(rewritten, payload) {
				frame = protocol.ReplaceSSEData(frame, rewritten)
			}
		}
		_, err := w.ResponseWriter.Write(frame)
		return err
	})
	if w.failure != nil {
		return 0, w.failure
	}
	return len(p), nil
}
func (w *toolAliasWriter) Finish() error {
	if w.failure != nil {
		return w.failure
	}
	if len(w.frames.Pending()) > 0 {
		return fmt.Errorf("incomplete tool alias response event")
	}
	if len(w.partialTools) > 0 {
		return fmt.Errorf("incomplete client tool name")
	}
	return nil
}

// Payload strings and schemas are immutable during name lowering. Copy only
// the containers whose name fields will be changed, not megabytes of history.
func copyAliasMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	out := make(map[string]any, len(input))
	for k, v := range input {
		out[k] = v
	}
	return out
}

// Retain references in the client's instructions without editing their text.
// Some compatible backends ignore allowed_tools; explain the aliases explicitly
// rather than forcing a function when the caller requested automatic choice.
func describeClientTools(input map[string]any, proto protocol.Protocol, names map[string]string, anonymous bool) map[string]any {
	if len(names) == 0 && !anonymous {
		return input
	}
	tools := []string{}
	for _, raw := range jsonutil.SliceAt(input, "tools") {
		if name := anonymousToolName(proto, raw); name != "" {
			tools = append(tools, name)
		}
	}
	sort.Strings(tools)
	var note strings.Builder
	note.WriteString("Gateway tool routing: only these caller-supplied tools can be executed: ")
	if len(tools) == 0 {
		note.WriteString("none")
	} else {
		note.WriteString(strings.Join(tools, ", "))
	}
	note.WriteString(". Respect the caller's tool_choice; automatic selection may answer without a tool. ")
	aliases := make([]string, 0, len(names))
	for alias := range names {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		fmt.Fprintf(&note, "Instructions referring to %q mean the caller tool %q; use that tool's exact declared argument schema. ", names[alias], alias)
	}
	if anonymous {
		note.WriteString("Additional built-in tool declarations are compatibility placeholders, not executable tools. Never call a tool outside the caller-supplied list.")
	}
	out := copyAliasMap(input)
	text := note.String()
	switch proto {
	case protocol.Anthropic:
		if system, ok := input["system"].(string); ok {
			out["system"] = text + "\n\n" + system
		} else if blocks, ok := input["system"].([]any); ok {
			out["system"] = append([]any{map[string]any{"type": "text", "text": text}}, blocks...)
		} else if input["system"] == nil {
			out["system"] = text
		} else {
			return input
		}
	case protocol.Responses:
		instructions, ok := input["instructions"].(string)
		if input["instructions"] != nil && !ok {
			return input
		}
		out["instructions"] = text + "\n\n" + instructions
	default:
		if input["messages"] != nil {
			if _, ok := input["messages"].([]any); !ok {
				return input
			}
		}
		messages := jsonutil.SliceAt(input, "messages")
		out["messages"] = append([]any{map[string]any{"role": "system", "content": text}}, messages...)
	}
	return out
}
