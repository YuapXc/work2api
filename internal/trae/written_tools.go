package trae

import (
	"bytes"
	"encoding/xml"
	"errors"
	"maps"
	"regexp"
	"strings"
	"work2api/internal/core/protocol"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

type writtenCall struct {
	name string
	args map[string]any
}

type writtenTools struct {
	made          *strings.Builder
	hadCall       bool
	userPos       int
	buf           []byte
	end           string
	plain, fenced bool
	copied, over  bool
	copyArgs      *copiedArguments
	json          *protocol.TextToolParser
}

const copiedHeaderLimit = 400
const copiedPrefix = "[Assistant called tool "
const resultPrefix = "Tool result (call_id="

var copiedHeader = regexp.MustCompile(`^\[Assistant called tool (\S+) \(call_id=[^)\n]*\) with arguments:`)
var resultHeader = regexp.MustCompile(`^Tool result \(call_id=[^)\n]*\):`)

var promptedTool = regexp.MustCompile(`^[ \t]*(?:[0-9]{1,2}[.)][ \t]*)?(ToolSearch|DeferExecuteTool)[ \t]*\((?s:(.*))\);?$`)
var namedTool = regexp.MustCompile(`^<tool_call(?:\s+name="([^"]+)")?>(?s:(.*))</tool_call>$`)

func parseWritten(s string) []writtenCall {
	s = strings.TrimSpace(s)
	if m := promptedTool.FindStringSubmatch(s); m != nil {
		if args := taskObject(m[2]); args != nil {
			return []writtenCall{{m[1], args}}
		}
	}
	if m := namedTool.FindStringSubmatch(s); m != nil {
		name, args := m[1], taskObject(m[2])
		if name == "" {
			name, args = text(args["name"]), taskObject(args["arguments"])
		}
		if name != "" && args != nil {
			return []writtenCall{{name, args}}
		}
	}
	if !strings.HasPrefix(s, "<function_calls>") && !strings.HasPrefix(s, "<｜DSML｜tool_calls>") {
		return nil
	}
	var block struct {
		Calls []struct {
			Name   string `xml:"name,attr"`
			Params []struct {
				Name   string `xml:"name,attr"`
				String string `xml:"string,attr"`
				Value  string `xml:",chardata"`
			} `xml:"parameter"`
		} `xml:"invoke"`
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "<｜DSML｜", "<"), "</｜DSML｜", "</")
	if xml.Unmarshal([]byte(s), &block) != nil {
		return nil
	}
	var calls []writtenCall
	for _, c := range block.Calls {
		if c.Name == "" {
			return nil
		}
		args := map[string]any{}
		for _, p := range c.Params {
			if p.Name == "" {
				return nil
			}
			var value any
			if p.String == "true" || jsonutil.UnmarshalPayload([]byte(p.Value), &value) != nil {
				value = p.Value
			}
			args[p.Name] = value
		}
		calls = append(calls, writtenCall{c.Name, args})
	}
	return calls
}

// A copied call ends at the argument object's closing brace, even when
// the model omits the outer ']' or writes another call in the same chunk.
// Scan only new bytes; arrays and quoted braces can span many deltas.
type copiedArguments struct {
	hybrid            *hybridCall
	name              string
	start, pos, depth int
	quoted, escaped   bool
}

func (a *copiedArguments) scan(buf []byte) (complete, prose bool) {
	for a.pos < len(buf) {
		c := buf[a.pos]
		a.pos++
		if a.depth == 0 {
			switch c {
			case ' ', '\r', '\n', '\t':
				continue
			case ']':
				return true, false
			case '{':
				a.start = a.pos - 1
			default:
				return false, true
			}
		}
		if a.quoted {
			if a.escaped {
				a.escaped = false
			} else if c == '\\' {
				a.escaped = true
			} else if c == '"' {
				a.quoted = false
			}
			continue
		}
		switch c {
		case '"':
			a.quoted = true
		case '{':
			a.depth++
		case '}':
			a.depth--
			if a.depth == 0 {
				return true, false
			}
		}
	}
	return false, false
}

