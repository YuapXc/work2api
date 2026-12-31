// Trae CN task protocol adapted from magpie-community/plugins (MIT).
package trae

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"work2api/internal/jsonutil"
	"work2api/internal/trae/auth"
	"work2api/internal/trae/upstream"
)

const taskURL = "https://api5-normal.mchost.guru/api/agent/v3/create_agent_task"
const taskVersion = "3.4.38"

func taskDevice(a *auth.Auth) (string, string) {
	d, m := a.DeviceID, a.MachineID
	if len(d) != 15 || strings.Trim(d, "0123456789") != "" {
		digest := sha256.Sum256([]byte("trae-cn-device\x00" + d + "\x00" + a.UID))
		n := new(big.Int).SetBytes(digest[:15])
		d = fmt.Sprint(n.Mod(n, big.NewInt(900000000000000)).Int64() + 100000000000000)
	}
	if len(m) != 64 || strings.Trim(m, "0123456789abcdefABCDEF") != "" {
		digest := sha256.Sum256([]byte("trae-cn-machine\x00" + m + "\x00" + a.UID))
		m = hex.EncodeToString(digest[:])
	}
	return d, m
}

func taskVariables(device, model, prompt, rawInput, system string, now time.Time) (string, error) {
	var instruction any
	if system != "" {
		instruction = system
	}
	now = now.In(time.FixedZone("Asia/Shanghai", 8*3600))
	raw, err := jsonutil.MarshalWire(map[string]any{
		"agent_name": "Agent", "agent_type": "solo_agent", "is_solo_mode": true, "is_in_chat_mode": false, "is_in_plan_v2": true,
		"finish_tool_name": "finish", "response_can_be_text": true, "native_function_call": true, "is_auto_mode": false,
		"powered_by": model, "date": now.Format("2006-01-02"), "current_time": now.Format("20060102 00:00:00, Monday"), "user_timezone": "Asia/Shanghai",
		"workspace_folder": "", "workspace_folders": "", "workspace_rule": "", "global_rule": "", "left_turns": nil,
		"enable_multi_agent_reader": false, "sub_agents": nil, "parent_agent_instruction": nil, "user_auto_run_prompt": nil,
		"custom_agent_prompt": instruction, "system_type": "Windows", "locale": "zh-cn", "language_settings": "zh-cn",
		"environment_context": "", "os_version": "Windows 11 Pro", "available_commands": nil, "actived_environments": "",
		"supported_environments": "", "init_env_enabled": "true", "has_terminal_info": true, "max_terminals_count": 5,
		"available_terminals_count": 0,
		"available_terminals":       "<available_terminal>\nNo available terminals. Running command will automatically create a new terminal.\n</available_terminal>",
		"terminal_shell_type":       "powershell7+", "memory_info": nil, "project_chat_memory_folder": "", "chat_memory_folder": "",
		"project_id_for_chat_memory": "", "enable_chat_memory_with_history": false, "enable_todo_list": true, "empty_todo_list": true,
		"current_filename": "", "brand": "Trae", "hash_workspace": false, "hash_code": 0, "hash_file": 0, "hash_folder": 0,
		"is_command": false, "identifier": "", "is_inline_chat": false, "badge_clickable": true, "workspace_path": "", "file_path": nil,
		"is_workspace_folder_changed": false, "is_worktree": false, "home_dir": "", "unique_user_id": device,
		"workspace_id": "", "user_data_dir": "", "skills_dir": nil, "vm_session_base_dir": nil, "work_dir": nil, "upload_dir": nil,
		"design_libraries_dir": nil, "enable_terminal_tool": nil, "enable_plan_mode": nil, "language": "", "raw_input": rawInput,
		"input": prompt, "doc_type": "", "sandbox_mode_enabled": "true", "sandbox_filesystem_config": "", "sandbox_network_config": nil,
		"ralph_loop_context": nil, "is_scheduled_task": nil,
	})
	return string(raw), err
}

const taskInputLimit = 256 << 10

