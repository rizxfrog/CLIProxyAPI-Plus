package helps

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// TraeV5Events follows one top-level turn, including its native ToolSearch
// rounds. Results is populated only when Handle returns "continue".
type TraeV5Events struct {
	ContextID  string
	HistoryIDs []string
	Results    []any

	tools map[string]*TraeClientTool
	calls []*traeV5Call
	usage map[string]any
}

type traeV5Call struct {
	id, name string
	index    int64
	invalid  bool
	args     strings.Builder
}

// NewTraeV5Events reads the declarations actually sent, after payload rules.
// available_tool_list alone is not permission to execute a client function.
func NewTraeV5Events(body *ojson.Doc) *TraeV5Events {
	s := &TraeV5Events{ContextID: body.Get("context_id").String(), HistoryIDs: []string{}}
	for _, id := range body.Get("history_id_list").Array() {
		s.HistoryIDs = append(s.HistoryIDs, id.String())
	}
	capabilities := body.Get("run_context.capabilities")
	names := capabilities.Get("mcp_tool_names")
	if names.Exists() {
		for _, name := range names.Get("client").Array() {
			if s.tools == nil {
				s.tools = make(map[string]*TraeClientTool)
			}
			s.tools[name.String()] = nil
		}
	}
	for _, server := range capabilities.Get("mcp_tools").Array() {
		if name := server.Get("server_name").String(); name != "" && name != "client" {
			continue
		}
		for _, tool := range server.Get("tools").Array() {
			name := strings.TrimSpace(tool.Get("name").String())
			if _, offered := s.tools[name]; name == "" || names.Exists() && !offered {
				continue
			}
			if s.tools == nil {
				s.tools = make(map[string]*TraeClientTool)
			}
			s.tools[name] = &TraeClientTool{Name: name, Description: tool.Get("description").String(), Schema: tool.Get("input_schema").String()}
		}
	}
	return s
}

// Declares reports whether the final V5 request declares this exact client function.
func (s *TraeV5Events) Declares(name string) bool {
	return s.tools[name] != nil
}

// Handle returns a single dispatch event. Calls are only safe to expose on
// "done", once all argument fragments and the finish reason are known.
func (s *TraeV5Events) Handle(event string, raw map[string]any) (kind string, data map[string]any, err error) {
	if parent := raw["parent_agent_run_id"]; parent != nil && parent != "" {
		return "", nil, nil
	}
	s.Results = nil
	if event == "" {
		event, _ = raw["event"].(string)
		if event == "" {
			event, _ = raw["type"].(string)
		}
	}
	if event == "error" || traeV5Failure(raw) {
		if raw["message"] == nil {
			if msg, ok := raw["msg"].(string); ok {
				raw["message"] = msg
			} else if text, ok := raw["error"].(string); ok {
				raw["message"] = text
			}
		}
		if s.usage != nil && raw["usage"] == nil {
			raw["usage"] = s.usage
		}
		return "error", raw, nil
	}
	switch event {
	case "context_config":
		if s.ContextID == "" {
			s.ContextID, _ = raw["context_id"].(string)
		}
	case "history":
		history, _ := raw["history"].(map[string]any)
		replaced, ok := raw["replaces_history_ids"].([]any)
		if !ok {
			replaced, _ = history["replaces_history_ids"].([]any)
		}
		for _, old := range replaced {
			id, _ := old.(string)
			if i := slices.Index(s.HistoryIDs, id); i >= 0 {
				s.HistoryIDs = slices.Delete(s.HistoryIDs, i, i+1)
			}
		}
		if id, _ := history["history_id"].(string); id != "" && !slices.Contains(s.HistoryIDs, id) {
			s.HistoryIDs = append(s.HistoryIDs, id)
		}
	case "output_text_delta", "reasoning_delta":
		if delta, _ := raw["delta"].(string); delta != "" {
			field := "response"
			if event == "reasoning_delta" {
				field = "reasoning_content"
			}
			return "output", map[string]any{field: delta}, nil
		}
	case "tool_call_delta":
		if len(s.tools) != 0 {
			s.addCall(raw)
		}
	case "token_usage":
		s.addUsage(raw)
		if s.usage != nil {
			return "output", map[string]any{"usage": s.usage}, nil
		}
	case "request_completion":
		if u, ok := raw["usage"].(map[string]any); ok && s.usage == nil {
			s.addUsage(u)
		}
		data = make(map[string]any)
		if s.usage != nil {
			data["usage"] = s.usage
		}
		if status, _ := raw["status"].(string); status != "" && status != "completed" {
			data["code"] = "V5_" + strings.ToUpper(status)
			if status == "compaction_required" {
				data["code"] = int64(4026)
			}
			data["message"] = "Trae v5 turn ended as " + status
			return "error", data, nil
		}
		finish, _ := raw["finish_reason"].(string)
		if finish == "" {
			finish, _ = raw["stop_reason"].(string)
		}
		if finish == "" {
			finish = "stop"
		}
		return s.complete(finish, data)
	}
	return "", nil, nil
}

