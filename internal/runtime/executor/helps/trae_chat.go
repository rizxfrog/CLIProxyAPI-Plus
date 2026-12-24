package helps

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
)

// TraeChatBody builds the upstream document before applying user payload rules.
// Keep model routing independent from the downstream request format.
func TraeChatBody(src *ojson.Doc, model, account string, headers http.Header) (*ojson.Doc, map[string]string, error) {
	messages := src.Get("messages").Array()
	if len(messages) == 0 {
		return nil, nil, fmt.Errorf("trae: messages are required")
	}
	route := trae.ChatRoute(model)
	if route == "v5" {
		return traeGenerate(src, strings.ToLower(model), messages)
	}
	session := src.Get("session_id").String()
	if session == "" {
		session = headers.Get("Session-Id")
	}
	if session == "" {
		session = headers.Get("X-Session-Id")
	}
	if session == "" {
		session = src.Get("prompt_cache_key").String()
	}
	if session == "" {
		for _, m := range messages {
			if m.Get("role").String() == "user" {
				session = m.Raw
				break
			}
		}
	}
	if session == "" {
		session = uuid.NewString()
	}
	sessionID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("trae\x00"+account+"\x00"+model+"\x00"+session)).String()
	params := map[string]any{"model": model, "function": route, "stream": true, "session_id": sessionID, "request_id": uuid.NewString(), "max_tokens": 1000000}
	if !strings.EqualFold(model, "deepseek-v4.1-flash-1214") {
		params["config_name"] = model
	}
	for _, key := range []string{"max_completion_tokens", "max_tokens"} {
		if n := src.Get(key); n.Exists() {
			if n.Int() <= 0 {
				return nil, nil, fmt.Errorf("trae: invalid %s", key)
			}
			params["max_tokens"] = n.Int()
		}
	}
	names := map[string]string{}
	remaining := 10 << 20
	var turns []any
	for _, m := range messages {
		role := m.Get("role").String()
		if role == "developer" {
			role = "system"
		}
		parts, err := traeContentParts(role, m.Get("content"), &remaining)
		if err != nil {
			return nil, nil, err
		}
		msg := map[string]any{"role": role, "content": parts}
		if role == "assistant" {
			var calls []any
			for i, c := range m.Get("tool_calls").Array() {
				fn := c.Get("function")
				if !fn.Exists() {
					fn = c.Get("function_call")
				}
				id, name := c.Get("id").String(), fn.Get("name").String()
				if name == "" {
					return nil, nil, fmt.Errorf("trae: missing tool name")
				}
				names[id] = name
				calls = append(calls, map[string]any{"index": i, "id": id, "type": "function", "function_call": map[string]any{"name": name, "arguments": fn.Get("arguments").String(), "namespace": nil, "partial_arguments": nil}})
			}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
				if parts == nil {
					msg["content"] = []any{}
				}
			}
		}
		if role == "tool" {
			id := m.Get("tool_call_id").String()
			name := names[id]
			if name == "" {
				name = m.Get("name").String()
			}
			if id == "" || name == "" {
				return nil, nil, fmt.Errorf("trae: unresolved tool result")
			}
			msg["tool_call_id"] = id
			msg["name"] = name
		}
		if len(parts) > 0 || msg["tool_calls"] != nil {
			turns = append(turns, msg)
		}
	}
	if len(turns) == 0 {
		return nil, nil, fmt.Errorf("trae: empty conversation")
	}
	params["messages"] = turns
	var tools []any
	for _, t := range traeSelectedTools(src) {
		tool, ok := t.Value().(map[string]any)
		if !ok {
			continue
		}
		if fn, ok := tool["function"].(map[string]any); ok {
			if p := t.Get("function.parameters"); p.IsObject() || p.IsArray() {
				fn["parameters"] = p.Raw
			}
		}
		tools = append(tools, tool)
	}
	if len(tools) > 0 {
		params["tools"] = tools
	}
	doc := ojson.NewDocString("{}")
	for _, k := range []string{"model", "function", "stream", "session_id", "request_id", "max_tokens", "config_name", "messages", "tools"} {
		v, ok := params[k]
		if !ok {
			continue
		}
		if err := doc.Set(k, v); err != nil {
			return nil, nil, err
		}
	}
	return doc, nil, nil
}

func traeSelectedTools(src *ojson.Doc) []ojson.Result {
	choice := src.Get("tool_choice")
	if choice.String() == "none" || choice.Get("type").String() == "none" {
		return nil
	}
	tools := src.Get("tools").Array()
	if name := choice.Get("function.name").String(); name != "" {
		for _, t := range tools {
			if t.Get("function.name").String() == name {
				return []ojson.Result{t}
			}
		}
		return nil
	}
	return tools
}

