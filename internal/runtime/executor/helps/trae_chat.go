package helps

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
)

// TraeChatBody builds the SOLO chat request document before applying user
// payload rules. The wire shape matches the OFM TRAE channel: OpenAI messages
// are normalized to content blocks, assistant tool calls carry function_call,
// tool schemas serialize parameters to a JSON string, and the route supplies
// the chat function, raw chat model name and context budget.
func TraeChatBody(src *ojson.Doc, identity trae.AgentHeaders, headers http.Header, route trae.ModelRoute) (*ojson.Doc, error) {
	if route.ModelID == "" {
		return nil, fmt.Errorf("trae: model is required")
	}
	messages := src.Get("messages").Array()
	if len(messages) == 0 {
		return nil, fmt.Errorf("trae: messages are required")
	}
	turns, errMessages := traeSOLOMessages(messages, route.Multimodal)
	if errMessages != nil {
		return nil, errMessages
	}
	if len(turns) == 0 {
		return nil, fmt.Errorf("trae: empty conversation")
	}
	maxTokens := route.MaxOutputTokens
	for _, key := range []string{"max_completion_tokens", "max_tokens"} {
		if n := src.Get(key); n.Exists() {
			if n.Int() <= 0 {
				return nil, fmt.Errorf("trae: invalid %s", key)
			}
			maxTokens = min(maxTokens, int(n.Int()))
			break
		}
	}
	doc := ojson.NewDocString(`{"stream":true}`)
	if err := doc.Set("model", route.ModelID); err != nil {
		return nil, err
	}
	if err := doc.Set("config_name", route.ModelID); err != nil {
		return nil, err
	}
	if err := doc.Set("function", route.Function); err != nil {
		return nil, err
	}
	if err := doc.Set("messages", turns); err != nil {
		return nil, err
	}
	if err := doc.Set("max_tokens", maxTokens); err != nil {
		return nil, err
	}
	if err := doc.Set("context_window_size", route.ContextWindow); err != nil {
		return nil, err
	}
	if err := doc.Set("prompt_max_tokens", route.ContextWindow-maxTokens); err != nil {
		return nil, err
	}
	if route.MaxMode {
		if err := doc.SetRaw("model_auto_selection", `{"strategy":"max","fallback_to_advance_model":null,"entitlement_id":null}`); err != nil {
			return nil, err
		}
		if err := doc.Set("model_selection_strategy", "max"); err != nil {
			return nil, err
		}
		if err := doc.Set("mode_type", 1); err != nil {
			return nil, err
		}
	}
	if temperature := src.Get("temperature"); temperature.Type == ojson.Number {
		if err := doc.SetRaw("temperature", temperature.Raw); err != nil {
			return nil, err
		}
	}
	if stop := traeStopValues(src.Get("stop")); len(stop) > 0 {
		if err := doc.Set("stop", stop); err != nil {
			return nil, err
		}
	}
	if effort := strings.TrimSpace(src.Get("reasoning_effort").String()); effort != "" {
		if err := doc.Set("reasoning_effort", effort); err != nil {
			return nil, err
		}
	}
	if tools, choice := traeSOLOTools(src); len(tools) > 0 {
		if err := doc.Set("tools", tools); err != nil {
			return nil, err
		}
		if choice != "" {
			if err := doc.Set("tool_choice", choice); err != nil {
				return nil, err
			}
		}
	}
	if id := trae.ConversationID(identity, traeSessionCandidate(src, headers)); id != "" {
		if err := doc.Set("session_id", id); err != nil {
			return nil, err
		}
		if route.RawModelName != "" {
			if err := doc.Set("conversation_id", id); err != nil {
				return nil, err
			}
		}
	}
	if route.RawModelName != "" {
		if err := doc.Set("model_name", route.RawModelName); err != nil {
			return nil, err
		}
		if err := doc.Set("config_source", 1); err != nil {
			return nil, err
		}
	}
	if doc.Len() > trae.MaxRequestBytes {
		if err := trimTraeImages(doc, turns, trae.MaxRequestBytes); err != nil {
			return nil, err
		}
	}
	return doc, nil
}

