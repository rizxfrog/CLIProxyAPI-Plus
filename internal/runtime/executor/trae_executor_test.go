package executor

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	traeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestTraeSSEDoneEmitsRawJSONOnly(t *testing.T) {
	state := newTraeSSEState("glm-5.2")
	state.dispatchEvent("output", `{"response":"ok"}`)
	frames := state.dispatchEvent("done", `{"finish_reason":"stop"}`)
	if len(frames) != 1 {
		t.Fatalf("done frames = %d, want 1", len(frames))
	}
	if strings.HasPrefix(string(frames[0]), "data:") {
		t.Fatalf("executor must not emit SSE data prefix: %q", frames[0])
	}
	var payload map[string]any
	if err := json.Unmarshal(frames[0], &payload); err != nil {
		t.Fatalf("done frame is not JSON: %v", err)
	}
	if got := payload["object"]; got != "chat.completion.chunk" {
		t.Fatalf("object = %v, want chat.completion.chunk", got)
	}
}

func TestTraeNormalizeMessagesMapsDeveloperToSystem(t *testing.T) {
	body := []byte(`{"model":"glm-5.2","messages":[{"role":"developer","content":"Use the tool."}]}`)
	doc, errBuild := helps.TraeChatBody(ojson.NewDoc(body), traeauth.AgentHeaders{UID: "1"}, nil, traeauth.Model{ID: "glm-5.2", Function: "solo_work_lite"}.Route())
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	out := doc.Bytes()
	var payload struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode normalized body: %v", err)
	}
	if len(payload.Messages) != 1 || payload.Messages[0].Role != "system" {
		t.Fatalf("messages = %+v, want developer mapped to system", payload.Messages)
	}
}

