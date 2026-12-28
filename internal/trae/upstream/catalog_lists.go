package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"work2api/internal/taskguard"
	"work2api/internal/trae/auth"
)

var modelFunctions = []string{"chat_v3", "solo_work_lite", "solo_agent", "solo_agent_lite", "solo_coder", "builder_v3", "builder"}

type modelConfigGroup struct {
	Function string        `json:"function"`
	Configs  []modelConfig `json:"config_info_list"`
	Desktop  bool          `json:"-"`
}

func modelListBody(function string) map[string]any {
	return map[string]any{"function": function, "config_names": nil, "need_prompt": false,
		"current_config_info": nil, "poly_prompt": true, "mode_type": nil, "agent_type": nil}
}

func (c *Client) readModelConfig(a *auth.Auth, endpoint string, body map[string]any, limit int64, desktop bool) ([]byte, error) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.agentBaseFor(false)+endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	SOLOHeaders(req, a, false)
	if desktop {
		desktopVersionHeaders(req)
	}
	data, err := c.readJSONLimit(req, limit)
	if err == nil {
		switch code := BusinessCode(data); code {
		case 401, 1001:
			return nil, &Error{Kind: ErrSessionDead, Status: 401, BizCode: int32(code), Msg: "Trae catalog authorization rejected"}
		}
	}
	return data, err
}

func decodeModelConfigList(data []byte) ([]modelConfig, error) {
	var doc struct {
		Configs *[]modelConfig `json:"config_info_list"`
		Data    struct {
			Configs *[]modelConfig `json:"config_info_list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	if doc.Configs == nil {
		doc.Configs = doc.Data.Configs
	}
	if doc.Configs == nil {
		return nil, errors.New("models api response missing catalog")
	}
	return *doc.Configs, nil
}

func (c *Client) batchModelGroups(a *auth.Auth, desktop bool) ([]modelConfigGroup, error) {
	raw, err := c.readModelConfig(a, "/api/ide/v1/batch_get_detail_param", map[string]any{
		"functions": modelFunctions, "agent_type": "", "current_config_info": map[string]any{"config_name": "", "is_custom_model": false},
		"mode_type": 0, "access_type": 0, "ab_force_vids": "", "ab_autotest_advanced_mode": 0, "show_custom_model": true,
	}, 8<<20, desktop)
	if err != nil {
		return nil, err
	}
	var batch struct {
		Groups []modelConfigGroup `json:"function_configs"`
		Data   struct {
			Groups []modelConfigGroup `json:"function_configs"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &batch) == nil {
		if batch.Groups == nil {
			batch.Groups = batch.Data.Groups
		}
		groups := make([]modelConfigGroup, len(modelFunctions))
		for i, fn := range modelFunctions {
			groups[i].Function = fn
			groups[i].Desktop = desktop
			for _, group := range batch.Groups {
				if group.Function == fn {
					groups[i].Configs = append(groups[i].Configs, group.Configs...)
				}
			}
		}
		if hasModelEntries(groups) {
			return groups, nil
		}
	}
	return nil, errors.New("Trae batch catalog returned no model entries")
}

func (c *Client) personalModelGroups(a *auth.Auth) ([]modelConfigGroup, error) {
	if a.EnterpriseConsole {
		return c.soloModelGroups(a)
	}
	desktop := make(chan []modelConfigGroup, 1)
	go func() {
		defer close(desktop)
		defer taskguard.Recover("trae.catalog.ide", nil)
		groups, _ := c.batchModelGroups(a, true)
		desktop <- groups
	}()
	solo, err := c.soloModelGroups(a)
	extra := <-desktop
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool)
	for _, group := range solo {
		for _, item := range group.Configs {
			known[item.ConfigName] = true
		}
	}
	for _, group := range extra {
		models := group.Configs[:0]
		for _, item := range group.Configs {
			if item.ConfigName != "" && !known[item.ConfigName] {
				models = append(models, item)
			}
		}
		if len(models) > 0 {
			group.Configs = models
			solo = append(solo, group)
		}
	}
	return solo, nil
}