// Trim the oldest images before user payload rules. Final size validation
// after the rules is read-only, including for images inserted by the user.
func trimTraeImages(doc *ojson.Doc, turns []any, limit int) error {
	const omitted = `{"type":"text","text":"[image omitted: TRAE request size limit]"}`
	for i, turn := range turns {
		parts, _ := turn.(map[string]any)["content"].([]any)
		for j, part := range parts {
			block, _ := part.(map[string]any)
			if block["type"] != "image_url" {
				continue
			}
			path := fmt.Sprintf("messages.%d.content.%d", i, j)
			if len(doc.Get(path).Raw) <= len(omitted) {
				continue
			}
			if err := doc.SetRaw(path, omitted); err != nil {
				return err
			}
			if doc.Len() <= limit {
				return nil
			}
		}
	}
	return nil
}

func traeSessionCandidate(src *ojson.Doc, headers http.Header) string {
	session := strings.TrimSpace(src.Get("session_id").String())
	if session == "" && headers != nil {
		session = strings.TrimSpace(headers.Get("Session-Id"))
	}
	if session == "" && headers != nil {
		session = strings.TrimSpace(headers.Get("X-Session-Id"))
	}
	if session == "" {
		session = strings.TrimSpace(src.Get("prompt_cache_key").String())
	}
	return session
}

// traeStopValues converts the OpenAI stop field into the upstream list shape.
func traeStopValues(stop ojson.Result) []string {
	switch {
	case stop.IsArray():
		out := make([]string, 0, len(stop.Array()))
		for _, item := range stop.Array() {
			if text := item.String(); text != "" {
				out = append(out, text)
			}
		}
		return out
	case stop.Type == ojson.String && stop.String() != "":
		return []string{stop.String()}
	default:
		return nil
	}
}

// traeSOLOMessages converts OpenAI messages into the SOLO wire format. Tool
// calls and results are paired: orphan calls or results are dropped because the
// upstream rejects the whole conversation when pairing is broken.
func traeSOLOMessages(messages []ojson.Result, multimodal bool) ([]any, error) {
	remaining := 10 << 20
	resultIDs := make(map[string]bool)
	for _, m := range messages {
		if strings.EqualFold(m.Get("role").String(), "tool") {
			if id := strings.TrimSpace(m.Get("tool_call_id").String()); id != "" {
				resultIDs[id] = true
			}
		}
	}
	keepCallIDs := make(map[string]bool)
	for _, m := range messages {
		if !strings.EqualFold(m.Get("role").String(), "assistant") {
			continue
		}
		_, usable := traeAssistantCalls(m, nil)
		if len(usable) == 0 {
			continue
		}
		allMatched := true
		for _, call := range usable {
			if call.id == "" || !resultIDs[call.id] {
				allMatched = false
				break
			}
		}
		if !allMatched {
			continue
		}
		for _, call := range usable {
			keepCallIDs[call.id] = true
		}
	}

	wire := make([]any, 0, len(messages))
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Get("role").String()))
		if role == "developer" {
			role = "system"
		}
		switch role {
		case "assistant":
			text := traeFlattenContent(m.Get("content"))
			calls := traeKeptCalls(m, keepCallIDs)
			if text == "" && len(calls) == 0 {
				continue
			}
			msg := map[string]any{"role": "assistant"}
			if text == "" {
				msg["content"] = nil
			} else {
				msg["content"] = text
			}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
			}
			wire = append(wire, msg)
		case "system":
			wire = append(wire, map[string]any{"role": "system", "content": traeFlattenContent(m.Get("content"))})
		case "tool":
			id := strings.TrimSpace(m.Get("tool_call_id").String())
			if id == "" || !keepCallIDs[id] {
				continue
			}
			text := traeFlattenContent(m.Get("content"))
			if text == "" {
				text = "(no output)"
			}
			wire = append(wire, map[string]any{"role": "tool", "tool_call_id": id, "content": text})
		default:
			content, ok, errContent := traeUserContent(m.Get("content"), &remaining, multimodal)
			if errContent != nil {
				return nil, errContent
			}
			if !ok {
				continue
			}
			wire = append(wire, map[string]any{"role": "user", "content": content})
		}
	}

	for i, item := range wire {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if msg["role"] == "assistant" {
			if calls, ok := msg["tool_calls"].([]any); ok {
				kept := make([]any, 0, len(calls))
				for _, call := range calls {
					cm, ok := call.(map[string]any)
					if !ok {
						continue
					}
					if fn, ok := cm["function"].(map[string]any); ok {
						cm["function_call"] = fn
						delete(cm, "function")
					}
					fc, _ := cm["function_call"].(map[string]any)
					name, _ := fc["name"].(string)
					if strings.TrimSpace(name) == "" {
						continue
					}
					kept = append(kept, cm)
				}
				if len(kept) > 0 {
					msg["tool_calls"] = kept
				} else {
					delete(msg, "tool_calls")
				}
			}
		}
		switch content := msg["content"].(type) {
		case nil:
			// Pure tool_calls assistant messages keep a null content.
		case string:
			msg["content"] = []any{map[string]any{"type": "text", "text": content}}
		case []any:
			blocks := make([]any, 0, len(content))
			for _, part := range content {
				switch pv := part.(type) {
				case string:
					blocks = append(blocks, map[string]any{"type": "text", "text": pv})
				case map[string]any:
					if typ, _ := pv["type"].(string); typ != "" {
						blocks = append(blocks, pv)
					}
				}
			}
			msg["content"] = blocks
		case map[string]any:
			if typ, _ := content["type"].(string); typ != "" {
				msg["content"] = []any{content}
			} else {
				msg["content"] = []any{map[string]any{"type": "text", "text": fmt.Sprint(content)}}
			}
		}
		wire[i] = msg
	}
	return wire, nil
}

