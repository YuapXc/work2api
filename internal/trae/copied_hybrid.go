package trae

import (
	"bytes"
	"regexp"
	"work2api/internal/jsonutil"
)

// A result without a preceding call can still be followed by the real
// answer. Only a new user turn proves the rest is a fabricated conversation.
func (p *writtenTools) userLine(line string) bool {
	const marker = "User:"
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\n' {
			p.userPos = 0
			continue
		}
		if p.userPos < 0 || p.userPos == 0 && (c == ' ' || c == '\t') {
			continue
		}
		if c != marker[p.userPos] {
			p.userPos = -1
			continue
		}
		p.userPos++
		if p.userPos == len(marker) {
			return true
		}
	}
	return false
}

var hybridHeader = regexp.MustCompile(`^\[Assistant called tool ([^\s">]+)"?>`)
var parameterOpen = regexp.MustCompile(`^<(?:antml:)?parameter\s+name="([^"]+)"(?:\s+string="(?:true|false)")?\s*>`)

type hybridCall struct {
	props, args map[string]any
	key         string
	value       int
	started     bool
}

// Shell text often contains unescaped '&', '<', and even '</invoke>'.
// Search only for the current parameter's closing tag while inside a value.
func (h *hybridCall) scan(buf []byte, pos *int) (done, prose bool) {
	for *pos < len(buf) {
		if h.key != "" {
			i := bytes.IndexByte(buf[*pos:], '<')
			if i < 0 {
				*pos = len(buf)
				return false, false
			}
			*pos += i
			tail := buf[*pos:]
			end := []byte("</parameter>")
			if bytes.HasPrefix(tail, []byte("</a")) {
				end = []byte("</antml:parameter>")
			}
			if bytes.HasPrefix(end, tail) && len(tail) < len(end) {
				return false, false
			}
			if !bytes.HasPrefix(tail, end) {
				(*pos)++
				continue
			}
			if prop, ok := h.props[h.key]; ok {
				raw := buf[h.value:*pos]
				var v any
				if text(asBillingMap(prop)["type"]) == "string" || jsonutil.UnmarshalPayload(raw, &v) != nil {
					v = string(raw)
				}
				h.args[h.key] = v
			}
			h.key = ""
			*pos += len(end)
			continue
		}
		tail := bytes.TrimLeft(buf[*pos:], " \t\r\n")
		*pos = len(buf) - len(tail)
		if len(tail) == 0 {
			return false, false
		}
		for _, close := range []string{"</invoke>", "</antml:invoke>"} {
			if bytes.HasPrefix(tail, []byte(close)) {
				*pos += len(close)
				return true, false
			}
			if bytes.HasPrefix([]byte(close), tail) {
				return false, false
			}
		}
		if len(tail) < copiedHeaderLimit && tail[0] == '<' && !bytes.ContainsRune(tail, '>') {
			return false, false
		}
		m := parameterOpen.FindSubmatchIndex(tail[:min(len(tail), copiedHeaderLimit)])
		if m == nil {
			return false, true
		}
		h.started = true
		h.key = string(tail[m[2]:m[3]])
		*pos += m[1]
		h.value = *pos
	}
	return false, false
}