func TestTraeToolCallFunctionCallMapsToOpenAIFunction(t *testing.T) {
	state := newTraeSSEState("glm-5.2")
	frames := state.dispatchEvent("output", `{"response":"","tool_calls":[{"index":0,"id":"call_1","type":"function","function_call":{"name":"bash","arguments":"{\"command\":\"printf hi\"}"}}]}`)
	if len(frames) != 0 {
		t.Fatal("tool calls must be validated before emission")
	}
	frames = state.dispatchEvent("done", `{}`)
	if len(frames) != 3 {
		t.Fatalf("tool output frames = %d, want role + tool call + finish", len(frames))
	}
	var chunk struct {
		Choices []struct {
			Delta struct {
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(frames[1], &chunk); err != nil {
		t.Fatalf("decode tool chunk: %v", err)
	}
	if len(chunk.Choices) != 1 || len(chunk.Choices[0].Delta.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", chunk.Choices)
	}
	call := chunk.Choices[0].Delta.ToolCalls[0]
	if call.Function.Name != "bash" || call.Function.Arguments != `{"command":"printf hi"}` {
		t.Fatalf("tool function = %+v", call.Function)
	}
}

func TestTraeSSEErrorEventBecomesTerminalError(t *testing.T) {
	state := newTraeSSEState("deepseek-v4.1-flash")
	frames := state.dispatchEvent("error", `{"code":4011,"message":"We're sorry, your requests have exceeded the rate limit."}`)
	if len(frames) != 0 {
		t.Fatalf("error event frames = %d, want 0", len(frames))
	}
	if state.err == nil {
		t.Fatal("error event did not set terminal error")
	}
	status, ok := state.err.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %v, want 429", state.err)
	}
	if !strings.Contains(state.err.Error(), "code=4011") {
		t.Fatalf("error message = %q, want upstream code", state.err.Error())
	}
}

func TestTraeExecuteStreamSurfacesUpstreamErrorEvent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: error\ndata: {\"code\":4011,\"message\":\"We're sorry, your requests have exceeded the rate limit.\"}\n\n"))
	}))
	defer server.Close()

	executor := NewTraeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-token",
		"base_url": server.URL,
	}}
	req := cliproxyexecutor.Request{
		Model:   "deepseek-v4.1-flash",
		Payload: []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`),
	}

	streamResult, errStream := executor.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var streamErr error
	var payloads int
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		if len(chunk.Payload) > 0 {
			payloads++
		}
	}
	if streamErr == nil {
		t.Fatal("stream chunk error = nil, want upstream error propagated")
	}
	status, ok := streamErr.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("stream error status = %v, want 429", streamErr)
	}
	if payloads != 0 {
		t.Fatalf("payload chunks = %d, want error to be the first and only chunk", payloads)
	}

	_, errExecute := executor.Execute(context.Background(), auth, req, cliproxyexecutor.Options{})
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want upstream error propagated")
	}
	statusExec, okExec := errExecute.(interface{ StatusCode() int })
	if !okExec || statusExec.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("Execute() error status = %v, want 429", errExecute)
	}
}

func runTraeMock(t *testing.T, cfg *config.Config, model, payload string, format sdktranslator.Format, stream bool, handler http.HandlerFunc) (string, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	auth := &cliproxyauth.Auth{ID: "test", Provider: "trae", Attributes: map[string]string{"api_key": "token", "base_url": server.URL}}
	e := NewTraeExecutor(cfg)
	input := ojson.NewDocString(payload)
	if err := input.Set("stream", stream); err != nil {
		t.Fatal(err)
	}
	req := cliproxyexecutor.Request{Model: model, Payload: input.Bytes()}
	opts := cliproxyexecutor.Options{SourceFormat: format, Stream: stream, OriginalRequest: req.Payload}
	if !stream {
		res, err := e.Execute(t.Context(), auth, req, opts)
		return string(res.Payload), err
	}
	res, err := e.ExecuteStream(t.Context(), auth, req, opts)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for c := range res.Chunks {
		if c.Err != nil {
			return out.String(), c.Err
		}
		out.Write(c.Payload)
		out.WriteByte('\n')
	}
	return out.String(), nil
}

const traeTestPrompt = `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`

func TestTraeClientFormats(t *testing.T) {
	for _, tc := range []struct {
		format     sdktranslator.Format
		input, end string
	}{
		{sdktranslator.FormatOpenAI, traeTestPrompt, "finish_reason"},
		{sdktranslator.FormatClaude, `{"model":"glm-5.3","max_tokens":256,"messages":[{"role":"user","content":"hi"}]}`, "message_stop"},
		{sdktranslator.FormatOpenAIResponse, `{"model":"glm-5.3","input":"hi"}`, "response.completed"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.format, stream), func(t *testing.T) {
				out, err := runTraeMock(t, &config.Config{}, "glm-5.3", tc.input, tc.format, stream, func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					doc := ojson.NewDoc(raw)
					if r.URL.Path != TraeChatPath || doc.Get("function").String() != "solo_work_lite" || doc.Get("messages.0.content.0.text").String() != "hi" || len(r.Header.Get("X-Device-Id")) != 15 {
						t.Errorf("bad request %s", raw)
					}
					_, _ = io.WriteString(w, `data: {"response":"world"}

data: {"prompt_tokens":5,"completion_tokens":2,"cached_tokens":"3","reasoning_tokens":1}

data: [DONE]

`)
				})
				if err != nil || !strings.Contains(out, "world") || stream && !strings.Contains(out, tc.end) {
					t.Fatalf("response %s err %v", out, err)
				}
				if !stream && tc.format == sdktranslator.FormatOpenAI {
					usage := ojson.NewDocString(out).Get("usage")
					if usage.Get("total_tokens").Int() != 7 || usage.Get("prompt_tokens_details.cached_tokens").Int() != 3 || usage.Get("completion_tokens_details.reasoning_tokens").Int() != 1 {
						t.Fatal(out)
					}
				}
			})
		}
	}
}

func TestTraePayloadBoundaryAndTools(t *testing.T) {
	for _, model := range []string{"deepseek-v4.1-flash-1214", "glm-5.4"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprint(model, stream), func(t *testing.T) {
				override, filter := "session_id", "request_id"
				match := []config.PayloadModelRule{{Name: "*"}}
				cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: match, Params: map[string]any{override: "override"}}}, Filter: []config.PayloadFilterRule{{Models: match, Params: []string{filter}}}}}
				before := helps.PayloadConfigEvaluationCount()
				input := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[{"id":"prev","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"prev","content":"result"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
				out, err := runTraeMock(t, cfg, model, input, sdktranslator.FormatOpenAI, stream, func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					doc := ojson.NewDoc(raw)
					if doc.Get(override).String() != "override" || doc.Get(filter).Exists() {
						t.Errorf("payload rules lost %s", raw)
					}
					if r.URL.Path != TraeChatPath || doc.Get("config_name").String() != model {
						t.Errorf("request %s", raw)
					}
					if doc.Get("function").String() != "solo_work_lite" || doc.Get("model_name").Exists() {
						t.Errorf("unexpected route without catalogue: %s", raw)
					}
					// SOLO wants tool parameters serialized as a string and tool
					// calls renamed to function_call.
					if doc.Get("tools.0.function.parameters").Type != ojson.String || doc.Get("messages.2.name").Exists() || doc.Get("messages.1.tool_calls.0.function_call.name").String() != "lookup" {
						t.Errorf("tool wire %s", raw)
					}
					if doc.Get("context_window_size").Int() != 200000 || doc.Get("prompt_max_tokens").Int() != 200000-doc.Get("max_tokens").Int() {
						t.Errorf("limits %s", raw)
					}
					_, _ = io.WriteString(w, `data: {"tool_calls":[{"index":0,"id":"abc","function_call":{"name":"lookup","arguments":"{"}}]}
data: {"tool_calls":[{"index":0,"function_call":{"arguments":"}"}}]}
data: [DONE]
`)
				})
				if err != nil || helps.PayloadConfigEvaluationCount()-before != 1 || !strings.Contains(out, `"name":"lookup"`) || !strings.Contains(out, `"arguments":"{}"`) || !strings.Contains(out, `"finish_reason":"tool_calls"`) {
					t.Fatalf("result %s err %v", out, err)
				}
			})
		}
	}
}

func TestTraeIncompleteAndRejected(t *testing.T) {
	for data, status := range map[string]int{`[DONE]`: 502, `{"code":4008}`: 429, `{"error":{"code":"4015"}}`: 403, `{"code":4026}`: 400, `{"response":"partial"}`: 502, `{"tool_calls":[{"function_call":{"name":"foo","arguments":"{"}}]}
data: [DONE]`: 502} {
		_, err := runTraeMock(t, &config.Config{}, "glm-5.3", traeTestPrompt, sdktranslator.FormatOpenAI, false, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "data: "+data+"\n") })
		if e, ok := err.(traeStatusError); !ok || e.StatusCode() != status {
			t.Errorf("%s: %v", data, err)
		}
	}
}

func TestTraeRefreshUsesOAuthHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != TraeExchangePath {
			t.Error(r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"Result":{"Token":"new","TokenExpireAt":1900000000000}}`)
	}))
	defer server.Close()
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "http://invalid.invalid"}, Metadata: map[string]any{"refresh_token": "retain", "api_host": server.URL, "access_token": "old"}}
	next, err := NewTraeExecutor(&config.Config{}).Refresh(t.Context(), auth)
	if err != nil || next.Metadata["refresh_token"] != "retain" || next.Metadata["expires_at"] != int64(1900000000) || next.Attributes["api_key"] != "new" || auth.Metadata["access_token"] != "old" {
		t.Fatalf("incorrect refresh: %v", err)
	}
}

