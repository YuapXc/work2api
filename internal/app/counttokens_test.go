package app

import (
	"strings"
	"testing"
)

func TestCountTokensCJKBaselineAndMissingFields(t *testing.T) {
	text := strings.Repeat("中", 100)
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": text}}}
	baseline := len(text)/4 + 8
	if got := estimateInputTokens(body); got != baseline {
		t.Fatalf("CJK regression: %d != %d", got, baseline)
	}
	body["system"] = strings.Repeat("s", 40)
	if got := estimateInputTokens(body); got != baseline+10 {
		t.Fatalf("system omitted: %d", got)
	}
	body["tools"] = []any{map[string]any{"name": "lookup", "input_schema": map[string]any{"type": "object", "description": strings.Repeat("d", 40)}}}
	withTools := estimateInputTokens(body)
	if withTools <= baseline+10 {
		t.Fatal("tool schema omitted")
	}
	body["messages"] = []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "content": []any{map[string]any{"type": "text", "text": text}}}}}}
	if got := estimateInputTokens(body); got != withTools {
		t.Fatalf("nested tool result changed text count: %d != %d", got, withTools)
	}
	image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": strings.Repeat("a", 10000)}}
	if estimateContentBytes(image) != mediaEstimateBytes {
		t.Fatal("image base64 must use the fixed media estimate")
	}
}

func TestMediaTokenBudget(t *testing.T) {
	data := strings.Repeat("A", 1<<20)
	uri := "data:image/png;base64," + data
	for _, block := range []any{
		map[string]any{"type": "input_image", "image_url": uri},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": uri}},
		map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": data}},
		map[string]any{"type": "document", "source": map[string]any{"type": "base64", "data": data[:256] + "\r\n" + data[256:]}},
		map[string]any{"type": "tool_result", "content": uri},
	} {
		if got := estimateContentBytes(block); got != mediaEstimateBytes {
			t.Fatal(got)
		}
	}
	args := map[string]any{"attachments": []any{uri, uri}}
	if n := estimateContentBytes(map[string]any{"type": "tool_use", "input": args}); n != 2*mediaEstimateBytes+len(`{"attachments":["",""]}`) || args["attachments"].([]any)[0] != uri {
		t.Fatal(n)
	}
	for _, s := range []string{"data:image/png;base64,abc", uri + " invalid", data, "data:text/plain;base64," + data, "example: " + uri, uri + "=AA=", "data:,a"} {
		if estimateContentBytes(s) != len(s) {
			t.Fatal("ordinary text miscounted")
		}
	}
}
