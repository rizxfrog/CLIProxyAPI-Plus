package helps

// Protocol adapted from Magpie 0.2.124 (packages/trae/v5bridge.mjs,
// v5template.json and agentv3.mjs), MIT, © 2026 magpie-community contributors.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
)

// TraeClientTool carries the original client name, description and JSON schema.
type TraeClientTool struct {
	Name, Description, Schema string
}

// TraeAgentProjection is the flattened client transcript before wire framing.
type TraeAgentProjection struct {
	System, Prompt string
	ImageIDs       []string
	Tools          []TraeClientTool
}

// TraeAgentInput resolves tool choice and the input budget before any uploads.
func TraeAgentInput(src *ojson.Doc, route trae.ModelRoute, upload func(string, []byte) (string, error)) (*TraeAgentProjection, error) {
	limit := 180000
	if route.MaxMode {
		limit = 520000
	}
	output := route.MaxOutputTokens
	for _, key := range []string{"max_completion_tokens", "max_tokens"} {
		if n := src.Get(key); n.Exists() {
			if n.Int() <= 0 {
				return nil, fmt.Errorf("trae: invalid %s", key)
			}
			if output <= 0 || n.Int() < int64(output) {
				output = int(n.Int())
			}
			break
		}
	}
	if route.ContextWindow > 0 {
		limit = min(limit, route.ContextWindow-output)
	}
	tools, constraint, cost, err := traeAgentTools(src)
	if err != nil {
		return nil, err
	}
	projection := &TraeAgentProjection{Tools: tools}
	images, err := projection.transcript(src.Get("messages").Array(), route.Multimodal, limit-cost-200)
	if err != nil {
		return nil, err
	}
	projection.Prompt += constraint
	for _, image := range images {
		if upload == nil {
			return nil, fmt.Errorf("trae: image upload unavailable")
		}
		id, errUpload := upload(image.mime, image.data)
		if errUpload != nil {
			return nil, errUpload
		}
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("trae: missing uploaded image ID")
		}
		projection.ImageIDs = append(projection.ImageIDs, id)
	}
	return projection, nil
}

