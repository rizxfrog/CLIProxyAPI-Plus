package helps

import (
	"errors"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// TraeTaskEvents collects local tool arguments across task updates. Cloud
// actions, sub-agents and other MCP servers never become downstream calls.
type TraeTaskEvents struct {
	labels map[string]string
	calls  []*traeTaskCall
}

type traeTaskCall struct {
	id, name  string
	args      map[string]any
	fragments strings.Builder
}

func NewTraeTaskEvents(body *ojson.Doc) *TraeTaskEvents {
	s := &TraeTaskEvents{labels: make(map[string]string)}
	declared := make(map[string]bool)
	for _, name := range body.Get("mcp_tool_name.client").Array() {
		declared[name.String()] = true
	}
	for _, server := range body.Get("mcp_tool_list").Array() {
		if server.Get("server_name").String() != "client" {
			continue
		}
		for _, tool := range server.Get("tools").Array() {
			name := tool.Get("name").String()
			if name != "" && declared[name] {
				s.labels[name] = name
				if label := tool.Get("full_label").String(); label != "" && !declared[label] {
					s.labels[label] = name
				}
			}
		}
	}
	return s
}

func (s *TraeTaskEvents) Handle(event string, raw map[string]any) (string, map[string]any, error) {
	switch event {
	case "thought":
		return "output", map[string]any{"response": raw["thought"], "reasoning_content": raw["reasoning_content"]}, nil
	case "message", "output":
		text := raw["response"]
		if text == nil {
			text = raw["content"]
		}
		return "output", map[string]any{"response": text, "reasoning_content": raw["reasoning_content"]}, nil
	case "tool_call":
		if raw["require_local_execution"] != false {
			return "", nil, s.add(raw)
		}
	case "turn_completion", "done", "chat_done":
		var calls []any
		for _, c := range s.calls {
			name, args, err := c.resolve(s.labels)
			if err != nil {
				return "", nil, err
			}
			if name != "" {
				calls = append(calls, map[string]any{"id": c.id, "function": map[string]any{"name": name, "arguments": args}})
			}
		}
		finish := "stop"
		switch traeTaskString(raw, "finish_reason", "stop_reason") {
		case "max_tokens", "length":
			finish = "length"
		case "content_filter":
			finish = "content_filter"
		}
		return "done", map[string]any{"tool_calls": calls, "finish_reason": finish}, nil
	}
	return "", nil, nil
}

func traeTaskString(data map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := data[key].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func (s *TraeTaskEvents) add(raw map[string]any) error {
	id := traeTaskString(raw, "toolcall_id", "tool_call_id", "toolCallId")
	name := traeTaskString(raw, "tool_name", "name")
	if name == "" && id == "" {
		return errors.New("trae: unidentified task tool call")
	}
	var c *traeTaskCall
	for _, call := range s.calls {
		if call.id == id && (id != "" || call.name == name) {
			c = call
			break
		}
	}
	if c == nil {
		c = &traeTaskCall{id: id, name: name, args: make(map[string]any)}
		s.calls = append(s.calls, c)
	} else if name != "" {
		if c.name != "" && c.name != name {
			return errors.New("trae: conflicting task tool names")
		}
		c.name = name
	}
	piece := raw["arguments"]
	if piece == nil {
		piece = raw["args"]
	}
	if piece == nil || piece == "" {
		return nil
	}
	args, ok := piece.(map[string]any)
	if !ok {
		part, text := piece.(string)
		if !text || c.fragments.Len()+len(part) > 16<<20 {
			return errors.New("trae: invalid task tool arguments")
		}
		c.fragments.WriteString(part)
		if json.Unmarshal([]byte(c.fragments.String()), &args) != nil || args == nil {
			return nil
		}
		c.fragments.Reset()
	}
	for key, value := range args {
		if v, ok := value.(string); ok {
			if prev, exists := c.args[key].(string); exists && !strings.HasPrefix(v, prev) {
				value = prev + v
			}
		}
		c.args[key] = value
	}
	return nil
}

func (c *traeTaskCall) resolve(labels map[string]string) (string, map[string]any, error) {
	name, args := c.name, c.args
	if name != "run_mcp" && traeTaskReserved(name) {
		return "", nil, nil
	}
	if c.fragments.Len() != 0 {
		return "", nil, errors.New("trae: incomplete task tool arguments")
	}
	if name == "run_mcp" {
		if server := args["server_name"]; server != nil && server != "" && server != "client" {
			return "", nil, nil
		}
		name = traeTaskString(args, "tool_name", "name")
		inner := args["args"]
		if inner == nil {
			inner = args["arguments"]
		}
		switch value := inner.(type) {
		case nil:
			args = map[string]any{}
		case map[string]any:
			args = value
		case string:
			args = nil
			if json.Unmarshal([]byte(value), &args) != nil || args == nil {
				return "", nil, errors.New("trae: invalid MCP arguments")
			}
		default:
			return "", nil, errors.New("trae: invalid MCP arguments")
		}
	}
	canonical := labels[name]
	if canonical == "" {
		canonical = labels[strings.TrimPrefix(name, "client_")]
	}
	return canonical, args, nil
}
