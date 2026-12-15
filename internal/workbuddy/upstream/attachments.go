package upstream

import (
	"encoding/base64"
	"io"
	"maps"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"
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
		text = attachmentText(p)
	case "input_audio", "audio":
		text = "[attachment: audio, not read]"
	default:
		if text == "" {
			text = "[unsupported content: " + jsonutil.FirstString(kind, "unknown") + "]"
		}
	}
	return map[string]any{"type": "text", "text": text}
}

func textAttachment(mime, name string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if strings.HasPrefix(mime, "text/") || strings.HasSuffix(mime, "+json") || strings.HasSuffix(mime, "+xml") {
		return true
	}
	switch mime {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml", "application/toml", "application/javascript", "application/x-javascript", "application/typescript", "application/x-sh", "application/x-shellscript", "application/sql", "application/graphql", "application/csv", "application/x-ndjson", "application/jsonl":
		return true
	case "", "application/octet-stream":
	default:
		return false
	}
	name = strings.ToLower(path.Base(name))
	switch name {
	case "makefile", "dockerfile", "readme", "license":
		return true
	}
	switch path.Ext(name) {
	case ".txt", ".md", ".markdown", ".json", ".jsonl", ".ndjson", ".yaml", ".yml", ".toml", ".xml", ".html", ".htm", ".css", ".scss", ".less", ".csv", ".tsv",
		".ini", ".cfg", ".conf", ".env", ".log", ".sql", ".sh", ".bash", ".zsh", ".fish", ".ps1", ".bat", ".cmd", ".py", ".js", ".mjs", ".cjs", ".ts",
		".mts", ".cts", ".tsx", ".jsx", ".go", ".rs", ".java", ".kt", ".kts", ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".cs", ".rb", ".php", ".swift",
		".scala", ".lua", ".r", ".pl", ".ex", ".exs", ".erl", ".hs", ".ml", ".clj", ".dart", ".zig", ".nim", ".vue", ".svelte", ".proto", ".graphql", ".gql",
		".tf", ".hcl", ".diff", ".patch", ".gitignore", ".dockerfile", ".makefile":
		return true
	}
	return false
}

func attachmentText(p map[string]any) string {
	const limit = 64 << 10
	f, _ := p["file"].(map[string]any)
	if f == nil {
		f = p
	}
	src, _ := p["source"].(map[string]any)
	name := jsonutil.FirstString(jsonutil.StringAt(f, "filename"), jsonutil.StringAt(f, "name"), jsonutil.StringAt(p, "filename"), jsonutil.StringAt(p, "title"), "file")
	mime := jsonutil.FirstString(jsonutil.StringAt(src, "media_type"), jsonutil.StringAt(f, "mime_type"), jsonutil.StringAt(f, "media_type"))
	data := jsonutil.FirstString(jsonutil.StringAt(f, "file_data"), jsonutil.StringAt(f, "data"), jsonutil.StringAt(src, "data"))
	unread := "[attachment: " + name + ", not read]"
	if data == "" {
		return unread
	}
	plain := src["type"] == "text"
	if plain {
		data = jsonutil.StringAt(src, "data")
	}
	if !plain && strings.HasPrefix(data, "data:") {
		header, body, ok := strings.Cut(data[5:], ",")
		if !ok {
			return unread
		}
		mime, _, _ = strings.Cut(header, ";")
		data = body
		if !strings.HasSuffix(strings.ToLower(header), ";base64") {
			if len(data) > 3*(limit+1) {
				end := 3 * (limit + 1)
				if data[end-1] == '%' {
					end--
				} else if data[end-2] == '%' {
					end -= 2
				}
				data = data[:end]
			}
			decoded, err := url.PathUnescape(data)
			if err != nil {
				return unread
			}
			data = decoded
			plain = true
		}
	}
	if src["type"] != "text" && !textAttachment(mime, name) {
		return unread
	}
	if !plain {
		encoding := base64.StdEncoding
		if !strings.HasSuffix(data, "=") {
			encoding = base64.RawStdEncoding
		}
		decoded, err := io.ReadAll(io.LimitReader(base64.NewDecoder(encoding, strings.NewReader(data)), limit+1))
		if err != nil {
			return unread
		}
		data = string(decoded)
	}
	suffix := ""
	if len(data) > limit {
		end := limit
		for end > limit-3 && !utf8.RuneStart(data[end]) {
			end--
		}
		data = data[:end]
		suffix = "\n...[truncated]"
	}
	if !utf8.ValidString(data) || strings.ContainsRune(data, 0) {
		return unread
	}
	return "[file: " + name + "]\n" + data + suffix
}
