package protocol

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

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
	raw := ": wait\r\n\r\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"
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