// Generate starts a fresh context with the supplied transcript. Never reuse
// another request's private history or pending tool state across credentials.
func traeGenerate(src *ojson.Doc, model string, messages []ojson.Result) (*ojson.Doc, map[string]string, error) {
	var rules, turns []string
	for _, m := range messages {
		role := m.Get("role").String()
		c := m.Get("content")
		text := c.String()
		if c.IsArray() {
			var parts []string
			for _, part := range c.Array() {
				if part.Get("type").String() != "text" {
					return nil, nil, fmt.Errorf("trae v5: only text content is supported")
				}
				parts = append(parts, part.Get("text").String())
			}
			text = strings.Join(parts, "\n")
		}
		if role == "system" || role == "developer" {
			rules = append(rules, text)
			continue
		}
		if calls := m.Get("tool_calls"); calls.IsArray() {
			text += "\n" + calls.Raw
		}
		if role == "tool" {
			text = m.Get("tool_call_id").String() + " " + text
		}
		turns = append(turns, role+": "+text)
	}
	if len(turns) == 0 {
		return nil, nil, fmt.Errorf("trae v5: missing user message")
	}
	text := strings.Join(turns, "\n")
	if len(turns) == 1 {
		text = strings.TrimPrefix(text, "user: ")
	} else {
		text = "## Conversation Transcript\n\n" + text + "\n\nRespond to the latest turn."
	}
	agent := map[string]any{"agent_type": "solo_agent_lite", "config_name": model, "model_name": model}
	if level := src.Get("reasoning_effort").String(); level != "" {
		agent["reasoning_effort"] = level
		agent["reasoning_effort_level"] = level
		if level == "none" {
			agent["thinking_type"] = "disabled"
		}
	}
	run := map[string]any{"agent": agent}
	if len(rules) > 0 {
		run["base_render_context"] = map[string]any{"raw_rules": []any{map[string]any{"file_path": "SYSTEM_INSTRUCTIONS.md", "content": strings.Join(rules, "\n"), "rule_type": "always_apply"}}}
	}
	names := map[string]string{}
	var defs []any
	var labels, short []string
	for _, t := range traeSelectedTools(src) {
		fn := t.Get("function")
		name := fn.Get("name").String()
		if name == "" {
			continue
		}
		safe := name
		if strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" || len(name) > 48 {
			safe = fmt.Sprintf("tool_%x", sha256.Sum256([]byte(name)))[:30]
		}
		label := "mcp_codex_" + safe
		if names[label] != "" || names[safe] != "" {
			return nil, nil, fmt.Errorf("trae v5: ambiguous tool name")
		}
		names[label] = name
		names[safe] = name
		schema := fn.Get("parameters").String()
		if schema == "" {
			schema = `{"type":"object","properties":{}}`
		}
		defs = append(defs, map[string]any{"name": safe, "label": safe, "full_label": label, "description": fn.Get("description").String(), "input_schema": schema})
		labels = append(labels, label)
		short = append(short, safe)
	}
	if len(defs) > 0 {
		run["capabilities"] = map[string]any{"available_tool_list": labels, "mcp_tool_names": map[string]any{"codex": short}, "mcp_tools": []any{map[string]any{"server_name": "codex", "server_label": "codex", "defer_loading": false, "tools": defs}}}
	}
	doc := ojson.NewDocString(`{"history_id_list":[]}`)
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	_ = doc.Set("turn", map[string]string{"session_id": id, "conversation_id": id, "user_message_id": uuid.NewString(), "agent_run_id": uuid.NewString()})
	_ = doc.Set("input.user_message.messages", []any{map[string]string{"type": "text", "text_content": text}})
	_ = doc.Set("run_context", run)
	return doc, names, nil
}

// SOLO accepts user-provided inline images. Never fetch arbitrary remote URLs.
func traeContentParts(role string, content ojson.Result, remaining *int) ([]any, error) {
	var parts []any
	if !content.IsArray() {
		if content.Type == ojson.String {
			parts = append(parts, map[string]string{"type": "text", "text": content.String()})
		}
		return parts, nil
	}
	for _, part := range content.Array() {
		switch part.Get("type").String() {
		case "text":
			parts = append(parts, map[string]string{"type": "text", "text": part.Get("text").String()})
		case "image_url":
			url := part.Get("image_url.url").String()
			header, data, _ := strings.Cut(url, ",")
			switch header {
			case "data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64", "data:image/gif;base64":
			default:
				return nil, fmt.Errorf("trae: expected inline PNG, JPEG, WebP or GIF")
			}
			limit := min(*remaining, 5<<20)
			if role != "user" || data == "" || len(data) > 4*((limit+2)/3) {
				return nil, fmt.Errorf("trae: expected a user image within 5 MiB per image and 10 MiB per request")
			}
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil || len(decoded) == 0 || len(decoded) > limit {
				return nil, fmt.Errorf("trae: invalid or oversized image")
			}
			*remaining -= len(decoded)
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}})
		default:
			return nil, fmt.Errorf("trae: unsupported content part")
		}
	}
	return parts, nil
}