func traeV5Failure(raw map[string]any) bool {
	if v := raw["error"]; v != nil && v != false && v != "" {
		return true
	}
	if meta, ok := raw["ResponseMetadata"].(map[string]any); ok && meta["Error"] != nil {
		return true
	}
	for _, field := range []string{"code", "Code"} {
		if code := raw[field]; code != nil {
			switch fmt.Sprint(code) {
			case "", "0", "200":
			default:
				return true
			}
		}
	}
	return false
}

func traeV5Count(value any) int64 {
	if n, ok := value.(float64); ok {
		if n >= 0 && n < 1<<53 && n == float64(int64(n)) {
			return int64(n)
		}
	} else if value != nil {
		if n, err := strconv.ParseUint(fmt.Sprint(value), 10, 53); err == nil {
			return int64(n)
		}
	}
	return -1
}

// Later rounds include the original prompt again. Only their generated
// tokens are additional; cache measurements belong to the first prompt.
func (s *TraeV5Events) addUsage(raw map[string]any) {
	prompt := traeV5Count(raw["prompt_tokens"])
	completion := traeV5Count(raw["completion_tokens"])
	if prompt < 0 && completion < 0 {
		return
	}
	if s.usage == nil {
		s.usage = map[string]any{"prompt_tokens": max(prompt, 0)}
		for _, key := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
			if n := traeV5Count(raw[key]); n > 0 {
				s.usage[key] = n
			}
		}
	}
	generated, _ := s.usage["completion_tokens"].(int64)
	generated += max(completion, 0)
	s.usage["completion_tokens"] = generated
	s.usage["total_tokens"] = s.usage["prompt_tokens"].(int64) + generated
	if n := traeV5Count(raw["reasoning_tokens"]); n > 0 {
		prior, _ := s.usage["reasoning_tokens"].(int64)
		s.usage["reasoning_tokens"] = prior + n
	}
}

func (s *TraeV5Events) addCall(raw map[string]any) {
	id, _ := raw["tool_call_id"].(string)
	alt, _ := raw["id"].(string)
	if id == "" {
		id = alt
	}
	index := traeV5Count(raw["index"])
	if id == "" && index < 0 {
		return
	}
	var call *traeV5Call
	for _, c := range s.calls {
		if id != "" && c.id == id || index >= 0 && c.index == index {
			if call != nil {
				call.invalid, c.invalid = true, true
				return
			}
			call = c
		}
	}
	if call == nil {
		call = &traeV5Call{index: -1}
		s.calls = append(s.calls, call)
	}
	name, _ := raw["tool_name"].(string)
	target, _ := raw["execution_target"].(string)
	if raw["require_local_execution"] == false || strings.EqualFold(target, "server") || strings.EqualFold(target, "cloud") ||
		call.invalid || alt != "" && alt != id || id != "" && call.id != "" && call.id != id ||
		raw["index"] != nil && (index < 0 || call.index >= 0 && index != call.index) ||
		name != "" && call.name != "" && name != call.name {
		call.invalid = true
		return
	}
	if id != "" {
		call.id = id
	}
	if index >= 0 {
		call.index = index
	}
	if name != "" {
		call.name = name
	}
	piece := raw["arguments_delta"]
	if piece == nil {
		piece = raw["arguments"]
	}
	switch v := piece.(type) {
	case string:
		call.args.WriteString(v)
	case map[string]any:
		b, err := json.Marshal(v)
		call.invalid = err != nil
		call.args.Write(b)
	case nil:
	default:
		call.invalid = true
	}
}

// V5 sends either a single JSON text split anywhere or a sequence of sparse
// object patches. Never turn a truncated suffix into a runnable partial call.
func traeV5Arguments(text string) map[string]any {
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var args map[string]any
	for {
		var patch map[string]any
		err := d.Decode(&patch)
		if err == io.EOF {
			return args
		}
		if err != nil || patch == nil {
			return nil
		}
		if args == nil {
			args = patch
		} else {
			for key, value := range patch {
				args[key] = mergeTraeV5Value(args[key], value)
			}
		}
	}
}

