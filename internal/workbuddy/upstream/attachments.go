package upstream

import (
	"maps"
	"work2api/internal/core/protocol"
	"work2api/internal/jsonutil"
)

func normalizeChatParts(body map[string]any) map[string]any {
	messages, _ := body["messages"].([]any)
	var result []any
	for i, raw := range messages {
		msg, _ := raw.(map[string]any)
		parts, _ := msg["content"].([]any)
		var fixed []any
		for j, v := range parts {
			p, _ := v.(map[string]any)
			if p["type"] == "text" || p["type"] == "image_url" {
				continue
			}
			if fixed == nil {
				fixed = append([]any(nil), parts...)
			}
			fixed[j] = normalizeChatPart(v, p)
		}
		if fixed != nil {
			if result == nil {
				result = append([]any(nil), messages...)
			}
			m := maps.Clone(msg)
			m["content"] = fixed
			result[i] = m
		}
	}
	if result == nil {
		return body
	}
	out := maps.Clone(body)
	out["messages"] = result
	return out
}

func normalizeChatPart(v any, p map[string]any) map[string]any {
	kind := jsonutil.StringAt(p, "type")
	text, _ := v.(string)
	switch kind {
	case "input_text", "output_text":
		text = jsonutil.StringAt(p, "text")
	case "input_image":
		image := jsonutil.FirstString(jsonutil.StringAt(p, "image_url", "url"), jsonutil.StringAt(p, "image_url"), jsonutil.StringAt(p, "url"))
		if image != "" {
			obj := map[string]any{"url": image}
			if detail := jsonutil.FirstString(jsonutil.StringAt(p, "image_url", "detail"), jsonutil.StringAt(p, "detail")); detail != "" {
				obj["detail"] = detail
			}
			return map[string]any{"type": "image_url", "image_url": obj}
		}
		text = "[attachment: image, not read]"
	case "file", "input_file", "document":
		text = protocol.AttachmentText(p)
	case "input_audio", "audio":
		text = "[attachment: audio, not read]"
	default:
		if text == "" {
			text = "[unsupported content: " + jsonutil.FirstString(kind, "unknown") + "]"
		}
	}
	return map[string]any{"type": "text", "text": text}
}
