package helps

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
)

func TestTraeV5BodyFreshTranscript(t *testing.T) {
	src := ojson.NewDocString(`{
		"messages":[
			{"role":"system","content":"Use SI."},
			{"role":"developer","content":[{"type":"text","text":"Use JSON."}]},
			{"role":"user","content":"compare"},
			{"role":"assistant","content":"checking","tool_calls":[
				{"id":"a","function":{"name":"getA","arguments":"{\"x\":1}"}},
				{"id":"b","function":{"name":"getB","arguments":{"y":2}}}]},
			{"role":"tool","tool_call_id":"b","content":"two"},
			{"role":"tool","tool_call_id":"a","content":"one"}],
		"reasoning_effort":"xhigh"}`)
	identity := trae.AgentHeaders{UID: "account", DeviceID: "device", AccessToken: "secret-credential"}
	headers := http.Header{"X-Session-Id": {"test-session"}}
	route := trae.ModelRoute{ModelID: "config-max", RawModelName: "raw__max", Function: "solo_work_lite", MaxMode: true}
	body, err := TraeV5Body(src, identity, headers, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := `Use SI.

Use JSON.

User: compare

Assistant: checking
[Assistant called tool getA (call_id=a) with arguments: {"x":1}]
[Assistant called tool getB (call_id=b) with arguments: {"y":2}]

Tool result (call_id=b, name=getB):
two

Tool result (call_id=a, name=getA):
one`
	if got := body.Get("input.user_message.messages.0.text_content").String(); got != want {
		t.Fatalf("lost transcript context: %q", got)
	}
	vars := ojson.Parse(body.Get("run_context.base_render_context.render_context.variables").String())
	if vars.Get("input").String() != want || vars.Get("raw_input").String() != want || vars.Get("unique_user_id").String() != "device" || strings.Contains(body.String(), identity.AccessToken) {
		t.Fatal("render context diverged or exposed credentials")
	}
	agent := body.Get("run_context.agent")
	if agent.Get("model_name").String() != "config-max" || agent.Get("config_name").String() != "config-max" || agent.Get("function").String() != route.Function || agent.Get("mode_type").Int() != 2 || !body.Get("after_compaction").Bool() || body.Get("options.reasoning_effort_level").String() != "extra_high" {
		t.Fatalf("wrong Max route: %s", agent.Raw)
	}
	second, err := TraeV5Body(src, identity, headers, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	conversation := strings.ReplaceAll(trae.ConversationID(identity, "test-session"), "-", "")
	if body.Get("turn.conversation_id").String() != conversation || second.Get("turn.conversation_id").String() != conversation || second.Get("turn.user_message_id").String() == body.Get("turn.user_message_id").String() || second.Get("turn.agent_run_id").String() == body.Get("turn.agent_run_id").String() || second.Get("history_id_list").Raw != "[]" || second.Get("context_id").Exists() {
		t.Fatal("expected stable conversation but fresh generation and empty server history")
	}
}

func TestTraeV5BodyOnlySelectedTools(t *testing.T) {
	src := ojson.NewDocString(`{"messages":[{"role":"user","content":"query"}],"tools":[
		{"type":"function","function":{"name":"first"}},
		{"type":"function","function":{"name":"lookup","description":"find","parameters":{"type":"object","required":["id"]}}},
		{"type":"function","function":{"name":"lookup"}}],
		"tool_choice":{"type":"function","function":{"name":"lookup"}}}`)
	route := trae.ModelRoute{ModelID: "real-max"}
	body, err := TraeV5Body(src, trae.AgentHeaders{}, nil, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	caps := body.Get("run_context.capabilities")
	tool := caps.Get("mcp_tools.0.tools.0")
	if caps.Get("available_tool_list").Raw != `["ToolSearch","DeferExecuteTool","lookup"]` || caps.Get("mcp_tool_names.client").Raw != `["lookup"]` || caps.Get("mcp_tools.0.tools.#").Int() != 1 || tool.Get("name").String() != "lookup" || tool.Get("description").String() != "find" || ojson.Parse(tool.Get("input_schema").String()).Get("required.0").String() != "id" {
		t.Fatalf("unexpected discovery capabilities: %s", caps.Raw)
	}
	if body.Get("after_compaction").Exists() || body.Get("run_context.agent.mode_type").Int() != 0 {
		t.Fatal("model name suffix incorrectly enabled Max mode")
	}
	if err := src.Set("tool_choice", "none"); err != nil {
		t.Fatal(err)
	}
	body, err = TraeV5Body(src, trae.AgentHeaders{}, nil, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	caps = body.Get("run_context.capabilities")
	if caps.Get("available_tool_list").Raw != "[]" || caps.Get("mcp_tools").Raw != "[]" || caps.Get("mcp_tool_names").Raw != "{}" || body.Get("input.user_message.messages.0.text_content").String() != "User: query" {
		t.Fatalf("tool_choice none still advertised tools: %s", caps.Raw)
	}
}

func TestTraeV5BodyImages(t *testing.T) {
	src := ojson.NewDocString(`{"messages":[
		{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,b2xk"}}]},
		{"role":"assistant","content":"done"},
		{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,bmV3"}}]},
		{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"result"}]}`)
	route := trae.ModelRoute{ModelID: "vision", Multimodal: true}
	body, err := TraeV5Body(src, trae.AgentHeaders{}, nil, route, func(mime string, data []byte) (string, error) {
		if mime != "image/png" || string(data) != "new" {
			t.Fatalf("wrong image: %s %q", mime, data)
		}
		return "uploaded", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	messages := body.Get("input.user_message.messages")
	if !strings.Contains(messages.Get("0.text_content").String(), "describe\n[Image #1]") || messages.Get("1.image_id").String() != "uploaded" || strings.Contains(body.String(), "base64") {
		t.Fatalf("incorrect picture projection: %s", messages.Raw)
	}
	failed := errors.New("upload rejected")
	if _, err := TraeV5Body(src, trae.AgentHeaders{}, nil, route, func(string, []byte) (string, error) { return "", failed }); !errors.Is(err, failed) {
		t.Fatalf("lost upload failure: %v", err)
	}
	if err := src.Set("messages.2.content.1.image_url.url", "https://example.invalid/picture"); err != nil {
		t.Fatal(err)
	}
	if _, err := TraeV5Body(src, trae.AgentHeaders{}, nil, route, func(string, []byte) (string, error) { t.Fatal("remote image reached upload"); return "", nil }); err == nil {
		t.Fatal("remote image was accepted")
	}
}

func TestTraeV5BodyFitsContext(t *testing.T) {
	src := ojson.NewDocString(`{"messages":[{"role":"system","content":"system"},{"role":"user","content":"task"},{"role":"assistant","content":""},{"role":"user","content":"latest"}]}`)
	if err := src.Set("messages.2.content", strings.Repeat("中", 1000)); err != nil {
		t.Fatal(err)
	}
	route := trae.ModelRoute{ModelID: "small", ContextWindow: 400, MaxOutputTokens: 100}
	build := func() string {
		body, err := TraeV5Body(src, trae.AgentHeaders{}, nil, route, nil)
		if err != nil {
			t.Fatal(err)
		}
		return body.Get("input.user_message.messages.0.text_content").String()
	}
	if text := build(); !strings.HasPrefix(text, "system\n\nUser: task") || !strings.HasSuffix(text, "User: latest") || strings.Contains(text, "中") {
		t.Fatalf("unexpected retained history: %q", text)
	}
	if err := src.Set("messages.3.content", strings.Repeat("中", 1000)+"tail"); err != nil {
		t.Fatal(err)
	}
	if text := build(); !utf8.ValidString(text) || !strings.HasPrefix(text, "system\n\n") || !strings.HasSuffix(text, "tail") || traeV5Tokens(text) > 100 {
		t.Fatalf("bad truncated prompt: %q", text)
	}
}