// TraeV5Body constructs a fresh turn, not a continuation of an earlier client
// request. Only the conversation identifier is stable across turns. The caller
// applies payload rules to the returned document before transport framing.
func TraeV5Body(src *ojson.Doc, identity trae.AgentHeaders, headers http.Header, route trae.ModelRoute, upload func(mime string, data []byte) (string, error)) (*ojson.Doc, error) {
	model := strings.TrimSpace(route.ModelID)
	switch model {
	case "":
		return nil, fmt.Errorf("trae: model is required")
	case "Doubao_1_6", "doubao-for-auto":
		model = "Doubao-Seed-Code"
	}
	fn := strings.TrimSpace(route.Function)
	name := fn
	if fn == "" || fn == "solo_agent" {
		fn, name = "solo_agent", "Agent"
	}
	mode := 0
	if route.MaxMode {
		mode = 2
	}
	input, err := TraeAgentInput(src, route, upload)
	if err != nil {
		return nil, err
	}
	prompt := input.Prompt
	if input.System != "" {
		if prompt == "" {
			prompt = input.System
		} else {
			prompt = input.System + "\n\n" + prompt
		}
	}
	blocks := make([]map[string]string, 1, 1+len(input.ImageIDs))
	blocks[0] = map[string]string{"type": "text", "text_content": prompt}
	for _, id := range input.ImageIDs {
		blocks = append(blocks, map[string]string{"type": "image", "image_id": id})
	}

	conversation := trae.ConversationID(identity, traeSessionCandidate(src, headers))
	if conversation == "" {
		conversation = uuid.NewString()
	}
	var ids [22]byte
	rand.Read(ids[:])
	messageID := hex.EncodeToString(ids[:12])
	user := identity.DeviceID
	if user == "" {
		user = identity.UID
	}
	now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	memory := ojson.NewDocString(`{"schemaVersion":1,"settingsRevision":0,"enabled":false,"status":"disabled","text":""}`)
	if err := memory.Set("requestId", messageID); err != nil {
		return nil, err
	}
	// Render variables are a JSON string on the wire. Do not inherit the
	// reference capture's workspace, shell, device, terminal or tool settings.
	vars := ojson.NewDocString(`{}`)
	if err := vars.Set("render", map[string]string{
		"agent_type": fn, "input": prompt, "raw_input": prompt, "conversation_name": "New chat",
		"date": now.Format("2006-01-02"), "current_time": now.Format("20060102 15:04:05, Monday"),
		"unique_user_id": user, "external_memory_context": memory.String(),
	}); err != nil {
		return nil, err
	}
	effort := "high"
	switch strings.ToLower(strings.TrimSpace(src.Get("reasoning_effort").String())) {
	case "max", "xhigh", "extra_high":
		effort = "extra_high"
	case "low", "light", "minimal":
		effort = "light"
	}
	doc := ojson.NewDocString(`{
		"history_id_list":[],
		"input":{"user_message":{"skill_list_changed":false,"materials":{"references":{},"chat_memory_context":{"user_profile":null,"project_memory":null,"recent_topics":[]},"goal":{"reason":4},"session_initial_items":null}}},
		"turn_context":{"todo_list":[],"explicit_skill_names":[],"is_user_retry":false,"todo_list_source":"todo"},
		"render_state":{"current_mode":"","plan_mode_activated":false,"notify_user_status":""},
		"biz_context":{"repo_urls":null,"window_type":"Agent"},
		"compaction_capabilities":{"recovery":true,"precompute":true,"finish_idle_precompute":true,"sync_wait_async":true},
		"output_length_recovery_supported":true,"trustlayer_context":{}
	}`)
	if route.MaxMode {
		if err := doc.Set("after_compaction", true); err != nil {
			return nil, err
		}
	}
	if err := doc.Set("turn", map[string]string{"user_message_id": messageID, "conversation_id": strings.ReplaceAll(conversation, "-", ""), "agent_run_id": "arun_" + hex.EncodeToString(ids[12:])}); err != nil {
		return nil, err
	}
	if err := doc.Set("options.reasoning_effort_level", effort); err != nil {
		return nil, err
	}
	if err := doc.Set("run_context", map[string]any{
		"agent":               map[string]any{"agent_type": fn, "agent_id": fn, "agent_name": name, "function": fn, "model_name": model, "config_name": model, "mode_type": mode, "config_source": 1, "is_custom_model": false, "provider": "", "access_type": 0},
		"capabilities":        traeV5Capabilities(input.Tools),
		"base_render_context": map[string]any{"render_context": map[string]string{"variables": vars.Get("render").Raw}, "extra_config": map[string]bool{"enable_core_memory": false, "enable_chat_memory_user_config": false, "enable_cloud_memory_client_config": false, "hooks_configured": false}},
		"observation":         map[string]string{"session_type": "side_chat"}, "history_message_limit": 1000,
	}); err != nil {
		return nil, err
	}
	if err := doc.Set("input.user_message.messages", blocks); err != nil {
		return nil, err
	}
	return doc, nil
}

func traeAgentTools(src *ojson.Doc) ([]TraeClientTool, string, int, error) {
	choice := src.Get("tool_choice")
	kind := strings.TrimSpace(choice.String())
	only := ""
	if choice.IsObject() {
		kind = choice.Get("type").String()
		only = strings.TrimSpace(choice.Get("function.name").String())
		if only == "" {
			only = strings.TrimSpace(choice.Get("name").String())
		}
	} else if kind != "" && kind != "auto" && kind != "none" && kind != "required" && kind != "any" {
		only = kind
	}
	if kind == "none" {
		return nil, "", 0, nil
	}
	seen := make(map[string]bool)
	var tools []TraeClientTool
	cost := 0
	for _, tool := range src.Get("tools").Array() {
		fn := tool.Get("function")
		if !fn.IsObject() {
			if typ := tool.Get("type").String(); typ != "" && typ != "function" {
				continue
			}
			fn = tool
		}
		name := strings.TrimSpace(fn.Get("name").String())
		if name == "" || seen[name] || only != "" && only != name {
			continue
		}
		schema := fn.Get("parameters").String()
		if schema == "" {
			schema = `{"type":"object","properties":{}}`
		}
		if !ojson.Valid(schema) || !ojson.Parse(schema).IsObject() {
			return nil, "", 0, fmt.Errorf("trae: invalid tool parameters")
		}
		seen[name] = true
		tools = append(tools, TraeClientTool{Name: name, Description: fn.Get("description").String(), Schema: schema})
		cost += traeV5Tokens(fn.Raw)
	}
	constraint := ""
	if only != "" || kind == "required" || kind == "any" || kind == "function" {
		if len(tools) == 0 || kind == "function" && only == "" {
			return nil, "", 0, fmt.Errorf("trae: tool choice requires a declared function")
		}
		// V5 has no dedicated required flag. A named choice has already
		// restricted the server's list to exactly that function.
		constraint = "\n\nTool choice: call a declared client tool."
	}
	return tools, constraint, cost, nil
}