type traeToolCall struct {
	id, name, args string
}

// traeAssistantCalls reads usable tool calls from an assistant message.
func traeAssistantCalls(m ojson.Result, keep map[string]bool) ([]map[string]any, []traeToolCall) {
	calls := m.Get("tool_calls").Array()
	built := make([]map[string]any, 0, len(calls))
	usable := make([]traeToolCall, 0, len(calls))
	for _, c := range calls {
		fn := c.Get("function")
		if !fn.Exists() {
			fn = c.Get("function_call")
		}
		name := strings.TrimSpace(fn.Get("name").String())
		id := strings.TrimSpace(c.Get("id").String())
		if name == "" {
			continue
		}
		if keep != nil && !keep[id] {
			continue
		}
		args := normalizeTraeArguments(fn.Get("arguments").String())
		call := traeToolCall{id: id, name: name, args: args}
		usable = append(usable, call)
		built = append(built, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
	}
	return built, usable
}

func traeKeptCalls(m ojson.Result, keep map[string]bool) []any {
	built, _ := traeAssistantCalls(m, keep)
	out := make([]any, 0, len(built))
	for _, call := range built {
		out = append(out, call)
	}
	return out
}

// normalizeTraeArguments keeps tool arguments a JSON object string. Truncated
// or non-object payloads become an empty object so the upstream accepts them.
func normalizeTraeArguments(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
		return trimmed
	}
	return "{}"
}

// traeFlattenContent concatenates the text parts of a message content value.
func traeFlattenContent(content ojson.Result) string {
	if content.Type == ojson.String {
		return content.String()
	}
	if content.IsArray() {
		var out strings.Builder
		for _, part := range content.Array() {
			if part.Type == ojson.String {
				out.WriteString(part.String())
				continue
			}
			if part.Get("type").String() == "text" {
				out.WriteString(part.Get("text").String())
			}
		}
		return out.String()
	}
	if content.IsObject() && content.Get("type").String() == "text" {
		return content.Get("text").String()
	}
	return ""
}