// readCopied consumes complete calls in place. Keep the last partial
// header or argument object for the next delta.
func (p *writtenTools) readCopied(tools taskTools, complete bool, calls []writtenCall) ([]writtenCall, bool, error) {
	for len(p.buf) > 0 {
		if p.copyArgs == nil {
			if p.copied {
				p.buf = bytes.TrimLeft(p.buf, " \t\r\n")
				p.buf = bytes.TrimLeft(bytes.TrimPrefix(p.buf, []byte("]")), " \t\r\n")
				if len(p.buf) == 0 {
					break
				}
			}
			line := p.buf[:min(len(p.buf), copiedHeaderLimit)]
			head := bytes.TrimLeft(line, " \t")
			prefix := []byte(copiedPrefix)
			if bytes.HasPrefix(head, prefix) {
				if m := copiedHeader.FindSubmatchIndex(head); m != nil {
					if fn := tools.find(string(head[m[2]:m[3]]), false); fn != nil {
						p.copyArgs = &copiedArguments{name: text(fn["name"]), pos: len(line) - len(head) + m[1]}
					}
				} else if m := hybridHeader.FindSubmatchIndex(head); m != nil {
					if fn := tools.find(string(head[m[2]:m[3]]), false); fn != nil {
						pos := len(line) - len(head) + m[1]
						p.copyArgs = &copiedArguments{name: text(fn["name"]), pos: pos, start: pos, hybrid: &hybridCall{props: asBillingMap(taskObject(fn["parameters"])["properties"]), args: map[string]any{}}}
					}
				} else if !complete && len(p.buf) < copiedHeaderLimit {
					return calls, true, nil
				}
			} else if !complete && len(p.buf) < copiedHeaderLimit && bytes.HasPrefix(prefix, head) {
				return calls, true, nil
			}
			if p.copyArgs == nil {
				if p.copied {
					p.over = true
					p.buf = nil
				}
				return calls, p.copied, nil
			}
		}
		a := p.copyArgs
		var done, prose bool
		if a.hybrid != nil {
			done, prose = a.hybrid.scan(p.buf, &a.pos)
		} else {
			done, prose = a.scan(p.buf)
		}
		if !done && !prose {
			return calls, true, nil
		}
		p.copyArgs = nil
		if prose {
			if p.copied {
				p.over = true
				p.buf = nil
			}
			return calls, p.copied, nil
		}
		if len(calls) >= streamwatch.MaxReplyItems {
			return calls, true, streamwatch.ErrReplyLimit
		}
		args := map[string]any{}
		if a.hybrid != nil {
			args = a.hybrid.args
		} else if a.start > 0 && jsonutil.UnmarshalPayload(p.buf[a.start:a.pos], &args) != nil {
			return calls, true, errors.New("Trae 返回的文本工具参数格式无效")
		}
		calls = append(calls, writtenCall{a.name, args})
		p.copied = true
		p.buf = p.buf[a.pos:]
	}
	p.buf = nil
	return calls, true, nil
}

func (p *writtenTools) candidate(line []byte) bool {
	head := string(line)
	if strings.HasPrefix(head, "```") || strings.HasPrefix(head, "~~~") {
		p.fenced = !p.fenced
		return false
	}
	if strings.HasPrefix("```", head) || strings.HasPrefix("~~~", head) {
		return true
	}
	if p.fenced {
		return false
	}
	if strings.HasPrefix(resultPrefix, head) || strings.HasPrefix(head, resultPrefix) {
		if resultHeader.Match(line) {
			if p.made == nil {
				p.made = &strings.Builder{}
			}
		}
		return true
	}
	if head[0] == '<' {
		for _, tag := range []string{"tool_call", "function_calls", "｜DSML｜tool_calls"} {
			prefix := "<" + tag
			if strings.HasPrefix(prefix, head) {
				return true
			}
			if strings.HasPrefix(head, prefix+">") || tag == "tool_call" && strings.HasPrefix(head, prefix+" ") {
				p.end = "</" + tag + ">"
				return true
			}
		}
		return false
	}
	if head[0] >= '0' && head[0] <= '9' {
		n := 1
		if len(head) > 1 && head[1] >= '0' && head[1] <= '9' {
			n++
		}
		if len(head) == n {
			return true
		}
		if head[n] != '.' && head[n] != ')' {
			return false
		}
		head = strings.TrimLeft(head[n+1:], " \t")
	}
	for _, name := range []string{"ToolSearch", "DeferExecuteTool"} {
		if strings.HasPrefix(name, head) {
			return true
		}
		if tail, ok := strings.CutPrefix(head, name); ok {
			tail = strings.TrimLeft(tail, " \t")
			if tail == "" {
				return true
			}
			if tail[0] != '(' {
				return false
			}
			arg := strings.TrimLeft(tail[1:], " \t")
			if arg == "" {
				return true
			}
			if arg[0] == '{' {
				p.end = ")"
				return true
			}
		}
	}
	return false
}

