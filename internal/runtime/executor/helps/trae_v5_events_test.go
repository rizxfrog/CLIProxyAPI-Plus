package helps

import (
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func traeV5EventFixture() *TraeV5Events {
	return NewTraeV5Events(ojson.NewDocString(`{
		"history_id_list":["old"],
		"run_context":{"capabilities":{
			"mcp_tool_names":{"client":["read","plot","ToolSearch"]},
			"mcp_tools":[{"server_name":"client","tools":[
				{"name":"read","description":"Read one document","input_schema":"{\"properties\":{\"path\":{\"type\":\"string\"}}}"},
				{"name":"plot","description":"Plot points","input_schema":"{\"type\":\"object\"}"},
				{"name":"filtered","description":"not offered"},
				{"name":"ToolSearch","input_schema":"{\"properties\":{\"query\":{\"type\":\"string\"}}}"}
			]}]
		}}
	}`))
}

func traeV5Expect(t *testing.T, s *TraeV5Events, event string, raw map[string]any, want string) map[string]any {
	t.Helper()
	kind, data, err := s.Handle(event, raw)
	if err != nil || kind != want {
		t.Fatalf("%s: got %q, %v, %v; want %q", event, kind, data, err, want)
	}
	return data
}

func TestTraeV5EventsIgnoreSubagentsAndKeepExamplesAsText(t *testing.T) {
	s := traeV5EventFixture()
	for _, event := range []string{"context_config", "history", "output_text_delta", "reasoning_delta", "tool_call_delta", "token_usage", "error", "request_completion"} {
		traeV5Expect(t, s, event, map[string]any{
			"parent_agent_run_id": "nested", "context_id": "other", "history": map[string]any{"history_id": "other"},
			"delta": "private", "tool_name": "read", "tool_call_id": "nested", "arguments_delta": `{}`, "completion_tokens": 111,
		}, "")
	}
	if got := traeV5Expect(t, s, "reasoning_delta", map[string]any{"delta": "step"}, "output"); got["reasoning_content"] != "step" {
		t.Fatalf("reasoning = %v", got)
	}
	example := "```\nDeferExecuteTool({\"toolName\":\"read\",\"params\":{}})\n```\nToolSearch({\"tool_names\":[\"plot\"]})\n4011"
	if got := traeV5Expect(t, s, "output_text_delta", map[string]any{"delta": example}, "output"); got["response"] != example {
		t.Fatalf("text = %v", got)
	}
	done := traeV5Expect(t, s, "request_completion", map[string]any{"status": "completed"}, "done")
	if done["finish_reason"] != "stop" || done["tool_calls"] != nil || done["usage"] != nil || s.ContextID != "" || !slices.Equal(s.HistoryIDs, []string{"old"}) {
		t.Fatalf("unexpected outer state: %v, context %q, history %v", done, s.ContextID, s.HistoryIDs)
	}
}

func TestTraeV5EventsDiscoveryAndUsage(t *testing.T) {
	s := traeV5EventFixture()
	traeV5Expect(t, s, "context_config", map[string]any{"context_id": "ctx"}, "")
	for _, id := range []string{"keep", "keep", "replace"} {
		traeV5Expect(t, s, "history", map[string]any{"history": map[string]any{"history_id": id}}, "")
	}
	traeV5Expect(t, s, "history", map[string]any{"history": map[string]any{"history_id": "new", "replaces_history_ids": []any{"old"}}}, "")
	traeV5Expect(t, s, "history", map[string]any{"history": map[string]any{"history_id": "tail"}, "replaces_history_ids": []any{"replace"}}, "")
	for _, piece := range []string{`{"tool_names":["read"]}`, `{"tool_names":["","plot","filtered","read"]}`} {
		traeV5Expect(t, s, "tool_call_delta", map[string]any{"tool_name": "ToolSearch", "tool_call_id": "search", "arguments_delta": piece}, "")
	}
	traeV5Expect(t, s, "token_usage", map[string]any{"prompt_tokens": 20, "completion_tokens": 3, "cache_read_input_tokens": 10, "reasoning_tokens": 2}, "output")
	traeV5Expect(t, s, "request_completion", map[string]any{"finish_reason": "tool_calls"}, "continue")
	if s.ContextID != "ctx" || !slices.Equal(s.HistoryIDs, []string{"keep", "new", "tail"}) || len(s.Results) != 1 {
		t.Fatalf("continuation: context %q, history %v, results %v", s.ContextID, s.HistoryIDs, s.Results)
	}
	result := s.Results[0].(map[string]any)
	content := result["content"].(string)
	if result["tool_call_id"] != "search" || result["tool_name"] != "ToolSearch" || result["status"] != "success" || result["is_truncated"] != false ||
		strings.Count(content, "## read\n") != 1 || !strings.Contains(content, `"path"`) || !strings.Contains(content, "Plot points") || strings.Contains(content, "filtered") {
		t.Fatalf("discovery result = %v", result)
	}
	traeV5Expect(t, s, "token_usage", map[string]any{"prompt_tokens": 39, "completion_tokens": 5, "cache_read_input_tokens": 24, "reasoning_tokens": 1}, "output")
	traeV5Expect(t, s, "output_text_delta", map[string]any{"delta": "answer"}, "output")
	done := traeV5Expect(t, s, "request_completion", map[string]any{"stop_reason": "length"}, "done")
	u := done["usage"].(map[string]any)
	if done["finish_reason"] != "length" || len(s.Results) != 0 || u["prompt_tokens"] != int64(20) || u["completion_tokens"] != int64(8) ||
		u["total_tokens"] != int64(28) || u["reasoning_tokens"] != int64(3) || u["cache_read_input_tokens"] != int64(10) {
		t.Fatalf("final = %v", done)
	}
}

func TestTraeV5EventsOnlyCompletedDeclaredCalls(t *testing.T) {
	s := traeV5EventFixture()
	for _, delta := range []map[string]any{
		{"tool_call_id": "plot1", "index": 2, "tool_name": "DeferExecuteTool", "arguments_delta": `{"params":{"rows":[["na"],["a"]],"sizes":[1]}}`},
		{"tool_call_id": "read1", "index": 1, "tool_name": "read", "arguments_delta": `{"path":"fo`},
		{"tool_call_id": "plot1", "arguments_delta": `{"params":{"rows":[["me"],{},["b"]],"sizes":[null,2]},"toolName":"plot"}`},
		{"index": 1, "arguments_delta": `o","id":9007199254740993}`},
		{"tool_call_id": "bad1", "tool_name": "DeferExecuteTool", "arguments_delta": `{"toolName":"undeclared","params":{}}`},
		{"tool_call_id": "bad2", "tool_name": "read", "arguments_delta": `{"path":"ok"}{"path":`},
		{"tool_call_id": "bad3", "tool_name": "plot", "arguments_delta": `[]`},
		{"tool_call_id": "bad4", "tool_name": "filtered", "arguments_delta": `{}`},
		{"tool_call_id": "cloud", "tool_name": "read", "execution_target": "server", "arguments_delta": `{}`},
		{"tool_call_id": "bad5", "tool_name": "read", "arguments_delta": `{}`},
		{"tool_call_id": "bad5", "tool_name": "plot", "arguments_delta": `{}`},
		{"tool_call_id": "query", "index": 4, "tool_name": "ToolSearch", "arguments_delta": `{"query":"read"}`},
	} {
		traeV5Expect(t, s, "tool_call_delta", delta, "")
	}
	done := traeV5Expect(t, s, "request_completion", map[string]any{"finish_reason": "tool_calls"}, "done")
	calls, _ := done["tool_calls"].([]any)
	if done["finish_reason"] != "tool_calls" || len(calls) != 3 || len(s.Results) != 0 {
		t.Fatalf("final = %v", done)
	}
	for i, want := range []struct{ id, name string }{{"read1", "read"}, {"plot1", "plot"}, {"query", "ToolSearch"}} {
		call := calls[i].(map[string]any)
		fn := call["function"].(map[string]any)
		if call["index"] != int64(i) || call["id"] != want.id || fn["name"] != want.name {
			t.Fatalf("call %d = %v", i, call)
		}
		args := ojson.NewDocString(fn["arguments"].(string))
		switch i {
		case 0:
			if args.Get("path").String() != "foo" || args.Get("id").Raw != "9007199254740993" {
				t.Fatalf("read arguments = %s", args.String())
			}
		case 1:
			if args.Get("rows").Raw != `[["name"],["a"],["b"]]` || args.Get("sizes").Raw != `[1,2]` {
				t.Fatalf("sparse arguments = %s", args.String())
			}
		case 2:
			if args.Get("query").String() != "read" {
				t.Fatalf("client ToolSearch = %s", args.String())
			}
		}
	}
}

func TestTraeV5EventsClientOwnsDeferTool(t *testing.T) {
	s := NewTraeV5Events(ojson.NewDocString(`{"run_context":{"capabilities":{
		"mcp_tools":[{"server_name":"client","tools":[{"name":"DeferExecuteTool","input_schema":"{\"properties\":{\"toolName\":{},\"params\":{}}}"}]}]
	}}}`))
	traeV5Expect(t, s, "tool_call_delta", map[string]any{
		"tool_call_id": "defer1", "tool_name": "DeferExecuteTool", "arguments_delta": `{"toolName":"deferred_by_client","params":{}}`,
	}, "")
	done := traeV5Expect(t, s, "request_completion", map[string]any{"finish_reason": "tool_calls"}, "done")
	calls, _ := done["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("client wrapper was lost: %v", done)
	}
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "DeferExecuteTool" || !strings.Contains(fn["arguments"].(string), `"toolName":"deferred_by_client"`) {
		t.Fatalf("client wrapper was unwrapped: %v", fn)
	}
}

func TestTraeV5EventsDoNotResumeInvalidOrTruncatedCalls(t *testing.T) {
	for _, tc := range []struct{ name, args, finish, want string }{
		{"DeferExecuteTool", `{"toolName":"read","params":{}}`, "length", "length"},
		{"ToolSearch", `{"tool_names":["unknown"]}`, "tool_calls", "stop"},
		{"DeferExecuteTool", `{"toolName":"read","params":"invalid"}`, "tool_calls", "stop"},
		{"undeclared", `{}`, "tool_calls", "stop"},
		{"Read", `{}`, "tool_calls", "stop"},
	} {
		s := traeV5EventFixture()
		traeV5Expect(t, s, "context_config", map[string]any{"context_id": "ctx"}, "")
		traeV5Expect(t, s, "tool_call_delta", map[string]any{"tool_call_id": "a", "tool_name": tc.name, "arguments_delta": tc.args}, "")
		done := traeV5Expect(t, s, "request_completion", map[string]any{"finish_reason": tc.finish}, "done")
		if done["finish_reason"] != tc.want || done["tool_calls"] != nil || len(s.Results) != 0 {
			t.Fatalf("%s %s: got %v", tc.name, tc.args, done)
		}
	}
}

func TestTraeV5EventsPreserveFailures(t *testing.T) {
	for _, tc := range []struct {
		event   string
		payload map[string]any
		code    any
		message string
	}{
		{"error", map[string]any{"code": float64(4011), "msg": "denied"}, float64(4011), "denied"},
		{"request_completion", map[string]any{"status": "compaction_required"}, int64(4026), "compaction_required"},
		{"request_completion", map[string]any{"status": "cancelled", "finish_reason": "stop"}, "V5_CANCELLED", "cancelled"},
		{"request_completion", map[string]any{"code": "4008", "message": "rejected"}, "4008", "rejected"},
	} {
		s := traeV5EventFixture()
		traeV5Expect(t, s, "token_usage", map[string]any{"prompt_tokens": 10, "completion_tokens": 2}, "output")
		failure := traeV5Expect(t, s, tc.event, tc.payload, "error")
		if failure["code"] != tc.code || !strings.Contains(failure["message"].(string), tc.message) || failure["usage"].(map[string]any)["total_tokens"] != int64(12) {
			t.Fatalf("failure = %v", failure)
		}
	}
}
