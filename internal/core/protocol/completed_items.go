package protocol

import (
	"encoding/json"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
)

// Keep only finished items, never the stream of deltas. If the set cannot
// be reconstructed in full, pass the original terminal event through.
type completedItems struct {
	items    []any
	size     int
	disabled bool
}

func (c *completedItems) fill(kind string, event map[string]any, frameBytes int) []byte {
	if c.disabled {
		return nil
	}
	switch kind {
	case "response.output_item.done":
		index, ok := event["output_index"].(float64)
		item := jsonutil.MapAt(event, "item")
		// Bound by wire bytes and item count. Keep the already-parsed value
		// so a normal terminal reply never pays for a second encoding.
		c.size += frameBytes
		if ok && index >= 0 && index < 1024 && float64(int(index)) == index && len(item) > 0 && c.size <= 2<<20 {
			i := int(index)
			if i >= len(c.items) {
				c.items = append(c.items, make([]any, i+1-len(c.items))...)
			}
			c.items[i] = item
			return nil
		}
		c.disabled = true
		c.items = nil
	case "response.completed":
		resp := jsonutil.MapAt(event, "response")
		output, ok := resp["output"].([]any)
		if !ok || len(output) != 0 || len(c.items) == 0 || resp["error"] != nil || resp["status"] != nil && resp["status"] != "completed" {
			return nil
		}
		for i := range c.items {
			if c.items[i] == nil {
				return nil
			}
		}
		resp["output"] = c.items
		raw, err := json.Marshal(event)
		resp["output"] = output
		if err == nil && len(raw) < streamwatch.DefaultMaxLineBytes {
			return raw
		}
	}
	return nil
}
