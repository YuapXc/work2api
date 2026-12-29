package protocol

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestGuardBoundsOpenCallsAndLargeFragments(t *testing.T) {
	var g ToolArgumentGuard
	for i := range 150 {
		g.Calls(0, []any{map[string]any{"index": i, "id": strconv.Itoa(i)}})
		if len(g.calls) > 64 {
			t.Fatal("unbounded guard")
		}
	}
	chunk := strings.Repeat("ok", 32768)
	for i := range 4 {
		if g.Add("new", chunk, true) != (i == 3) {
			t.Fatal("large repeated fragment", i)
		}
	}
	if len(g.calls["new"].recent) > 256 {
		t.Fatal("kept large fragment")
	}
	g.Calls(0, []any{map[string]any{"index": 0, "id": "a", "function": map[string]any{"arguments": strings.Repeat(" ", 32767)}}})
	if g.Calls(0, []any{map[string]any{"index": 0, "id": "b", "function": map[string]any{"arguments": " "}}}) {
		t.Fatal("new ID continued old call")
	}
}

func TestTextToolRawControls(t *testing.T) {
	raw := `{"tool_calls":[{"name":"write","arguments":{"body":"a\"b` + "\r\n\t" + `c","n":9007199254740993}},{"function":{"name":"two","arguments":"{\"body\":\"d\ne\"}"}}]}`
	for _, width := range []int{1, 7, len(raw)} {
		var p TextToolParser
		var calls []any
		for i := 0; i < len(raw); i += width {
			parts, err := p.Feed(raw[i:min(i+width, len(raw))], i+width >= len(raw))
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range parts {
				calls = append(calls, part.Calls...)
			}
		}
		if len(calls) != 2 || !p.Seen {
			t.Fatal(width, calls)
		}
		for i, want := range []string{"a\"b\r\n\tc", "d\ne"} {
			args := calls[i].(map[string]any)["function"].(map[string]any)["arguments"].(string)
			var v struct {
				Body string
				N    int64
			}
			if json.Unmarshal([]byte(args), &v) != nil || v.Body != want || i == 0 && v.N != 9007199254740993 {
				t.Fatal(args)
			}
		}
	}
	var p TextToolParser
	example := "```json\n" + raw + "\n```"
	parts, err := p.Feed(example, true)
	if err != nil || len(parts) != 1 || parts[0].Text != example || p.Seen {
		t.Fatal(parts, err)
	}
	for _, input := range []string{raw[:len(raw)-1], strings.Replace(raw, "9007199254740993", "bad", 1), strings.Replace(raw, "\t", "\x01", 1), `{"tool_calls":[{"name":"x","arguments":"{} {}"}]}`} {
		var p TextToolParser
		if _, err := p.Feed(input, true); err == nil || p.Seen {
			t.Fatal("invalid tool restored", input)
		}
	}
}