// Hold only lines which can still become a tool call; prose streams immediately.
func (p *writtenTools) feed(delta string, final bool, tools taskTools) (string, []writtenCall, error) {
	if len(tools) == 0 {
		return delta, nil, nil
	}
	if p.over {
		return "", nil, nil
	}
	if p.made == nil && !p.copied && p.json == nil && len(p.buf) == 0 && len(delta) > 0 && (p.plain || !strings.ContainsAny(delta[:1], " \t<0123456789TD[`~{")) && !strings.Contains(delta, "\n") {
		p.plain = true
		return delta, nil, nil
	}
	var visible strings.Builder
	sent := &visible
	if p.made != nil {
		sent = p.made
	}
	var calls []writtenCall
	flush := func() {
		raw := string(p.buf)
		p.buf = nil
		p.end = ""
		found := parseWritten(raw)
		for _, c := range found {
			if c.name != "ToolSearch" && c.name != "DeferExecuteTool" && !tools.placeholder(c.name) && tools.find(c.name, false) == nil {
				found = nil
				break
			}
		}
		if len(found) > 0 {
			calls = append(calls, found...)
		} else {
			sent.WriteString(raw)
		}
	}
	readJSON := func(line string, end bool) error {
		parts, err := p.json.Feed(line, end)
		if err != nil {
			return err
		}
		for _, part := range parts {
			sent.WriteString(part.Text)
			for _, raw := range part.Calls {
				fn := asBillingMap(asBillingMap(raw)["function"])
				calls = append(calls, writtenCall{text(fn["name"]), taskObject(fn["arguments"])})
			}
		}
		if len(parts) > 0 || end {
			p.json = nil
		}
		return nil
	}
	for len(delta) > 0 {
		line, rest, complete := strings.Cut(delta, "\n")
		if complete {
			line = delta[:len(line)+1]
		}
		delta = rest
		if p.made != nil && p.made.Len()+len(line) > streamwatch.DefaultMaxLineBytes {
			return "", nil, streamwatch.ErrSSEEventTooLarge
		}
		if p.over {
			break
		}
		if p.made != nil && p.copyArgs == nil && p.end == "" && p.json == nil && !p.fenced && p.userLine(line) {
			p.over = true
			p.made = nil
			p.buf = nil
			break
		}
		if p.copied && len(p.buf) == 0 && len(line) > 0 && !strings.ContainsAny(line[:1], "[ ]\r\n\t") {
			p.over = true
			break
		}
		if p.json != nil {
			if err := readJSON(line, false); err != nil {
				return "", nil, err
			}
			p.plain = p.json == nil && !complete
			continue
		}
		if p.plain || p.fenced && len(p.buf) == 0 && len(line) > 0 && !strings.ContainsAny(line[:1], " \t`~") {
			sent.WriteString(line)
			p.plain = !complete
			continue
		}
		if !p.fenced && !p.copied && p.end == "" && (len(p.buf) == 0 || len(bytes.TrimSpace(p.buf)) == 0) && strings.HasPrefix(strings.TrimLeft(line, " \t"), "{") {
			sent.Write(p.buf)
			p.buf = nil
			trimmed := strings.TrimLeft(line, " \t")
			sent.WriteString(line[:len(line)-len(trimmed)])
			line = trimmed
			p.json = &protocol.TextToolParser{}
			if err := readJSON(line, false); err != nil {
				return "", nil, err
			}
			p.plain = p.json == nil && !complete
			continue
		}
		if !p.copied && len(p.buf) == 0 && len(line) > 0 && !strings.ContainsAny(line[:1], " \t<0123456789TD[`~") {
			sent.WriteString(line)
			p.plain = !complete
			continue
		}
		if len(p.buf)+len(line) > streamwatch.DefaultMaxLineBytes {
			return "", nil, streamwatch.ErrSSEEventTooLarge
		}
		p.buf = append(p.buf, line...)
		if p.end == "" {
			head := bytes.TrimLeft(p.buf[:min(len(p.buf), copiedHeaderLimit)], " \t")
			if !p.fenced && (p.copied || p.copyArgs != nil || len(head) > 0 && head[0] == '[') {
				var handled bool
				var err error
				calls, handled, err = p.readCopied(tools, complete, calls)
				if err != nil {
					return sent.String(), calls, err
				}
				if handled {
					continue
				}
			}
			possible := p.candidate(head)
			if p.made != nil && sent == &visible {
				sent = p.made
				p.userPos = -1
				if complete {
					p.userPos = 0
				}
				sent.Write(p.buf)
				p.buf = nil
				p.plain = !complete
				continue
			}
			if p.over {
				p.buf = nil
				break
			}
			if p.end == "" && (!possible || complete || len(p.buf) >= copiedHeaderLimit) {
				sent.Write(p.buf)
				p.buf = nil
				p.plain = !complete
				continue
			}
		}
		if complete && p.end != "" {
			suffix := bytes.TrimRight(p.buf[max(0, len(p.buf)-128):], " \r\t\n;")
			if bytes.HasSuffix(suffix, []byte(p.end)) {
				flush()
			}
		}
	}
	if final && p.copyArgs != nil {
		a := p.copyArgs
		switch {
		case a.hybrid != nil && !a.hybrid.started:
			p.copyArgs = nil
		case a.hybrid != nil && (p.hadCall || len(calls) > 0):
			p.buf = nil
			p.copyArgs = nil
		default:
			return visible.String(), calls, errors.New("Trae 返回的文本工具参数被截断")
		}
	}
	if final && len(p.buf) > 0 && !p.copied {
		flush()
	}
	if final && p.json != nil {
		if err := readJSON("", true); err != nil {
			return "", nil, err
		}
	}
	p.hadCall = p.hadCall || len(calls) > 0
	if p.made != nil {
		if p.hadCall {
			p.made.Reset()
		} else if final && !p.over {
			visible.WriteString(p.made.String())
		}
	}
	return visible.String(), calls, nil
}

