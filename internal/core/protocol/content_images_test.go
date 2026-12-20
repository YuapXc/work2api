package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResponsesImageURLObjectPreservesDetailAcrossBridge(t *testing.T) {
	input := map[string]any{
		"model": "test",
		"input": []any{map[string]any{
			"role": "user",
			"content": []any{map[string]any{
				"type":      "input_image",
				"detail":    "high",
				"image_url": map[string]any{"url": "https://example.test/image.png", "detail": "low"},
			}},
		}},
	}
	chat, err := ConvertRequest(Responses, Chat, input)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(chat)
	if !strings.Contains(string(raw), `"url":"https://example.test/image.png"`) || !strings.Contains(string(raw), `"detail":"high"`) {
		t.Fatalf("Responses to Chat lost image detail: %s", raw)
	}

	responses, err := ConvertRequest(Chat, Responses, chat)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(responses)
	if !strings.Contains(string(raw), `"detail":"high"`) {
		t.Fatalf("Chat to Responses lost image detail: %s", raw)
	}
}

func TestToolImageAcceptsURLObjectWithoutFileReference(t *testing.T) {
	content := []any{map[string]any{
		"type":      "input_image",
		"image_url": map[string]any{"url": "https://example.test/image.png"},
	}}
	if _, err := decodeToolImages(Responses, content); err != nil {
		t.Fatal(err)
	}
	content[0].(map[string]any)["file_id"] = "file-reference"
	if _, err := decodeToolImages(Responses, content); err == nil {
		t.Fatal("image URL with a file reference was accepted")
	}
}