func TestTraeSessionAndInlineImages(t *testing.T) {
	t.Setenv("DSH_TRAE_MAX_COMPLETION_TOKENS", "")
	src := ojson.NewDocString(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YWJj"}}]}]}`)
	headers := http.Header{"Session-Id": []string{"shared"}}
	build := func(account traeauth.AgentHeaders, route traeauth.ModelRoute) *ojson.Doc {
		doc, err := helps.TraeChatBody(src, account, headers, route)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	regular := traeauth.Model{ID: "glm-5.3", Function: "solo_work_lite", Multimodal: true}.Route()
	first, second, other := build(traeauth.AgentHeaders{UID: "a"}, regular), build(traeauth.AgentHeaders{UID: "a"}, regular), build(traeauth.AgentHeaders{UID: "b"}, regular)
	if first.Get("session_id").String() == "" || first.Get("session_id").String() != second.Get("session_id").String() || first.Get("session_id").String() == other.Get("session_id").String() {
		t.Fatal("invalid session isolation")
	}
	if first.Get("messages.0.content.0.image_url.url").String() != "data:image/png;base64,YWJj" {
		t.Fatal("missing image")
	}
	raw := build(traeauth.AgentHeaders{UID: "a"}, traeauth.Model{ID: "glm-5.3", Function: "solo_agent_remote", RawModelName: "glm-5.3__dev", ContextLimit: 128000, MaxTokens: 65536, Multimodal: true}.Route())
	if raw.Get("model_name").String() != "glm-5.3__dev" || raw.Get("config_source").Int() != 1 || raw.Get("conversation_id").String() == "" || raw.Get("context_window_size").Int() != 128000 || raw.Get("max_tokens").Int() != 32000 {
		t.Fatalf("raw route %s", raw)
	}
	_ = src.Set("messages.0.content.0.image_url.url", "https://example.invalid/image.png")
	if _, err := helps.TraeChatBody(src, traeauth.AgentHeaders{UID: "a"}, nil, regular); err == nil {
		t.Fatal("remote image accepted")
	}
}

func TestTraeCatalogueDispatch(t *testing.T) {
	const model = "deepseek-v4.1-flash-1214"
	t.Setenv("DSH_TRAE_MAX_COMPLETION_TOKENS", "")
	t.Setenv("DSH_TRAE_AGENT_V3", "1")
	t.Setenv("DSH_TRAE_REMOTE_SESSION", "1")
	for _, tc := range []struct {
		channel, detail string
		max, raw        bool
	}{
		{"solo_agent", "m__dev", false, true}, {"solo_work_lite", "m__max", true, true},
		{"code_review_summary", "m__dev", false, false}, {"solo_agent_remote", "", false, false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.channel, stream), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, _ := io.ReadAll(r.Body)
					doc := ojson.NewDoc(data)
					if r.Header.Get("X-Ide-Version") != "3.4.38" || doc.Get("config_name").String() != model || doc.Get("function").String() != tc.channel || !doc.Get("stream").Bool() {
						t.Errorf("wrong wire %s", data)
					}
					if tc.raw {
						if r.URL.Path != traeauth.RawChatPath || doc.Get("model_name").String() != tc.detail || r.Header.Get("X-App-Function") != tc.channel || doc.Get("config_source").Int() != 1 {
							t.Errorf("wrong RAW %s %s", r.URL.Path, data)
						}
					} else if r.URL.Path != TraeChatPath || doc.Get("model_name").Exists() || doc.Get("conversation_id").Exists() || doc.Get("config_source").Exists() {
						t.Errorf("wrong SOLO %s %s", r.URL.Path, data)
					}
					if tc.max {
						if doc.Get("model_auto_selection.strategy").String() != "max" || doc.Get("mode_type").Int() != 1 || doc.Get("context_window_size").Int() != 1000000 || doc.Get("prompt_max_tokens").Int() != 936000 {
							t.Errorf("Max budget mismatch: %s", data)
						}
					} else if doc.Get("mode_type").Exists() || doc.Get("context_window_size").Int() != 200000 || doc.Get("prompt_max_tokens").Int() != 168000 {
						t.Errorf("Dev budget mismatch: %s", data)
					}
					if doc.Get("max_tokens").Int() != 1234 || doc.Get("session_id").Exists() {
						t.Errorf("payload rule overwritten: %s", data)
					}
					w.Header().Set("Content-Encoding", "gzip")
					gz := gzip.NewWriter(w)
					_, _ = io.WriteString(gz, "event: output\ndata: {\"response\":\"ok\"}\n\nevent: done\ndata: {}\n\n")
					if err := gz.Close(); err != nil {
						t.Error(err)
					}
				}))
				defer srv.Close()
				auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "trae", Attributes: map[string]string{"api_key": "stale"}, Metadata: map[string]any{"base_url": srv.URL + "/", "access_token": "current"}}
				key := traeauth.CatalogueAccountKey(auth.ID, srv.URL, "current")
				traeauth.RememberModelRoutes(key, []traeauth.Model{{ID: model, Function: tc.channel, RawModelName: tc.detail, MaxMode: tc.max, ContextLimit: 1000000, MaxTokens: 64000}})
				match := []config.PayloadModelRule{{Name: model}}
				cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: match, Params: map[string]any{"max_tokens": 1234}}}, Filter: []config.PayloadFilterRule{{Models: match, Params: []string{"session_id"}}}}}
				e := NewTraeExecutor(cfg)
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"deepseek-v4.1-flash-1214","messages":[{"role":"user","content":"你是什么模型？"}],"stream":false}`)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream, Headers: http.Header{"Session-Id": []string{"shared"}}}
				before := helps.PayloadConfigEvaluationCount()
				var out strings.Builder
				if stream {
					res, err := e.ExecuteStream(t.Context(), auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						out.Write(chunk.Payload)
					}
				} else {
					res, err := e.Execute(t.Context(), auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					out.Write(res.Payload)
				}
				if !strings.Contains(out.String(), `"content":"ok"`) || helps.PayloadConfigEvaluationCount()-before != 1 {
					t.Fatal(out.String())
				}
			})
		}
	}
}

func TestTraeRetryAfter(t *testing.T) {
	_, err := runTraeMock(t, &config.Config{}, "glm-5.3", traeTestPrompt, sdktranslator.FormatOpenAI, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"code":4011}`)
	})
	e, ok := err.(traeStatusError)
	if !ok || e.StatusCode() != 429 || e.RetryAfter() == nil || e.RetryAfter().Seconds() != 30 {
		t.Fatalf("missing scheduler hint %v", err)
	}
}