// Advertise only declared client tools and the discovery pair they use.
func traeV5Capabilities(tools []TraeClientTool) map[string]any {
	caps := map[string]any{
		"available_tool_list": []string{}, "mcp_tool_names": map[string][]string{}, "mcp_tools": []any{},
		"sub_session_agent_groups": map[string]any{}, "skills": []string{}, "available_plugins": []string{},
		"connectors": []string{}, "authorization_service_mode": "connector", "supports_server_skills": false, "mcp_folder_base_path": "",
	}
	if len(tools) == 0 {
		return caps
	}
	available := make([]string, 2, 2+len(tools))
	available[0], available[1] = "ToolSearch", "DeferExecuteTool"
	names := make([]string, len(tools))
	schemas := make([]map[string]any, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
		if tool.Name != "ToolSearch" && tool.Name != "DeferExecuteTool" {
			available = append(available, tool.Name)
		}
		schemas[i] = map[string]any{"name": tool.Name, "label": nil, "full_label": tool.Name, "description": tool.Description, "input_schema": tool.Schema}
	}
	caps["available_tool_list"] = available
	caps["mcp_tool_names"] = map[string][]string{"client": names}
	caps["mcp_tools"] = []map[string]any{{"server_name": "client", "server_label": nil, "description": nil, "defer_loading_server_name": "client", "tools": schemas}}
	return caps
}

type traeV5Image struct {
	mime string
	data []byte
}