func mergeTraeV5Value(old, delta any) any {
	switch v := delta.(type) {
	case nil:
		return old
	case string:
		if prev, ok := old.(string); ok && !strings.HasPrefix(v, prev) {
			return prev + v
		}
	case map[string]any:
		if len(v) == 0 && old != nil {
			return old
		}
		if prev, ok := old.(map[string]any); ok {
			for k, x := range v {
				prev[k] = mergeTraeV5Value(prev[k], x)
			}
			return prev
		}
	case []any:
		if prev, ok := old.([]any); ok {
			for i := range min(len(prev), len(v)) {
				prev[i] = mergeTraeV5Value(prev[i], v[i])
			}
			if len(v) > len(prev) {
				prev = append(prev, v[len(prev):]...)
			}
			return prev
		}
	}
	return delta
}

// A client can itself declare ToolSearch or DeferExecuteTool. Arguments
// specific to Trae's wrapper distinguish discovery from the client's tool.
func (t *TraeClientTool) owns(args map[string]any, keys ...string) bool {
	if t == nil {
		return false
	}
	for _, k := range keys {
		if _, ok := args[k]; ok && !ojson.NewDocString(t.Schema).Get("properties."+k).Exists() {
			return false
		}
	}
	return true
}

func traeV5Value(args map[string]any, keys ...string) any {
	for _, k := range keys {
		if v := args[k]; v != nil {
			return v
		}
	}
	return nil
}

func (s *TraeV5Events) complete(finish string, data map[string]any) (string, map[string]any, error) {
	data["finish_reason"] = finish
	if finish != "tool_calls" && finish != "stop" {
		return "done", data, nil
	}
	var calls, results []any
	// Compact sparse upstream indices after filtering. Calls with an ID
	// but no index retain arrival order among themselves.
	slices.SortStableFunc(s.calls, func(a, b *traeV5Call) int {
		return cmp.Compare(a.index, b.index)
	})
	for _, c := range s.calls {
		if c.invalid || c.name == "" {
			continue
		}
		args := traeV5Arguments(c.args.String())
		if args == nil {
			continue
		}
		name := c.name
		tool := s.tools[name]
		if name == "DeferExecuteTool" && !tool.owns(args, "toolName", "tool_name", "name") {
			name, _ = traeV5Value(args, "toolName", "tool_name", "name").(string)
			tool = s.tools[name]
			switch v := traeV5Value(args, "params", "arguments", "input", "args").(type) {
			case nil:
				args = map[string]any{}
			case map[string]any:
				args = v
			case string:
				args = traeV5Arguments(v)
				if args == nil {
					continue
				}
			default:
				continue
			}
		}
		if name == "ToolSearch" && !tool.owns(args, "tool_names", "names", "tool_name") {
			if c.id != "" && finish == "tool_calls" {
				if content := s.search(args); content != "" {
					results = append(results, map[string]any{"tool_call_id": c.id, "tool_name": c.name, "status": "success", "content": content, "is_truncated": false})
				}
			}
			continue
		}
		if tool == nil {
			continue
		}
		encoded, err := json.Marshal(args)
		if err != nil {
			return "", nil, fmt.Errorf("trae: encode tool arguments: %w", err)
		}
		calls = append(calls, map[string]any{
			"index": int64(len(calls)), "id": c.id, "type": "function",
			"function": map[string]any{"name": tool.Name, "arguments": string(encoded)},
		})
	}
	s.calls = nil
	if len(calls) != 0 {
		data["tool_calls"] = calls
		data["finish_reason"] = "tool_calls"
	} else if len(results) != 0 {
		if s.ContextID == "" {
			return "", nil, errors.New("trae: missing context_id for ToolSearch continuation")
		}
		s.Results = results
		return "continue", nil, nil
	} else {
		data["finish_reason"] = "stop"
	}
	return "done", data, nil
}

func (s *TraeV5Events) search(args map[string]any) string {
	var names []any
	switch v := traeV5Value(args, "tool_names", "names", "tool_name", "query").(type) {
	case []any:
		names = v
	case string:
		names = []any{v}
	}
	var selected []*TraeClientTool
	for _, value := range names {
		name, _ := value.(string)
		if t := s.tools[name]; t != nil && !slices.Contains(selected, t) {
			selected = append(selected, t)
		}
	}
	if len(selected) == 0 {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Found %d tool(s). Use DeferExecuteTool to invoke them.", len(selected))
	for _, t := range selected {
		fmt.Fprintf(&out, "\n\n## %s\n%s\n\nParameters:\n```json\n%s\n```", t.Name, t.Description, t.Schema)
	}
	return out.String()
}
