package toolschema

import (
	"encoding/json"
	"strings"
)

// RefRepair is learned per Qoder account and physical model after a schema rejection.
type RefRepair uint8

const (
	refNames RefRepair = 1 << iota
	refPointers
)

func (m RefRepair) Apply(tools any) any {
	if m&refNames != 0 {
		tools = mapTools(tools, func(s any) any { return mapSchema(s, true) })
	}
	if m&refPointers != 0 {
		room := requestRefRoom
		tools = mapTools(tools, room.inline)
	}
	return tools
}

func (m RefRepair) Next(tools any) (any, RefRepair) {
	for _, step := range []RefRepair{refNames, refPointers} {
		if m&step != 0 {
			continue
		}
		next := step.Apply(tools)
		if reflectSlice(next) != reflectSlice(tools) {
			return next, m | step
		}
	}
	return tools, m
}

func describeRefProperty(s map[string]any) map[string]any {
	props, _ := s["properties"].(map[string]any)
	schema, exists := props["$ref"]
	if !exists {
		return s
	}
	if _, ok := schemaSizeBound(schema, 64<<10); !ok {
		return s
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return s
	}
	out := copyMap(s)
	rest := copyMap(props)
	delete(rest, "$ref")
	out["properties"] = rest
	verb := "May"
	if required, ok := s["required"].([]any); ok {
		var keep []any
		for _, key := range required {
			if key == "$ref" {
				verb = "Must"
			} else {
				keep = append(keep, key)
			}
		}
		if len(keep) == 0 {
			delete(out, "required")
		} else {
			out["required"] = keep
		}
	}
	for _, key := range []string{"additionalProperties", "unevaluatedProperties"} {
		if out[key] == false {
			delete(out, key)
		}
	}
	desc, _ := s["description"].(string)
	out["description"] = strings.TrimSpace(desc + " " + verb + " have the key \"$ref\": " + string(raw))
	return out
}