// traeUserContent converts a user message. Images must be inline data URLs;
// remote URLs are never fetched. A text-only message collapses to a string and
// the SOLO transform later wraps it into a text block.
func traeUserContent(content ojson.Result, remaining *int, multimodal bool) (any, bool, error) {
	if !content.IsArray() {
		text := traeFlattenContent(content)
		if text == "" {
			return nil, false, nil
		}
		return text, true, nil
	}
	var parts []any
	var texts strings.Builder
	sawImage := false
	for _, part := range content.Array() {
		switch part.Get("type").String() {
		case "text":
			txt := part.Get("text").String()
			texts.WriteString(txt)
			if txt != "" {
				parts = append(parts, map[string]any{"type": "text", "text": txt})
			}
		case "image_url":
			if !multimodal {
				return nil, false, fmt.Errorf("trae: model does not advertise image support")
			}
			url := part.Get("image_url.url").String()
			header, data, _ := strings.Cut(url, ",")
			switch header {
			case "data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64", "data:image/gif;base64":
			default:
				return nil, false, fmt.Errorf("trae: expected inline PNG, JPEG, WebP or GIF")
			}
			limit := min(*remaining, 5<<20)
			if data == "" || len(data) > 4*((limit+2)/3) {
				return nil, false, fmt.Errorf("trae: expected a user image within 5 MiB per image and 10 MiB per request")
			}
			decoded, errDecode := base64.StdEncoding.DecodeString(data)
			if errDecode != nil || len(decoded) == 0 || len(decoded) > limit {
				return nil, false, fmt.Errorf("trae: invalid or oversized image")
			}
			*remaining -= len(decoded)
			sawImage = true
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		default:
			return nil, false, fmt.Errorf("trae: unsupported content part")
		}
	}
	if !sawImage {
		if texts.Len() == 0 {
			return nil, false, nil
		}
		return texts.String(), true, nil
	}
	return parts, true, nil
}

// traeSOLOTools normalizes tool definitions and tool_choice. The upstream
// requires function.parameters to be a JSON string, and tool_choice must be a
// plain string or omitted.
func traeSOLOTools(src *ojson.Doc) ([]any, string) {
	rawTools := src.Get("tools")
	choice := ""
	choiceName := ""
	choiceResult := src.Get("tool_choice")
	suppress := false
	switch {
	case choiceResult.Type == ojson.String:
		value := strings.TrimSpace(choiceResult.String())
		if strings.EqualFold(value, "none") {
			suppress = true
		} else if value != "" {
			choice = value
			if value != "auto" && value != "required" {
				choiceName = value
			}
		}
	case choiceResult.IsObject():
		typ := strings.ToLower(strings.TrimSpace(choiceResult.Get("type").String()))
		switch typ {
		case "none":
			suppress = true
		case "auto", "required":
			choice = typ
		case "function":
			name := strings.TrimSpace(choiceResult.Get("function.name").String())
			if name == "" {
				name = strings.TrimSpace(choiceResult.Get("name").String())
			}
			if name != "" {
				choice = name
				choiceName = name
			} else {
				choice = "auto"
			}
		}
	}
	if suppress || !rawTools.IsArray() || len(rawTools.Array()) == 0 {
		return nil, ""
	}
	out := make([]any, 0, len(rawTools.Array()))
	droppedChoice := false
	for _, tool := range rawTools.Array() {
		if !tool.IsObject() {
			continue
		}
		fn := tool.Get("function")
		if !fn.IsObject() {
			continue
		}
		name := strings.TrimSpace(fn.Get("name").String())
		if name == "" {
			continue
		}
		function := map[string]any{"name": name}
		if description := fn.Get("description").String(); description != "" {
			function["description"] = description
		}
		params := fn.Get("parameters")
		if params.Exists() && params.Type != ojson.Null {
			if params.IsArray() {
				if choiceName == name {
					droppedChoice = true
				}
				continue
			}
			if params.Type == ojson.String {
				function["parameters"] = params.String()
			} else {
				function["parameters"] = params.Raw
			}
		}
		out = append(out, map[string]any{"type": "function", "function": function})
	}
	if len(out) == 0 {
		return nil, ""
	}
	if droppedChoice && choice != "required" && choice != "auto" && choiceName != "" {
		found := false
		for _, tool := range out {
			tm, _ := tool.(map[string]any)
			fm, _ := tm["function"].(map[string]any)
			if name, _ := fm["name"].(string); name == choiceName {
				found = true
				break
			}
		}
		if !found {
			choice = ""
		}
	}
	return out, choice
}