func (tools taskTools) ownsCall(name string, args map[string]any, keys ...string) bool {
	fn := tools.find(name, false)
	if fn == nil {
		return false
	}
	props := asBillingMap(taskObject(fn["parameters"])["properties"])
	// A namesake belongs to the client unless the call uses a Trae field
	// absent from the client's schema. In particular, query is client-owned.
	for _, key := range keys {
		if _, present := args[key]; present {
			if _, declared := props[key]; !declared {
				return false
			}
		}
	}
	return true
}

func (tools taskTools) unwrapCall(name string, args map[string]any, internalKeys ...string) (string, map[string]any) {
	if name == "DeferExecuteTool" && !tools.ownsCall(name, args, internalKeys...) {
		name = taskField(args, "toolName", "tool_name", "name")
		for _, key := range []string{"params", "arguments", "input", "args"} {
			if args[key] != nil {
				return name, taskObject(args[key])
			}
		}
		return name, map[string]any{}
	}
	return name, args
}

// Some native calls have the closing DSML invoke marker and its parameters
// in the name field. Explicit argument fields take precedence.
var cutToolName = regexp.MustCompile(`^([A-Za-z_][\w.:-]*)"\s*>\s*<?\s*(parameter\s+name\s*=)`)
var cutParameter = regexp.MustCompile(`<\s*parameter\s+name\s*=\s*"([^"]+)"(?:\s+\w+\s*=\s*"[^"]*")*\s*>`)

func (tools taskTools) repairToolName(name string, native map[string]any) (string, map[string]any) {
	if len(tools) == 0 || !strings.Contains(name, `"`) {
		return name, native
	}
	head := cutToolName.FindStringSubmatchIndex(name)
	if head == nil {
		return name, native
	}
	fn := tools.find(name[head[2]:head[3]], false)
	if fn == nil {
		return name, native
	}
	rest := "<" + name[head[4]:]
	matches := cutParameter.FindAllStringSubmatchIndex(rest, streamwatch.MaxReplyItems+1)
	if len(matches) == 0 || matches[0][0] != 0 || len(matches) > streamwatch.MaxReplyItems {
		return name, native
	}
	props := asBillingMap(taskObject(fn["parameters"])["properties"])
	fields := make(map[string]any, len(matches))
	nonempty := false
	for i, m := range matches {
		end := len(rest)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		raw, _, _ := strings.Cut(rest[m[1]:end], "</parameter>")
		raw = strings.TrimPrefix(strings.TrimPrefix(raw, "\r\n"), "\n")
		raw = strings.TrimSuffix(strings.TrimSuffix(raw, "\r\n"), "\n")
		key := rest[m[2]:m[3]]
		var v any
		if asBillingMap(props[key])["type"] == "string" || jsonutil.UnmarshalPayload([]byte(raw), &v) != nil {
			v = raw
		}
		fields[key] = v
		nonempty = nonempty || v != nil && strings.TrimSpace(raw) != ""
	}
	if !nonempty {
		return name, native
	}
	maps.Copy(fields, native)
	return text(fn["name"]), fields
}