// Match the plugin's last 1000 UTF-16 units without splitting a character.
func taskSuffix(prompt string) string {
	i := len(prompt)
	for budget := 1000; i > 0 && budget > 0; budget-- {
		r, size := utf8.DecodeLastRuneInString(prompt[:i])
		if r > 0xffff {
			if budget == 1 {
				break
			}
			budget--
		}
		i -= size
	}
	return prompt[i:]
}

func taskInputFields(prompt string) (string, string, any, error) {
	rawInput := prompt
	if len(prompt) > taskInputLimit/2 {
		rawInput = taskSuffix(prompt)
	}
	for {
		queryBytes, err := jsonutil.MarshalWire([]any{map[string]any{"type": "text", "data": map[string]string{"content": rawInput}}})
		if err != nil {
			return "", "", nil, err
		}
		query := string(queryBytes)
		input := map[string]any{"id": randomID()[:24], "messages": []any{map[string]string{"type": "text", "text_content": rawInput}}, "query": query}
		if 3*len(queryBytes)+256 <= taskInputLimit {
			return rawInput, query, input, nil
		}
		raw, err := jsonutil.MarshalWire(input)
		if err != nil {
			return "", "", nil, err
		}
		if len(raw) <= taskInputLimit {
			return rawInput, query, json.RawMessage(raw), nil
		}
		rawInput = taskSuffix(prompt)
	}
}

