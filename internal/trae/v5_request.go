// Trae CN v5 wire format adapted from magpie-community/plugins (MIT).
package trae

import (
	"context"
	_ "embed"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

const agentHost = "https://api5-normal.mchost.guru"
const v5Path = "/api/agent/v5/generate"
const v5URL = agentHost + v5Path

//go:embed v5_template.json
var v5Template []byte

var v5Defaults = sync.OnceValues(func() (map[string]any, error) {
	var defaults map[string]any
	err := json.Unmarshal(v5Template, &defaults)
	return defaults, err
})

func v5Eligible(a *auth.Auth, m upstream.ModelInfo) bool {
	if a.Variant != "cn" && a.Variant != "solo" || m.ConfigName == "" {
		return false
	}
	if m.Enterprise != nil {
		return m.ConsoleRoute && a.UsesEnterpriseConsole()
	}
	return a.EnterpriseID == "" && !a.EnterpriseConsole
}

func v5Body(a *auth.Auth, info upstream.ModelInfo, body map[string]any, images *[]string) (map[string]any, taskTools, error) {
	blocks, system, tools := agentPromptParts(body, images)
	if len(blocks) == 0 {
		return nil, nil, provider.NewAPIError(400, "当前消息无法转换为 Trae 请求", "invalid_request_error")
	}
	if len(tools) > 0 {
		blocks = append(blocks, v5ToolRule(tools[0]))
	}
	if len(system) > 0 {
		blocks = append(system, blocks...)
	}
	prompt := strings.Join(blocks, "\n\n")
	defaults, err := v5Defaults()
	if err != nil {
		return nil, nil, err
	}
	payload := jsonutil.CloneMap(defaults)
	messageID := randomID()[:24]
	payload["turn"] = map[string]string{"user_message_id": messageID, "conversation_id": strings.ReplaceAll(conversationID(""), "-", ""), "agent_run_id": "arun_" + randomID()[:20]}
	run := asBillingMap(payload["run_context"])
	agent := asBillingMap(run["agent"])
	model := info.ConfigName
	if ent := info.Enterprise; ent != nil {
		agent["config_source"], agent["is_custom_model"], agent["provider"] = 2, true, ent.Provider
	} else if model == "Doubao_1_6" || model == "doubao-for-auto" {
		model = "Doubao-Seed-Code"
	}
	agent["model_name"], agent["config_name"] = model, model
	v5Options(payload, info, body)
	if !info.SoloAgent && info.Function != "" {
		v5Function(agent, info.Function)
	}
	msg := asBillingMap(asBillingMap(payload["input"])["user_message"])
	msg["messages"] = []any{map[string]string{"type": "text", "text_content": prompt}}
	rc := asBillingMap(asBillingMap(run["base_render_context"])["render_context"])
	vars := asBillingMap(rc["variables"])
	now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	vars["date"], vars["current_time"] = now.Format("2006-01-02"), now.Format("20060102 15:04:05, Monday")
	device, _ := taskDevice(a)
	vars["input"], vars["raw_input"], vars["unique_user_id"] = prompt, prompt, device
	vars["external_memory_context"] = taskJSON(map[string]any{"schemaVersion": 1, "requestId": messageID, "settingsRevision": 0, "enabled": false, "status": "disabled", "text": ""})
	rc["variables"] = taskJSON(vars)
	if len(tools) > 0 {
		cap := asBillingMap(run["capabilities"])
		cap["available_tool_list"] = []string{"ToolSearch", "DeferExecuteTool"}
		cap["mcp_tools"], cap["mcp_tool_names"] = tools.wire(true)
	}
	return payload, tools, nil
}

func v5Options(payload map[string]any, info upstream.ModelInfo, body map[string]any) {
	if info.UseMaxMode {
		payload["after_compaction"] = true
		if run := asBillingMap(payload["run_context"]); run != nil {
			asBillingMap(run["agent"])["mode_type"] = 2
		}
	}
	effort, _ := info.NativeEffort(protocol.ExplicitReasoningEffort(body))
	switch effort {
	case "max", "xhigh", "extra_high":
		asBillingMap(payload["options"])["reasoning_effort_level"] = "extra_high"
	case "light", "low", "minimal":
		asBillingMap(payload["options"])["reasoning_effort_level"] = "light"
	}
}

func v5DeltaBody(prev *v5Session, input map[string]any, info upstream.ModelInfo, body map[string]any) (map[string]any, error) {
	defaults, err := v5Defaults()
	if err != nil {
		return nil, err
	}
	payload := make(map[string]any, len(defaults))
	for k, v := range defaults {
		if k != "run_context" && k != "input" {
			payload[k] = v
		}
	}
	payload["options"] = jsonutil.CloneMap(asBillingMap(payload["options"]))
	payload["turn"] = map[string]string{"user_message_id": prev.turn["user_message_id"], "conversation_id": prev.turn["conversation_id"], "agent_run_id": prev.turn["agent_run_id"], "session_id": prev.turn["conversation_id"]}
	payload["context_id"], payload["history_id_list"], payload["input"] = prev.contextID, prev.history, input
	v5Options(payload, info, body)
	return payload, nil
}

func v5Function(agent map[string]any, fn string) {
	agent["agent_type"], agent["agent_id"], agent["function"], agent["agent_name"] = fn, fn, fn, fn
	if fn == "solo_agent" {
		agent["agent_name"] = "Agent"
	}
}

func (r *Runtime) prepareV5(ctx context.Context, a *auth.Auth, info upstream.ModelInfo, body map[string]any) (map[string]any, taskTools, error) {
	var images []string
	payload, tools, err := v5Body(a, info, body, &images)
	if err != nil || len(images) == 0 {
		return payload, tools, err
	}
	msg := asBillingMap(asBillingMap(payload["input"])["user_message"])
	ids := map[string]string{}
	for _, image := range images {
		id := ids[image]
		if id == "" {
			id, err = r.uploadAgentImage(ctx, a, image)
			if err != nil {
				return nil, nil, err
			}
			ids[image] = id
		}
		msg["messages"] = append(taskList(msg["messages"]), map[string]string{"type": "image", "image_id": id})
	}
	return payload, tools, nil
}
