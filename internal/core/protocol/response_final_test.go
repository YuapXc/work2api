package protocol

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAnthropicRefusalStop(t *testing.T) {
	const body = `{"type":"message","role":"assistant","content":[{"type":"text","text":"declined"}],"stop_reason":"refusal"}`
	const stream = `data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"declined"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"refusal"}}

data: {"type":"message_stop"}

`
	for _, to := range []Protocol{Chat, Responses} {
		raw, err := ConvertResponse(Anthropic, to, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		_, _, err = TranscodeStream(t.Context(), w, strings.NewReader(stream), Anthropic, to, "m")
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{string(raw), w.Body.String()} {
			if !strings.Contains(s, "declined") ||
				to == Chat && !strings.Contains(s, `"finish_reason":"content_filter"`) ||
				to == Responses && (!strings.Contains(s, `"status":"incomplete"`) || !strings.Contains(s, `"reason":"content_filter"`) || strings.Contains(s, "response.completed")) {
				t.Fatal(to, s)
			}
		}
	}
}

func TestResponsesTerminalTextOnce(t *testing.T) {
	for _, to := range []Protocol{Chat, Anthropic} {
		for _, kind := range []string{"item", "complete", "delta"} {
			item := `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"CHECK_BODY"}]}`
			lines := ""
			if kind == "item" {
				lines = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + item + "}\n\n"
				item = ""
			}
			if kind == "delta" {
				lines = "data: " + `{"type":"response.output_text.delta","delta":"CHECK_BODY","item_id":"msg_1","output_index":0,"content_index":0}` + "\n\n"
			}
			lines += "data: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + item + "]}}\n\n"
			w := httptest.NewRecorder()
			_, _, err := TranscodeStream(t.Context(), w, strings.NewReader(lines), Responses, to, "m")
			if err != nil || strings.Count(w.Body.String(), "CHECK_BODY") != 1 {
				t.Fatal(kind, to, w.Body.String(), err)
			}
		}
	}
}

func TestResponsesTerminalParts(t *testing.T) {
	raw := `data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"part-A"}

data: {"type":"response.output_text.done","output_index":0,"content_index":0,"text":"part-A"}

data: {"type":"response.refusal.done","output_index":0,"content_index":1,"refusal":"part-B"}

data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"part-A"},{"type":"refusal","refusal":"part-B"}]},{"type":"message","content":[{"type":"output_text","text":"part-C"}]}],"usage":{"input_tokens":10,"output_tokens":6}}}

`
	for _, to := range []Protocol{Chat, Anthropic} {
		w := httptest.NewRecorder()
		u, known, err := TranscodeStream(t.Context(), w, strings.NewReader(raw), Responses, to, "m")
		if err != nil || !known || u.Output != 6 {
			t.Fatal(to, err, u)
		}
		for _, part := range []string{"part-A", "part-B", "part-C"} {
			if strings.Count(w.Body.String(), part) != 1 {
				t.Fatal(to, w.Body.String())
			}
		}
	}
}

func TestCustomToolFragmentedBoundary(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/event-stream")
	writer := NewCustomToolWriter(w, map[string]bool{"tool": true}, 0)
	raw := ": wait\r\n\r\ndata: {\"type\":\"response.output_text.delta\",\ndata: \"delta\":\"OK\"}\n\r\n"
	for i := range raw {
		if _, err := writer.Write([]byte{raw[i]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Finish(); err != nil || strings.Count(w.Body.String(), "OK") != 1 || !strings.HasPrefix(w.Body.String(), ": wait") {
		t.Fatal(err, w.Body.String())
	}
}

func BenchmarkCustomToolFragmentedFrame(b *testing.B) {
	for _, n := range []int{1, 4, 8} {
		for _, step := range []int{32768, n << 20} {
			b.Run(fmt.Sprintf("%dMB_step%d", n, step), func(b *testing.B) {
				part := []byte(strings.Repeat("a", step))
				for b.Loop() {
					w := NewCustomToolWriter(httptest.NewRecorder(), map[string]bool{"x": true}, 0)
					w.Header().Set("Content-Type", "text/event-stream")
					for i := 0; i < (n << 20); i += step {
						if _, err := w.Write(part); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func TestResponsesRefusalSnapshots(t *testing.T) {
	const delta = `{"type":"response.refusal.delta","content_index":1,"delta":"not "}`
	const done = `{"type":"response.refusal.done","content_index":1,"refusal":"not allowed"}`
	const part = `{"type":"response.content_part.done","content_index":1,"part":{"type":"refusal","refusal":"not allowed"}}`
	const item = `{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"not allowed"}]}}`
	const final = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"not allowed"}]}],"usage":{"output_tokens":5,"input_tokens":2}}}`
	for _, tc := range [][]string{{part}, {strings.Replace(delta, "content_index", `output_index":2,"content_index`, 1)}, {delta, done, part, delta}, {delta, item}, {delta}, {done, item}, {delta, `{"type":"response.refusal.done","content_index":1,"refusal":"wrong"}`}} {
		p := bridgeStreamParser{protocol: Responses, translateResponseCalls: true}
		var text string
		for _, line := range append(tc, final) {
			evs, err := p.Parse("", line)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range evs {
				if e.Kind == "text" {
					text += e.Text
				}
			}
			if line == part && text != "not allowed" {
				t.Fatal("missing part")
			}
		}
		if text != "not allowed" {
			t.Fatal(tc, text)
		}
	}
}