func taskRequest(a *auth.Auth, model, conv, effort, prompt, system string, tools taskTools) (*http.Request, error) {
	if system != "" {
		prompt = system + "\n\n" + prompt
	}
	rawInput, query, input, err := taskInputFields(prompt)
	if err != nil {
		return nil, err
	}
	device, _ := taskDevice(a)
	now := time.Now()
	token := a.JWT()
	variables, err := taskVariables(device, model, prompt, rawInput, system, now)
	if err != nil {
		return nil, err
	}
	rules := []any{}
	if system != "" {
		rules = append(rules, map[string]string{"file_path": "SYSTEM_INSTRUCTIONS.md", "content": system, "rule_type": "always_apply"})
	}
	list, names := tools.wire(false)
	available := make([]string, len(names["client"]))
	for i, name := range names["client"] {
		available[i] = "client_" + name
	}
	body := map[string]any{
		"agent_id": nil, "tunnel_id": nil, "is_custom_model": false, "provider": "",
		"conversation_id": conv, "session_id": randomID()[:24], "user_id": a.UID, "device_id": device,
		"ide_version": taskVersion, "plugin_channel": "stable_cn", "agent_type": "solo_agent", "function": "solo_agent",
		"config_name": model, "model_name": model, "config_source": 1, "agent_version": "v3", "mode_type": 2, "is_solo_mode": true,
		"session_type": "side_chat", "permission_profile_id": "auto_approval", "extra": map[string]string{"auth_token": token, "user_scope": "marscode"},
		"query": query, "user_input": input,
		"history_id_list": []any{}, "missing_history": nil, "available_tool_list": available, "mcp_tool_list": list, "mcp_tool_name": names,
		"render_context": map[string]any{"variables": variables, "references": map[string]any{}},
		"request_seq":    1, "queue_id": nil, "custom_agent_list": []any{}, "custom_subagent_info": map[string]any{},
		"extra_config": map[string]any{"disable_parallel_agent": true, "enable_todo_list": true, "enable_core_memory": false,
			"enable_ask_user_question_tool_user_config": true, "enable_init_command_user_config": false, "enable_chat_memory_user_config": false,
			"enable_cloud_memory_client_config": false, "disable_exit_plan_mode_tool": true, "visible_session_ids": nil, "hooks_configured": false},
		"skill_list": []any{}, "skill_list_changed": false, "access_type": 0, "is_remote_req": false, "mcp_folder_base_path": "",
		"enable_decouple_model_extra_config": true, "history_message_limit": 600, "raw_rules": rules,
	}
	if effort != "" {
		body["reasoning_effort_level"] = effort
	}
	return agentRequest(a, taskURL, body, now)
}
func agentRequest(a *auth.Auth, endpoint string, body map[string]any, now time.Time) (*http.Request, error) {
	device, machine := taskDevice(a)
	token := a.JWT()
	plain, err := jsonutil.MarshalWire(body)
	if err != nil {
		return nil, err
	}
	pin := make([]byte, 8)
	rand.Read(pin)
	at := fmt.Sprint(now.Unix())
	sealed, err := sealTask(plain, pin, at)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(sealed))
	if err != nil {
		return nil, err
	}
	trace, span := randomID()[:32], randomID()[:16]
	for k, v := range map[string]string{
		"Content-Type": "application/json", "Accept": "text/event-stream", "User-Agent": "TraeClient/TTNet",
		"Authorization": "Cloud-IDE-JWT " + token, "X-Cloudide-Token": token, "X-Ide-Token": token, "X-Uid": a.UID, "X-App-Id": upstream.AppID,
		"App-Version": taskVersion, "X-App-Version": taskVersion, "X-Ide-Version": taskVersion, "X-Ide-Version-Code": "20261124", "X-App-Version-Code": "20261124",
		"X-Ide-Version-Type": "stable", "X-Plugin-Channel": "stable_cn", "Package-Type": "stable_cn", "X-Device-Id": device, "X-Machine-Id": machine,
		"X-Device-Type": "windows", "X-Device-Cpu": "Intel", "X-OS-Version": upstream.OSVersion, "X-Device-Brand": "ASUS%20TUF%20Gaming%20A15%20FA507RM_FA507RM",
		"Request-Traffic-Type": "prod", "X-User-Region": "CN", "X-Harness": "1", "X-Bridge-Transport": "aha", "X-Agent-Host-Type": "0", "X-Lgw-Req-Sdk-Type": "3",
		"X-Custom-Trace-Id": trace, "Traceparent": "00-" + trace + "-" + span + "-01", "X-Flow-Traceparent": "04-" + trace + "-" + span + "-01",
		"X-Request-Id": "req_" + conversationID(""), "X-Trae-Request-Id": conversationID(""), "X-Request-Pin": hex.EncodeToString(pin),
		"X-Requested-At": at, "X-Requested-At-Ms": fmt.Sprint(now.UnixMilli()),
	} {
		req.Header.Set(k, v)
	}
	if endpoint != taskURL {
		for _, k := range []string{"X-Cloudide-Token", "X-Uid", "X-Plugin-Channel", "Request-Traffic-Type"} {
			req.Header.Del(k)
		}
		for k, v := range map[string]string{
			"Accept": "*/*", "App-Version": "3.4.44", "X-App-Version": "3.4.44", "X-Ide-Version": "3.4.44", "X-App-Version-Code": "20261222", "X-Ide-Version-Code": "20261222",
			"X-Trae-Exec-Review-Capability": "exec_review_v1", "X-Trae-Request-Id": "req_" + randomID()[:24], "X-Lscbd-Aid": "787976", "X-Ss-Dp": "787976", "X-Lscbd-Platform": "windows", "X-Ahanet-Timeout": "86400",
			"X-Tt-Trace-Id": "00-" + trace + span + "-" + trace + span[:6] + "-01", "Referer": upstream.AgentHost + "/api/agent/v5/generate",
		} {
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

func sealTask(plain, pin []byte, at string) ([]byte, error) {
	key, err := hex.DecodeString("6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955")
	if err != nil {
		return nil, err
	}
	for i, v := range pin {
		key[i] ^= v
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	ciphertext := gcm.Seal(plain[:0], nonce, plain, []byte(at))
	// The protocol's 12-byte nonce ends at a base64 block boundary.
	offset := base64.StdEncoding.EncodedLen(len(nonce))
	encoded := make([]byte, offset+base64.StdEncoding.EncodedLen(len(ciphertext)))
	base64.StdEncoding.Encode(encoded[:offset], nonce)
	base64.StdEncoding.Encode(encoded[offset:], ciphertext)
	return encoded, nil
}