func (c *Client) soloModelGroups(a *auth.Auth) ([]modelConfigGroup, error) {
	if groups, err := c.batchModelGroups(a, false); err == nil {
		return groups, nil
	} else {
		var fault *Error
		if errors.As(err, &fault) && fault.Status == http.StatusUnauthorized {
			return nil, err
		}
	}

	type result struct {
		index  int
		models []modelConfig
		err    error
	}
	ch := make(chan result, len(modelFunctions))
	for i, fn := range modelFunctions {
		go func() {
			defer taskguard.Recover("trae.catalog.solo", func(err error) { ch <- result{index: i, err: err} })
			data, err := c.readModelConfig(a, EpModels, modelListBody(fn), 2<<20, false)
			var models []modelConfig
			if err == nil {
				models, err = decodeModelConfigList(data)
			}
			ch <- result{i, models, err}
		}()
	}
	groups := make([]modelConfigGroup, len(modelFunctions))
	var refusal error
	var fault *Error
	for range modelFunctions {
		r := <-ch
		groups[r.index] = modelConfigGroup{Function: modelFunctions[r.index], Configs: r.models}
		if errors.As(r.err, &fault) && fault.Status == http.StatusUnauthorized {
			refusal = r.err
		}
	}
	if refusal != nil {
		return nil, refusal
	}
	if !hasModelEntries(groups) {
		return nil, errors.New("Trae batch and per-function catalogs returned no model entries")
	}
	return groups, nil
}

func hasModelEntries(groups []modelConfigGroup) bool {
	for _, group := range groups {
		for _, model := range group.Configs {
			if model.ConfigName != "" {
				return true
			}
		}
	}
	return false
}

func mergeFunctionModels(models []ModelInfo) []ModelInfo {
	if len(models) == 0 || models[0].Function == "" {
		return models
	}
	names := map[string]map[string]int{}
	functionNames := map[[2]string]map[string]bool{}
	for _, m := range models {
		if names[m.ID] == nil {
			names[m.ID] = map[string]int{}
		}
		names[m.ID][m.Name]++
		k := [2]string{m.Function, m.Name}
		if functionNames[k] == nil {
			functionNames[k] = map[string]bool{}
		}
		functionNames[k][m.ID] = true
	}
	agreed := map[string]string{}
	for id, choices := range names {
		best := 0
		for name, count := range choices {
			if count > best {
				best, agreed[id] = count, name
			} else if count == best {
				agreed[id] = ""
			}
		}
	}
	score := func(m ModelInfo) int {
		points := 0
		if strings.HasSuffix(m.NativeModel, "__dev") {
			points += 4
		}
		if len(names[m.ID]) == 1 || len(functionNames[[2]string{m.Function, m.Name}]) <= 1 {
			points += 2
		}
		if m.Name == agreed[m.ID] {
			points += 2
		}
		if len(m.ReasoningOptions) > 0 {
			points++
		}
		return points
	}
	index := map[string]int{}
	maxEntries := map[string]ModelInfo{}
	maxWindows := map[string]int64{}
	soloAgent := map[string]bool{}
	out := make([]ModelInfo, 0, len(names))
	for _, m := range models {
		if m.Function == "solo_agent" {
			soloAgent[m.ID] = true
		}
		if m.MaxContextWindow > 0 && maxWindows[m.ID] == 0 {
			maxWindows[m.ID] = m.MaxContextWindow
		}
		if prev := maxEntries[m.ID]; m.MaxNativeModel != "" && (prev.MaxNativeModel == "" ||
			prev.Name != agreed[m.ID] && m.Name == agreed[m.ID]) {
			maxEntries[m.ID] = m
		}
		if i, ok := index[m.ID]; ok {
			if score(m) > score(out[i]) {
				out[i] = m
			}
		} else {
			index[m.ID] = len(out)
			out = append(out, m)
		}
	}
	for i := range out {
		m := &out[i]
		m.SoloAgent = soloAgent[m.ID]
		candidate := maxEntries[m.ID]
		window := candidate.MaxContextWindow
		if window == 0 {
			window = maxWindows[m.ID]
		}
		if candidate.MaxNativeModel != "" && window > m.ContextWindow {
			m.SupportsMaxMode, m.MaxContextWindow = true, window
			m.MaxFunction, m.MaxNativeModel, m.MaxNativeTokens = candidate.Function, candidate.MaxNativeModel, candidate.MaxNativeTokens
		} else {
			m.MaxNativeModel, m.MaxNativeTokens = "", 0
		}
	}
	return out
}
