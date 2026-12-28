package runtime

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"work2api/internal/workbuddy/reasoning"
)

type ModelDefaults struct {
	Effort string `json:"effort,omitempty"`
	Window int    `json:"window,omitempty"`
}

type ModelOptions struct {
	ModelDefaults
	Efforts []string `json:"efforts,omitempty"`
	Windows []int    `json:"windows,omitempty"`
}

func (r *Runtime) defaultsFor(id string) ModelDefaults {
	r.defaultsMu.RLock()
	defer r.defaultsMu.RUnlock()
	return r.defaults[id]
}

func (r *Runtime) ModelOptions(entry map[string]any) ModelOptions {
	id, _ := entry["id"].(string)
	if id == "" || id == "auto" || entry["model_type"] != nil {
		return ModelOptions{}
	}
	opts := ModelOptions{ModelDefaults: r.defaultsFor(id)}
	levels := r.Catalog.RequestEfforts(id, "")
	if len(levels) == 0 && id == "space-bunny" {
		levels = reasoning.KnownEfforts[id]
	}
	for _, v := range []string{"low", "medium", "high", "xhigh", "max"} {
		if slices.Contains(levels, v) {
			opts.Efforts = append(opts.Efforts, v)
		}
	}
	if id == "space-bunny" || id == "kimi-k3.2-flash" {
		for _, v := range []int{300000, 600000, 1000000} {
			if v <= intOf(entry["context_length"]) {
				opts.Windows = append(opts.Windows, v)
			}
		}
	}
	return opts
}

func (r *Runtime) SaveModelDefaults(id string, value ModelDefaults, setEffort, setWindow bool) error {
	entry, _ := r.Catalog.CachedModel(id)
	if entry == nil {
		return fmt.Errorf("模型不在当前目录中")
	}
	opts := r.ModelOptions(entry)
	if value.Effort != "" && !slices.Contains(opts.Efforts, value.Effort) || value.Window != 0 && !slices.Contains(opts.Windows, value.Window) {
		return fmt.Errorf("模型不支持所选档位")
	}
	r.defaultsMu.Lock()
	defer r.defaultsMu.Unlock()
	if !setEffort {
		value.Effort = r.defaults[id].Effort
	}
	if !setWindow {
		value.Window = r.defaults[id].Window
	}
	next := maps.Clone(r.defaults)
	if next == nil {
		next = map[string]ModelDefaults{}
	}
	if value == (ModelDefaults{}) {
		delete(next, id)
	} else {
		next[id] = value
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err = r.db.SaveSettings(map[string]string{"workbuddy_model_defaults": string(data)}); err != nil {
		return err
	}
	r.defaults = next
	return nil
}

func explicitEffort(body map[string]any) bool {
	for _, k := range []string{"reasoning_effort", "reasoningEffort", "thinking", "enable_thinking", "strength", "thinking_level", "reasoning_level"} {
		if _, ok := body[k]; ok {
			return true
		}
	}
	for _, k := range []string{"reasoning", "output_config"} {
		if v, ok := body[k]; ok {
			m, object := v.(map[string]any)
			if _, present := m["effort"]; present || (!object && k == "reasoning") {
				return true
			}
		}
	}
	return false
}

func (r *Runtime) defaultEffort(body, original map[string]any) {
	id := strings.TrimPrefix(ToStr(body["model"]), "workbuddy/")
	effort := r.defaultsFor(id).Effort
	if effort == "" || explicitEffort(original) || explicitEffort(body) {
		return
	}
	entry, _ := r.Catalog.CachedModel(id)
	if slices.Contains(r.ModelOptions(entry).Efforts, effort) {
		body["reasoning_effort"] = effort
	}
}

func (r *Runtime) checkWindow(entry, body map[string]any) *apiError {
	id, _ := entry["id"].(string)
	window := r.defaultsFor(id).Window
	if window == 0 || !slices.Contains(r.ModelOptions(entry).Windows, window) {
		return nil
	}
	for _, k := range []string{"context_window", "context_length", "memory_profile_key", "is_max_mode"} {
		if _, ok := body[k]; ok {
			return nil
		}
	}
	chars := 0
	for _, k := range []string{"messages", "tools", "system", "prompt", "input", "instructions", "response_format", "tool_choice"} {
		if v := body[k]; v != nil {
			chars += contextChars(v)
		}
	}
	budget := window * 88 / 100
	if estimate := chars/3 + 1; estimate > budget {
		return errBody(400, fmt.Sprintf("请求估算约 %d tokens，超过模型的本地输入预算 %d tokens，请缩短上下文或调整模型设置", estimate, budget), "context_length_exceeded")
	}
	return nil
}

// Match the upstream JSON character estimate without copying the request.
func contextChars(v any) int {
	switch x := v.(type) {
	case []any:
		n := 2 + max(0, len(x)-1)*2
		for _, item := range x {
			n += contextChars(item)
		}
		return n
	case map[string]any:
		n := 2 + max(0, len(x)-1)*2
		for key, item := range x {
			n += contextChars(key) + 2 + contextChars(item)
		}
		return n
	case string:
		n := 2
		for _, ch := range x {
			n++
			switch ch {
			case '"', '\\', '\b', '\f', '\n', '\r', '\t':
				n++
			default:
				if ch < 32 {
					n += 5
				}
			}
		}
		return n
	default:
		b, _ := json.Marshal(v)
		return len(b)
	}
}