func traeV5DecodeImage(part ojson.Result, remaining int) (traeV5Image, error) {
	url := part.Get("image_url")
	if url.IsObject() {
		url = url.Get("url")
	}
	header, data, _ := strings.Cut(url.String(), ",")
	switch header {
	case "data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64", "data:image/gif;base64":
	default:
		return traeV5Image{}, fmt.Errorf("trae: expected inline PNG, JPEG, WebP or GIF")
	}
	limit := min(remaining, 5<<20)
	if data == "" || len(data) > 4*((limit+2)/3) {
		return traeV5Image{}, fmt.Errorf("trae: expected a user image within 5 MiB per image and 10 MiB per request")
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(decoded) == 0 || len(decoded) > limit {
		return traeV5Image{}, fmt.Errorf("trae: invalid or oversized image")
	}
	return traeV5Image{mime: header[len("data:") : len(header)-len(";base64")], data: decoded}, nil
}

// Like the reference's flatten, keep the latest user images through tool
// round trips. Older pictures are explicitly marked instead of re-uploaded.
func (p *TraeAgentProjection) transcript(messages []ojson.Result, multimodal bool, budget int) ([]traeV5Image, error) {
	if budget <= 0 {
		return nil, fmt.Errorf("trae: no input context available")
	}
	end := len(messages)
	for end > 0 && messages[end-1].Get("role").String() != "user" {
		end--
	}
	start := end
	for start > 0 && messages[start-1].Get("role").String() == "user" {
		start--
	}
	var system, turns []string
	var images []traeV5Image
	remaining := 10 << 20
	names := make(map[string]string)
	for i, msg := range messages {
		role := strings.ToLower(msg.Get("role").String())
		content := msg.Get("content")
		var text string
		if content.IsArray() {
			var parts []string
			for _, part := range content.Array() {
				switch part.Get("type").String() {
				case "image_url", "input_image":
					if !multimodal {
						return nil, fmt.Errorf("trae: model does not advertise image support")
					}
					if i < start {
						parts = append(parts, "[Earlier image not attached]")
						continue
					}
					image, err := traeV5DecodeImage(part, remaining)
					if err != nil {
						return nil, err
					}
					remaining -= len(image.data)
					images = append(images, image)
					parts = append(parts, fmt.Sprintf("[Image #%d]", len(images)))
				case "text", "input_text", "output_text":
					parts = append(parts, part.Get("text").String())
				default:
					if part.Type != ojson.String {
						return nil, fmt.Errorf("trae: unsupported content part")
					}
					parts = append(parts, part.String())
				}
			}
			text = strings.Join(parts, "\n")
		} else {
			text = traeFlattenContent(content)
		}
		text = strings.TrimSpace(text)
		switch role {
		case "system", "developer":
			if text != "" {
				system = append(system, text)
			}
		case "assistant":
			var out strings.Builder
			out.WriteString("Assistant:")
			if text != "" {
				out.WriteString(" ")
				out.WriteString(text)
			}
			for _, call := range msg.Get("tool_calls").Array() {
				id, fn := call.Get("id").String(), call.Get("function")
				name := fn.Get("name").String()
				names[id] = name
				fmt.Fprintf(&out, "\n[Assistant called tool %s (call_id=%s) with arguments: %s]", name, id, fn.Get("arguments").String())
			}
			turns = append(turns, out.String())
		case "tool", "function":
			id, name := msg.Get("tool_call_id").String(), msg.Get("name").String()
			if name == "" {
				name = names[id]
			}
			if name != "" {
				name = ", name=" + name
			}
			turns = append(turns, "Tool result (call_id="+id+name+"):\n"+text)
		case "user", "":
			if text != "" {
				turns = append(turns, "User: "+text)
			}
		default:
			return nil, fmt.Errorf("trae: unsupported message role")
		}
	}
	if len(system)+len(turns) == 0 {
		return nil, fmt.Errorf("trae: empty conversation")
	}
	p.System, p.Prompt = traeV5Fit(strings.Join(system, "\n\n"), turns, budget)
	return images, nil
}

// Fifths of a token per UTF-16 unit, matching fitV5's CJK/code estimate.
func traeV5Cost(r rune) int {
	switch {
	case r > 0xffff:
		return 4
	case r >= 0x2e80 && r <= 0x9fff, r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xffef:
		return 3
	default:
		return 2
	}
}

func traeV5Tokens(text string) int {
	n := 0
	for _, r := range text {
		n += traeV5Cost(r)
	}
	return (n + 4) / 5
}

// V5 cannot compact an initial turn with empty server history. Prefer the
// original task and the newest turns, then keep a rune-safe tail if needed.
func traeV5Fit(system string, turns []string, budget int) (string, string) {
	const omitted = "[Earlier messages were omitted.]\n\n"
	const cut = "[The start of this message was omitted.]\n"
	systemCost := traeV5Tokens(system)
	if system != "" && len(turns) > 0 {
		systemCost++
	}
	left := budget - systemCost
	from := len(turns)
	for from > 0 {
		cost := traeV5Tokens(turns[from-1])
		if from < len(turns) {
			cost++
		}
		if cost > left {
			break
		}
		left -= cost
		from--
	}
	if from == 0 && left >= 0 {
		return system, strings.Join(turns, "\n\n")
	}
	if from < len(turns) {
		left -= traeV5Tokens(omitted)
		first := ""
		if from > 1 && traeV5Tokens(turns[0])+1 <= (budget-systemCost)/4 {
			first = turns[0] + "\n\n"
			left -= traeV5Tokens(first)
		}
		for left < 0 && from < len(turns)-1 {
			left += traeV5Tokens(turns[from]) + 1
			from++
		}
		if left >= 0 {
			return system, first + omitted + strings.Join(turns[from:], "\n\n")
		}
	}
	last := ""
	if len(turns) > 0 {
		last = turns[len(turns)-1]
	}
	if systemCost > budget/2 {
		if last == "" {
			last = system
		} else {
			last = system + "\n\n" + last
		}
		system, systemCost = "", 0
	}
	prefix := cut
	if systemCost+traeV5Tokens(prefix) >= budget {
		prefix = ""
	}
	units := (budget - systemCost - traeV5Tokens(prefix)) * 5
	at := len(last)
	for at > 0 {
		r, size := utf8.DecodeLastRuneInString(last[:at])
		units -= traeV5Cost(r)
		if units < 0 {
			break
		}
		at -= size
	}
	return system, prefix + last[at:]
}
