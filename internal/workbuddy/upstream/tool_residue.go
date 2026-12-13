package upstream

import (
	"strings"
	"unicode"
)

// A possible closing tag can span many deltas. Only complete lines of tags are discarded.
type toolResidue struct {
	line, prefix                                           strings.Builder
	stage                                                  int
	passing, tag, dropped, visible, called, refused, ended bool
}

func (s *toolResidue) accept(r rune) bool {
	space := unicode.IsSpace(r) || r == '\ufeff'
	bar := r == '|' || r == '｜'
	name := r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
	switch s.stage {
	case 0, 1, 2:
		if space {
			return true
		}
		if s.stage == 0 && r == '<' || s.stage == 1 && r == '/' || s.stage == 2 && bar {
			s.stage++
			return true
		}
	case 3, 4, 5, 6:
		if s.stage == 3 && (space || bar) {
			return true
		}
		if r == rune("DSML"[s.stage-3]) {
			s.stage++
			return true
		}
	case 7:
		if space || bar {
			return true
		}
		if name {
			s.stage++
			return true
		}
	case 8, 9:
		if name && s.stage == 8 {
			return true
		}
		if space {
			s.stage = 9
			return true
		}
		if r == '>' {
			s.stage, s.tag = 0, true
			return true
		}
	}
	return false
}

func (s *toolResidue) text(text string, end bool) string {
	if s.passing && !strings.Contains(text, "\n") {
		return text
	}
	var out strings.Builder
	for text != "" || end && s.line.Len() != 0 {
		part, after, newline := strings.Cut(text, "\n")
		text = after
		if !s.passing {
			for _, r := range part {
				if !s.accept(r) {
					s.passing = true
					out.WriteString(s.line.String())
					s.line.Reset()
					break
				}
			}
		}
		if s.passing {
			out.WriteString(part)
		} else {
			s.line.WriteString(part)
		}
		if !newline && !end {
			break
		}
		if !s.passing && s.tag && s.stage == 0 {
			s.dropped = true
		} else {
			out.WriteString(s.line.String())
			if newline {
				out.WriteByte('\n')
			}
		}
		s.line.Reset()
		s.stage, s.tag, s.passing = 0, false, false
	}
	if s.visible {
		return out.String()
	}
	s.visible = strings.TrimSpace(out.String()) != ""
	if !s.visible && !end {
		s.prefix.WriteString(out.String())
		return ""
	}
	result := s.prefix.String() + out.String()
	s.prefix.Reset()
	return result
}

func (s *toolResidue) filter(chunk map[string]any, whole bool) (changed, skip bool, err error) {
	choices, _ := chunk["choices"].([]any)
	if s == nil || s.ended || len(choices) != 1 || chunk["error"] != nil || !codeOK(chunk["code"]) || !codeOK(chunk["errCode"]) || !codeOK(chunk["error_code"]) {
		return
	}
	c, _ := choices[0].(map[string]any)
	d, _ := c["delta"].(map[string]any)
	if d == nil {
		return
	}
	s.called = s.called || !empty(d["tool_calls"]) || !empty(d["function_call"])
	s.refused = s.refused || !empty(d["refusal"])
	finish, _ := c["finish_reason"].(string)
	s.ended = whole || finish != ""
	text, _ := d["content"].(string)
	if text == "" && !s.ended {
		return
	}
	if s.line.Len()+s.prefix.Len()+len(text) > 8<<20 && !whole {
		return false, false, invalidStream("上游待确认的工具标记过大")
	}
	said := s.text(text, s.ended)
	if s.ended && s.dropped && !s.visible && !s.called && !s.refused && finish != "content_filter" {
		return false, false, cutToolCall()
	}
	if said == text {
		return
	}
	d["content"] = said
	if said == "" && !s.ended && empty(chunk["usage"]) && empty(c["logprobs"]) && !HasOutput(chunk) {
		return true, true, nil
	}
	return true, false, nil
}

func cutToolCall() *UpstreamError {
	err := invalidStream("上游工具调用被截断，仅返回了工具结束标签")
	err.ToolCallCut, err.HTTPStatus = true, 200
	return err
}
