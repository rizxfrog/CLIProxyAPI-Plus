package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	traeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const traeAgentInput = `{"messages":[{"role":"developer","content":"Use tools"},{"role":"user","content":"find it"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"term":{"type":"string"}}}}}]}`

func TestTraeV5DiscoveryContinuation(t *testing.T) {
	t.Setenv("DSH_TRAE_AGENT_V3", "")
	match := []config.PayloadModelRule{{Name: "*"}}
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: match, Params: map[string]any{"turn.conversation_id": "configured"}}}, Filter: []config.PayloadFilterRule{{Models: match, Params: []string{"render_state"}}}}}
	var rounds atomic.Int32
	before := helps.PayloadConfigEvaluationCount()
	out, err := runTraeMock(t, cfg, "glm-5.3", traeAgentInput, sdktranslator.FormatOpenAI, false, func(w http.ResponseWriter, r *http.Request) {
		doc := traeTestBody(t, r)
		if r.URL.Path != traeauth.GeneratePath || doc.Get("turn.conversation_id").String() != "configured" || doc.Get("render_state").Exists() {
			t.Error("initial and continuation rules must both survive framing")
		}
		if rounds.Add(1) == 1 {
			_, _ = io.WriteString(w, `event: context_config
data: {"context_id":"ctx"}
event: history
data: {"history":{"history_id":"h1"}}
event: error
data: {"parent_agent_run_id":"nested","code":4008}
event: tool_call_delta
data: {"tool_name":"ToolSearch","tool_call_id":"d","arguments_delta":"{\"tool_names\":[\"lookup\"]}"}
event: token_usage
data: {"prompt_tokens":11,"completion_tokens":3}
event: request_completion
data: {"finish_reason":"tool_calls"}
`)
			return
		}
		result := doc.Get("input.tool_results.results.0")
		if doc.Get("input.user_message").Exists() || doc.Get("context_id").String() != "ctx" || doc.Get("history_id_list.0").String() != "h1" || result.Get("tool_call_id").String() != "d" || !strings.Contains(result.Get("content").String(), "term") {
			t.Error("wrong discovery continuation")
		}
		_, _ = io.WriteString(w, `event: tool_call_delta
data: {"tool_name":"DeferExecuteTool","tool_call_id":"do","arguments_delta":"{\"toolName\":\"lookup\",\"params\":{\"term\":\"abc\"}}"}
event: token_usage
data: {"prompt_tokens":30,"completion_tokens":5}
event: request_completion
data: {"finish_reason":"tool_calls"}
`)
	})
	doc := ojson.NewDocString(out)
	call := doc.Get("choices.0.message.tool_calls.0")
	if err != nil || rounds.Load() != 2 || helps.PayloadConfigEvaluationCount()-before != 2 || call.Get("id").String() != "do" || call.Get("function.name").String() != "lookup" || call.Get("function.arguments").String() != `{"term":"abc"}` || doc.Get("usage.total_tokens").Int() != 19 {
		t.Fatalf("discovery result: %s %v", out, err)
	}
}

func TestTraeV5Cancel(t *testing.T) {
	t.Setenv("DSH_TRAE_AGENT_V3", "")
	stopped := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc := traeTestBody(t, r)
		if r.URL.Path == traeauth.StopPath {
			stopped <- doc.Get("context_id").String() == "cancel-me" && doc.Get("action").String() == "cancel"
			return
		}
		_, _ = io.WriteString(w, "event: context_config\ndata: {\"context_id\":\"cancel-me\"}\n\nevent: output_text_delta\ndata: {\"delta\":\"first\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "trae", Attributes: map[string]string{"api_key": "test", "base_url": server.URL}}
	res, err := NewTraeExecutor(&config.Config{}).ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "glm-5.3", Payload: []byte(traeTestPrompt)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if err != nil {
		t.Fatal(err)
	}
	for c := range res.Chunks {
		if strings.Contains(string(c.Payload), "first") {
			cancel()
		}
	}
	select {
	case valid := <-stopped:
		if !valid {
			t.Error("wrong cancellation target")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no stop request")
	}
}

func TestTraeAgentTask(t *testing.T) {
	t.Setenv("DSH_TRAE_AGENT_V3", "1")
	match := []config.PayloadModelRule{{Name: "*"}}
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: match, Params: map[string]any{"session_id": "custom"}}}, Filter: []config.PayloadFilterRule{{Models: match, Params: []string{"request_seq"}}}}}
	for _, stream := range []bool{true, false} {
		before := helps.PayloadConfigEvaluationCount()
		out, err := runTraeMock(t, cfg, "glm-5.3", traeAgentInput, sdktranslator.FormatOpenAI, stream, func(w http.ResponseWriter, r *http.Request) {
			doc := traeTestBody(t, r)
			if r.URL.Path != traeauth.TaskPath || doc.Get("session_id").String() != "custom" || doc.Get("request_seq").Exists() || doc.Get("model_name").String() != "glm-5.3" || doc.Get("extra.auth_token").String() != "token" || doc.Get("function").String() != "solo_agent" || doc.Get("available_tool_list.0").String() != "client_lookup" || doc.Get("available_tool_list.1").Exists() {
				t.Error("incorrect task wire data")
			}
			_, _ = io.WriteString(w, `event: thought
data: {"thought":"Looking","reasoning_content":"plan"}
event: tool_call
data: {"toolcall_id":"ignored","tool_name":"lookup","require_local_execution":false}
event: tool_call
data: {"toolcall_id":"real","tool_name":"run_mcp","arguments":{"server_name":"client","tool_name":"lookup","args":{"term":"abc"}}}
event: token_usage
data: {"usage":{"prompt_tokens":6,"completion_tokens":4}}
event: turn_completion
data: {"finish_reason":"tool_use"}
`)
		})
		if err != nil || helps.PayloadConfigEvaluationCount()-before != 1 || !strings.Contains(out, `"name":"lookup"`) || !strings.Contains(out, `"id":"real"`) || !strings.Contains(out, "abc") || !strings.Contains(out, "Looking") || !strings.Contains(out, `"total_tokens":10`) || strings.Contains(out, "ignored") || strings.Contains(out, "run_mcp") {
			t.Fatalf("task output: %s %v", out, err)
		}
	}
}

func TestTraeTaskLargeInput(t *testing.T) {
	src := ojson.NewDocString(traeTestPrompt)
	content := strings.Repeat("测试", 32000) + "tail"
	_ = src.Set("messages.0.content", content)
	_ = src.Set("session_id", "same")
	build := func(uid string) *ojson.Doc {
		doc, err := helps.TraeTaskBody(src, traeauth.AgentHeaders{UID: uid}, nil, traeauth.Model{ID: "glm-5.3"}.Route(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	a, b, c := build("one"), build("one"), build("two")
	if a.Get("conversation_id").String() != b.Get("conversation_id").String() || a.Get("conversation_id").String() == c.Get("conversation_id").String() || a.Get("session_id").String() == b.Get("session_id").String() {
		t.Fatal("incorrect task session isolation")
	}
	if len(a.Get("user_input").Raw) > 256<<10 || !strings.HasSuffix(a.Get("user_input.messages.0.text_content").String(), "tail") || ojson.NewDocString(a.Get("render_context.variables").String()).Get("input").String() != "User: "+content {
		t.Fatal("task UI record was oversized or model input was lost")
	}
}
