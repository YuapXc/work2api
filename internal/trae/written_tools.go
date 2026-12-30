package trae

import (
	"bytes"
	"encoding/xml"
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
	buf           []byte
	end           string
	plain, fenced bool
	json          *protocol.TextToolParser
}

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

func (p *writtenTools) candidate(head string) bool {
	head = strings.TrimLeft(head, " \t")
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
	if p.json == nil && len(p.buf) == 0 && len(delta) > 0 && (p.plain || !strings.ContainsAny(delta[:1], " \t<0123456789TD`~{")) && !strings.Contains(delta, "\n") {
		p.plain = true
		return delta, nil, nil
	}
	var sent strings.Builder
	var calls []writtenCall
	flush := func() {
		raw := string(p.buf)
		found := parseWritten(raw)
		for _, c := range found {
			if c.name != "ToolSearch" && c.name != "DeferExecuteTool" && tools.find(c.name, false) == nil {
				found = nil
				break
			}
		}
		if len(found) > 0 {
			calls = append(calls, found...)
		} else {
			sent.WriteString(raw)
		}
		p.buf = nil
		p.end = ""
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
		if p.json != nil {
			if err := readJSON(line, false); err != nil {
				return "", nil, err
			}
			p.plain = p.json == nil && !complete
			continue
		}
		if p.plain {
			sent.WriteString(line)
			p.plain = !complete
			continue
		}
		if !p.fenced && p.end == "" && (len(p.buf) == 0 || len(bytes.TrimSpace(p.buf)) == 0) && strings.HasPrefix(strings.TrimLeft(line, " \t"), "{") {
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
		if len(p.buf) == 0 && len(line) > 0 && !strings.ContainsAny(line[:1], " \t<0123456789TD`~") {
			sent.WriteString(line)
			p.plain = !complete
			continue
		}
		if len(p.buf)+len(line) > streamwatch.DefaultMaxLineBytes {
			return "", nil, streamwatch.ErrSSEEventTooLarge
		}
		p.buf = append(p.buf, line...)
		if p.end == "" {
			possible := p.candidate(string(p.buf[:min(len(p.buf), 96)]))
			if p.end == "" && (!possible || complete || len(p.buf) >= 96) {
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
	if final && len(p.buf) > 0 {
		flush()
	}
	if final && p.json != nil {
		if err := readJSON("", true); err != nil {
			return "", nil, err
		}
	}
	return sent.String(), calls, nil
}

func (tools taskTools) ownsCall(name, key string, args map[string]any) bool {
	fn := tools.find(name, false)
	if fn == nil {
		return false
	}
	props := asBillingMap(asBillingMap(fn["parameters"])["properties"])
	return args[key] == nil || props[key] != nil
}

func (tools taskTools) unwrapCall(name string, args map[string]any) (string, map[string]any) {
	if name == "DeferExecuteTool" && !tools.ownsCall(name, "toolName", args) {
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
