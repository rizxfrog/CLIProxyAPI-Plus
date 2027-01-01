package helps

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
)

// TraeContinuationBase captures only the unconfigured fields the next round
// needs. Neither the original prompt nor a previous round's rules are replayed.
func TraeContinuationBase(initial *ojson.Doc) *ojson.Doc {
	base := ojson.NewDocString(`{"output_length_recovery_supported":true,"trustlayer_context":{},"input":{"tool_results":{"materials":{"goal":{"reason":4},"session_initial_items":null}}}}`)
	for _, key := range []string{"turn_context", "options", "render_state", "turn", "biz_context", "compaction_capabilities", "after_compaction"} {
		if field := initial.Get(key); field.Exists() {
			_ = base.SetRaw(key, field.Raw)
		}
	}
	return base
}

// TraeContinuation answers native tool discovery, never a user tool call.
func TraeContinuation(base *ojson.Doc, events *TraeV5Events) *ojson.Doc {
	doc := ojson.NewDoc(base.Bytes())
	_ = doc.Set("context_id", events.ContextID)
	_ = doc.Set("history_id_list", events.HistoryIDs)
	_ = doc.Set("input.tool_results.results", events.Results)
	return doc
}

func traeTaskID() string {
	var id [12]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func traeTaskReserved(name string) bool {
	switch name {
	case "ToolSearch", "DeferExecuteTool", "Agent", "SendMessage", "new_context", "run_mcp":
		return true
	}
	return false
}

// TraeTaskBody is the flat create_agent_task protocol, not llm_utils_chat.
func TraeTaskBody(src *ojson.Doc, id trae.AgentHeaders, headers http.Header, route trae.ModelRoute, upload func(string, []byte) (string, error)) (*ojson.Doc, error) {
	in, err := TraeAgentInput(src, route, upload)
	if err != nil {
		return nil, err
	}
	prompt := in.Prompt
	if in.System != "" {
		prompt = strings.TrimSpace(in.System + "\n\n" + prompt)
	}
	conv := trae.ConversationID(id, traeSessionCandidate(src, headers))
	if conv == "" {
		conv = uuid.NewString()
	}
	doc := ojson.NewDocString(`{
		"agent_id":null,"tunnel_id":null,"is_custom_model":false,"provider":"","plugin_channel":"stable_cn",
		"agent_type":"solo_agent","function":"solo_agent","config_source":1,"agent_version":"v3","mode_type":2,
		"is_solo_mode":true,"session_type":"side_chat","permission_profile_id":"auto_approval","extra":{"user_scope":"marscode"},
		"history_id_list":[],"missing_history":null,"available_tool_list":[],"mcp_tool_list":[],"mcp_tool_name":{},
		"render_context":{"references":{}},"request_seq":1,"queue_id":null,"custom_agent_list":[],"custom_subagent_info":{},
		"extra_config":{"disable_parallel_agent":true,"enable_todo_list":true,"enable_core_memory":false,"enable_ask_user_question_tool_user_config":true,"enable_init_command_user_config":false,"enable_chat_memory_user_config":false,"enable_cloud_memory_client_config":false,"disable_exit_plan_mode_tool":true,"visible_session_ids":null,"hooks_configured":false},
		"skill_list":[],"skill_list_changed":false,"access_type":0,"is_remote_req":false,"mcp_folder_base_path":"",
		"enable_decouple_model_extra_config":true,"history_message_limit":600,"raw_rules":[]}`)
	_ = doc.Set("conversation_id", conv)
	_ = doc.Set("session_id", traeTaskID())
	_ = doc.Set("user_id", id.UID)
	_ = doc.Set("device_id", id.DeviceID)
	_ = doc.Set("ide_version", trae.IdeVersion)
	_ = doc.Set("extra.auth_token", id.AccessToken)
	_ = doc.Set("model_name", route.ModelID)
	_ = doc.Set("config_name", route.ModelID)
	if effort := src.Get("reasoning_effort").String(); effort != "" {
		if effort == "xhigh" || effort == "max" {
			effort = "extra_high"
		}
		_ = doc.Set("reasoning_effort_level", effort)
	}
	if len(in.Tools) != 0 {
		declared := make(map[string]bool, len(in.Tools))
		for _, tool := range in.Tools {
			declared[tool.Name] = true
		}
		names := make([]string, len(in.Tools))
		available := make([]string, len(in.Tools))
		tools := make([]map[string]string, len(in.Tools))
		for i, tool := range in.Tools {
			label := tool.Name
			if traeTaskReserved(label) {
				for declared[label] {
					label = "client_" + label
				}
			}
			names[i], available[i] = tool.Name, "client_"+tool.Name
			tools[i] = map[string]string{"name": tool.Name, "full_label": label, "description": tool.Description, "input_schema": tool.Schema}
		}
		_ = doc.Set("mcp_tool_list", []any{map[string]any{"server_name": "client", "defer_loading_server_name": "client", "tools": tools}})
		_ = doc.Set("mcp_tool_name.client", names)
		_ = doc.Set("available_tool_list", available)
	}
	messages := []any{map[string]string{"type": "text", "text_content": prompt}}
	query := []any{map[string]any{"type": "text", "data": map[string]string{"content": prompt}}}
	for _, image := range in.ImageIDs {
		messages = append(messages, map[string]string{"type": "image", "image_id": image})
		query = append(query, map[string]any{"type": "image", "data": map[string]string{"image_id": image}})
	}
	inputID := traeTaskID()
	setInput := func() {
		encoded, _ := json.Marshal(query)
		_ = doc.Set("query", string(encoded))
		_ = doc.Set("user_input", map[string]any{"id": inputID, "messages": messages, "query": string(encoded)})
	}
	setInput()
	// The 256 KiB limit applies to the duplicate UI record, not model input.
	raw := prompt
	if len(doc.Get("user_input").Raw) > 256<<10 {
		if len(raw) > 1000 {
			raw = raw[len(raw)-1000:]
			for !utf8.RuneStart(raw[0]) {
				raw = raw[1:]
			}
		}
		messages[0] = map[string]string{"type": "text", "text_content": raw}
		query[0] = map[string]any{"type": "text", "data": map[string]string{"content": raw}}
		setInput()
	}
	now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	variables := ojson.NewDocString(`{"agent_name":"Agent","agent_type":"solo_agent","is_solo_mode":true,"is_in_chat_mode":false,"is_in_plan_v2":true,"finish_tool_name":"finish","response_can_be_text":true,"native_function_call":true,"is_auto_mode":false,"user_timezone":"Asia/Shanghai","workspace_folder":"","workspace_folders":"","workspace_rule":"","global_rule":"","enable_multi_agent_reader":false,"custom_agent_prompt":null,"system_type":"Windows","locale":"zh-cn","language_settings":"zh-cn","environment_context":"","os_version":"Windows 11 Pro","has_terminal_info":false,"enable_chat_memory_with_history":false,"workspace_path":"","workspace_id":"","brand":"Trae"}`)
	_ = variables.Set("date", now.Format("2006-01-02"))
	_ = variables.Set("current_time", now.Format("20060102 00:00:00, Monday"))
	_ = variables.Set("powered_by", route.ModelID)
	_ = variables.Set("unique_user_id", id.DeviceID)
	if in.System != "" {
		_ = variables.Set("custom_agent_prompt", in.System)
	}
	_ = variables.Set("raw_input", raw)
	_ = variables.Set("input", prompt)
	_ = doc.Set("render_context.variables", variables.String())
	return doc, nil
}
