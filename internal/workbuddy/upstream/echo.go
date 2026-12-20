package upstream

import (
	"strings"
	"unicode"
)

const (
	deepSeekEchoMin = 16
	deepSeekEchoMax = 64 * 1024
)

type deepSeekEchoCleaner struct {
	reasoning strings.Builder
	reasonLen int
	target    string
	buffer    strings.Builder
	state     uint8
	capped    bool
	stripped  int
}

func newDeepSeekEchoCleaner(model string) *deepSeekEchoCleaner {
	if !strings.Contains(strings.ToLower(model), "deepseek") {
		return nil
	}
	return &deepSeekEchoCleaner{}
}

func (c *deepSeekEchoCleaner) addReasoning(text string) {
	if c == nil || c.state != 0 || c.capped || text == "" {
		return
	}
	n := textUnits(text)
	if c.reasonLen+n > deepSeekEchoMax {
		c.capped = true
		c.reasoning.Reset()
		c.reasonLen = 0
		return
	}
	c.reasoning.WriteString(text)
	c.reasonLen += n
}

func (c *deepSeekEchoCleaner) cleanContent(text string) string {
	if c == nil || text == "" {
		return text
	}
	if c.state == 2 {
		return text
	}
	if c.state == 0 {
		c.target = strings.TrimSpace(c.reasoning.String())
		c.reasoning.Reset()
		if c.capped || textUnits(c.target) < deepSeekEchoMin {
			c.state = 2
			return text
		}
		c.state = 1
	}
	c.buffer.WriteString(text)
	for {
		buffer := c.buffer.String()
		rest := strings.TrimLeftFunc(buffer, unicode.IsSpace)
		if rest == "" {
			return ""
		}
		if strings.HasPrefix(rest, c.target) {
			c.stripped++
			c.buffer.Reset()
			c.buffer.WriteString(rest[len(c.target):])
			continue
		}
		if strings.HasPrefix(c.target, rest) {
			return ""
		}
		c.state = 2
		out := buffer
		if c.stripped > 0 {
			out = rest
		}
		c.buffer.Reset()
		return out
	}
}

func (c *deepSeekEchoCleaner) end() string {
	if c == nil || c.state != 1 {
		return ""
	}
	c.state = 2
	out := c.buffer.String()
	if c.stripped > 0 {
		out = strings.TrimLeftFunc(out, unicode.IsSpace)
	}
	c.buffer.Reset()
	return out
}

func (c *deepSeekEchoCleaner) rewriteChunk(chunk map[string]any) bool {
	if c == nil {
		return false
	}
	changed := false
	choices, _ := chunk["choices"].([]any)
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		if choice == nil {
			continue
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			delta, _ = choice["message"].(map[string]any)
		}
		if delta != nil {
			if reasoning, ok := delta["reasoning_content"].(string); ok {
				c.addReasoning(reasoning)
			} else if reasoning, ok := delta["reasoning"].(string); ok {
				c.addReasoning(reasoning)
			}
			if content, ok := delta["content"].(string); ok {
				cleaned := c.cleanContent(content)
				if cleaned != content {
					delta["content"] = cleaned
					changed = true
				}
			}
		}
		finish, _ := choice["finish_reason"].(string)
		if finish != "" || hasToolCalls(delta) {
			if left := c.end(); left != "" {
				if delta == nil {
					delta = map[string]any{}
					choice["delta"] = delta
				}
				content, _ := delta["content"].(string)
				delta["content"] = content + left
				changed = true
			}
		}
	}
	return changed
}

func hasToolCalls(delta map[string]any) bool {
	if delta == nil {
		return false
	}
	switch calls := delta["tool_calls"].(type) {
	case []any:
		return len(calls) > 0
	case map[string]any:
		return len(calls) > 0
	default:
		return false
	}
}

func textUnits(text string) int {
	n := 0
	for _, r := range text {
		if r > 0xffff {
			n += 2
		} else {
			n++
		}
	}
	return n
}