func TestTraeAccessRejection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		httpStatus int
		body       string
	}{
		{"http", 403, `{"code":4011,"message":"access_rejected [U002]"}`},
		{"http-nested", 403, `{"error":{"code":"4011","msg":"access_rejected [U002]"}}`},
		{"http-split", 403, `{"error":{"code":4011},"message":"access_rejected [U002]"}`},
		{"sse", 200, "event: error\ndata: " + `{"code":"4011","msg":"access_rejected [U002]"}` + "\n\n"},
		{"sse-nested", 200, "data: " + `{"code":4011,"error":{"message":"access_rejected [U002]"}}` + "\n\n"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				_, err := runTraeMock(t, &config.Config{}, "glm-5.3", traeTestPrompt, sdktranslator.FormatOpenAI, stream, func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.httpStatus)
					_, _ = io.WriteString(w, tc.body)
				})
				e, ok := err.(traeStatusError)
				if !ok || e.StatusCode() != http.StatusForbidden || !strings.Contains(e.Error(), "code=4011 msg=access_rejected [U002]") {
					t.Fatalf("expected 403 with provider detail, got %+v", err)
				}
			})
		}
	}
}

func TestTrae4011Classification(t *testing.T) {
	for message, want := range map[string]int{
		"ACCESS_REJECTED":       http.StatusForbidden,
		"Request denied [U002]": http.StatusForbidden,
		"rate limit exceeded":   http.StatusTooManyRequests,
		"":                      http.StatusTooManyRequests,
	} {
		if got := traeUpstreamStatusCode(4011, message); got != want {
			t.Errorf("4011 %q: got %d, want %d", message, got, want)
		}
	}
}
