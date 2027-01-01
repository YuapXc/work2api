package app

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"work2api/internal/jsonutil"
)

// Compatibility estimate only. Follow buddy-proxy's 2,000-token budget
// and minimum payload size, without decoding user data or fetching URLs.
const mediaEstimateBytes = 2000 * 4

func mediaBase64(s string) bool {
	if len(s) < 256 {
		return false
	}
	n, pad := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r' || c == '\n':
			continue
		case c == '=' && pad < 2:
			pad++
		case pad != 0:
			return false
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/', c == '-', c == '_':
		default:
			return false
		}
		n++
	}
	return n >= 256 && (n%4 == 0 || pad == 0 && n%4 != 1)
}

func mediaURI(s string) bool {
	if len(s) < 256 || !strings.HasPrefix(s, "data:") {
		return false
	}
	header, data, found := strings.Cut(s[5:], ",")
	if !found || !strings.HasSuffix(header, ";base64") {
		return false
	}
	mime, _, _ := strings.Cut(header, ";")
	kind, subtype, ok := strings.Cut(mime, "/")
	return ok && subtype != "" && !strings.ContainsAny(header, " \r\n\t") &&
		(kind == "image" || kind == "audio" || kind == "video" || mime == "application/pdf") && mediaBase64(data)
}

func mediaBlock(m map[string]any) bool {
	switch m["type"] {
	case "image", "document", "audio":
		src := jsonutil.MapAt(m, "source")
		return src["type"] == "base64" && mediaBase64(jsonutil.StringAt(src, "data"))
	case "input_image", "image_url":
		return mediaURI(jsonutil.StringAt(m, "image_url")) || mediaURI(jsonutil.StringAt(m, "image_url", "url"))
	case "input_audio":
		return mediaBase64(jsonutil.StringAt(m, "input_audio", "data"))
	}
	return false
}

// Replace only identified media in a private copy. The normal JSON estimate
// still includes keys, punctuation and escapes, without encoding large blobs.
func estimateJSONBytes(v any) int {
	small, media := omitMedia(v)
	b, _ := json.Marshal(small)
	return len(b) + media
}

func omitMedia(v any) (any, int) {
	total := 0
	switch x := v.(type) {
	case string:
		if mediaURI(x) {
			return "", mediaEstimateBytes
		}
	case map[string]any:
		if mediaBlock(x) {
			// Keep sibling fields in the estimate, even when an attachment
			// shares an object with ordinary text or other tool arguments.
			key := "source"
			switch x["type"] {
			case "input_audio":
				key = "input_audio"
			case "input_image", "image_url":
				key = "image_url"
			}
			x = maps.Clone(x)
			delete(x, key)
			total = mediaEstimateBytes
		}
		for key, item := range x {
			if small, n := omitMedia(item); n > 0 {
				if total == 0 {
					x = maps.Clone(x)
				}
				x[key] = small
				total += n
			}
		}
		return x, total
	case []any:
		for i, item := range x {
			if small, n := omitMedia(item); n > 0 {
				if total == 0 {
					x = slices.Clone(x)
				}
				x[i] = small
				total += n
			}
		}
		return x, total
	}
	return v, 0
}
