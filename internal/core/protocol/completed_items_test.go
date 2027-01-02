package protocol

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompletedItemsForward(t *testing.T) {
	const items = "data: " + `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"}}` + "\n\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","content":[{"type":"output_text","text":"ok"}]}}` + "\n\n"
	for _, out := range []string{"[]", "null", `[{"type":"message","id":"original"}]`} {
		w := httptest.NewRecorder()
		last := `{"type":"response.completed","response":{"status":"completed","output":` + out + `,"usage":{"input_tokens":9,"output_tokens":2}}}`
		s := items + "event: response.completed\ndata: " + last + "\n\n"
		_, known, err := ForwardStream(t.Context(), w, strings.NewReader(s), Responses, "test")
		if err != nil || !known {
			t.Fatal(err, known)
		}
		if out != "[]" {
			if w.Body.String() != s {
				t.Fatal(w.Body.String())
			}
			continue
		}
		_, tail, ok := strings.Cut(w.Body.String(), "event: response.completed\ndata: ")
		var event struct {
			Response struct{ Output []map[string]any }
		}
		if !ok || json.Unmarshal([]byte(tail), &event) != nil || len(event.Response.Output) != 2 || event.Response.Output[0]["type"] != "message" || event.Response.Output[1]["call_id"] != "a" {
			t.Fatal(tail)
		}
	}
	for _, bad := range []any{-1.0, 1.0, 0.5, nil} {
		var c completedItems
		c.fill("response.output_item.done", map[string]any{"output_index": bad, "item": map[string]any{"type": "message"}}, 128)
		if c.fill("response.completed", map[string]any{"response": map[string]any{"output": []any{}}}, 128) != nil {
			t.Fatal(bad)
		}
	}
}

func TestCompletedItemsBoundAndTerminal(t *testing.T) {
	item := map[string]any{"output_index": float64(0), "item": map[string]any{"type": "message", "id": "m"}}
	event := map[string]any{"response": map[string]any{"output": []any{}}}
	var c completedItems
	c.fill("response.output_item.done", item, 2<<20+1)
	if c.fill("response.completed", event, 128) != nil || c.items != nil {
		t.Fatal("oversize items retained")
	}
	c = completedItems{}
	c.fill("response.output_item.done", item, 100)
	c.fill("response.output_item.done", item, 100)
	if c.fill("response.incomplete", event, 128) != nil || c.fill("response.failed", event, 128) != nil || len(c.items) != 1 {
		t.Fatal("non-success or duplicate")
	}
}
