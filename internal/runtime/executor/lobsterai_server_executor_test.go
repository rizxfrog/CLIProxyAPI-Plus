package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	lobsteraiserverauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/lobsteraiserver"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestLobsteraiServerExecutorIdentifier(t *testing.T) {
	exec := NewLobsteraiServerExecutor(nil)
	if got := exec.Identifier(); got != constant.LobsteraiServer {
		t.Fatalf("Identifier() = %q, want %q", got, constant.LobsteraiServer)
	}
}

func TestLobsteraiServerDefaultChatURL(t *testing.T) {
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://lobsterai-server.youdao.com/api/proxy/v1/"}}
	want := "https://lobsterai-server.youdao.com/api/proxy/v1/chat/completions"
	if got := lobsteraiServerChatURL(auth); got != want {
		t.Fatalf("chat URL = %q, want %q", got, want)
	}
	if got := lobsteraiServerChatURL(nil); got != lobsteraiserverauth.DefaultProxyBaseURL+"/chat/completions" {
		t.Fatalf("default chat URL = %q", got)
	}
}

func TestLobsteraiServerRequestToFormatDefaultsToOpenAI(t *testing.T) {
	exec := NewLobsteraiServerExecutor(nil)
	for _, model := range []string{"deepseek-v4-flash", "kimi-k3", "anything"} {
		if got := exec.RequestToFormat(cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); got != sdktranslator.FormatOpenAI {
			t.Fatalf("RequestToFormat(%q) = %q, want openai", model, got)
		}
	}
}

func TestLobsteraiServerStreamErrorPayloadDetectsInBandFailure(t *testing.T) {
	// The gateway reports an unsupported/inaccessible model as an SSE event:error
	// frame inside HTTP 200; treating that as success returns an empty answer.
	status, message, ok := lobsteraiServerStreamErrorPayload([]byte(`event:error
data:{"type":"error","error":{"type":"proxy_error","message":"不支持的模型: x (allowed providers: LobsterAI)","code":40300}}`))
	if !ok {
		t.Fatal("in-band error not detected")
	}
	if status != 403 {
		t.Fatalf("status = %d, want 403", status)
	}
	if !strings.Contains(message, "不支持的模型") {
		t.Fatalf("message = %q", message)
	}

	if _, _, okEmpty := lobsteraiServerStreamErrorPayload([]byte(`{"choices":[{"delta":{"content":"hi"}}]}`)); okEmpty {
		t.Fatal("a normal chunk must not be read as an error")
	}
}

func TestLobsteraiServerAggregateStreamFolds(t *testing.T) {
	raw := []byte(`{"id":"a","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}
{"id":"a","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"hello "}}]}
{"id":"a","object":"chat.completion.chunk","model":"deepseek-flash","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":"stop"}]}`)
	out := lobsteraiServerAggregateStream(raw)
	if got := ojson.GetBytes(out, "object").String(); got != "chat.completion" {
		t.Fatalf("object = %q (payload=%s)", got, out)
	}
	if got := ojson.GetBytes(out, "choices.0.message.content").String(); got != "hello world" {
		t.Fatalf("content = %q", got)
	}
	if got := ojson.GetBytes(out, "choices.0.finish_reason").String(); got != "stop" {
		t.Fatalf("finish_reason = %q", got)
	}
}

func TestLobsteraiServerCredentialUsesAccessToken(t *testing.T) {
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"access_token": "acct-token"}}
	if got := lobsteraiServerCredential(auth); got != "acct-token" {
		t.Fatalf("credential = %q", got)
	}
	auth2 := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": "meta-token"}}
	if got := lobsteraiServerCredential(auth2); got != "meta-token" {
		t.Fatalf("credential fallback = %q", got)
	}
}

func TestLobsteraiServerExecuteOpenAIFormat(t *testing.T) {
	var upstreamURL, authHeader, capsHeader, versionHeader string
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		upstreamURL = req.URL.String()
		authHeader = req.Header.Get("Authorization")
		capsHeader = req.Header.Get("X-LobsterAI-Client-Capabilities")
		versionHeader = req.Header.Get("X-LobsterAI-Client-Version")
		_, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"id":"chatcmpl-1","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello lobster"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
			)),
		}, nil
	}))

	exec := NewLobsteraiServerExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.LobsteraiServer,
		Attributes: map[string]string{"access_token": "acct-token", "base_url": lobsteraiserverauth.DefaultProxyBaseURL},
	}
	payload := []byte(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)

	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "deepseek-v4-flash", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if upstreamURL != lobsteraiserverauth.DefaultProxyBaseURL+"/chat/completions" {
		t.Fatalf("upstreamURL = %q", upstreamURL)
	}
	if authHeader != "Bearer acct-token" {
		t.Fatalf("Authorization = %q", authHeader)
	}
	if !strings.Contains(capsHeader, "kimi-k3-agentic-v1") {
		t.Fatalf("capabilities header = %q", capsHeader)
	}
	if versionHeader != lobsteraiserverauth.ClientVersion {
		t.Fatalf("client version header = %q", versionHeader)
	}
	if got := ojson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "hello lobster" {
		t.Fatalf("response content = %q (payload=%s)", got, resp.Payload)
	}
}

func TestLobsteraiServerExecuteTranslatesAnthropicToChatSurface(t *testing.T) {
	var upstreamURL string
	var upstreamBody []byte
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		upstreamURL = req.URL.String()
		upstreamBody, _ = io.ReadAll(req.Body)
		// Mirrors the live gateway frame shape exactly (object/choices/delta plus
		// the null "message" field and reasoning_content).
		chunk := func(delta, finish string) string {
			return "data:" + `{"id":"a","created":1,"model":"deepseek-v4-flash","object":"chat.completion.chunk","usage":null,"choices":[{"index":0,"finish_reason":` + finish + `,"delta":` + delta + `,"message":null}]}` + "\n\n"
		}
		sse := chunk(`{"role":"assistant","content":"","reasoning_content":""}`, "null") +
			chunk(`{"content":"hello","reasoning_content":""}`, "null") +
			chunk(`{}`, `"stop"`) +
			"data:[DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	}))

	exec := NewLobsteraiServerExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.LobsteraiServer,
		Attributes: map[string]string{"access_token": "acct-token", "base_url": lobsteraiserverauth.DefaultProxyBaseURL},
	}
	payload := []byte(`{"model":"deepseek-v4-flash","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)

	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "deepseek-v4-flash", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if upstreamURL != lobsteraiserverauth.DefaultProxyBaseURL+"/chat/completions" {
		t.Fatalf("upstreamURL = %q, want the chat surface", upstreamURL)
	}
	// The upstream body must be OpenAI-shaped and always streaming.
	if got := ojson.GetBytes(upstreamBody, "model").String(); got != "deepseek-v4-flash" {
		t.Fatalf("upstream model = %q (body=%s)", got, upstreamBody)
	}
	if !ojson.GetBytes(upstreamBody, "stream").Bool() {
		t.Fatalf("upstream stream flag not set: %s", upstreamBody)
	}
	// The response is translated back to the client's Anthropic shape.
	if got := ojson.GetBytes(resp.Payload, "content.0.text").String(); got != "hello" {
		t.Fatalf("response content = %q (payload=%s)", got, resp.Payload)
	}
}

func TestLobsteraiServerExecutePreservesUpstreamStatus(t *testing.T) {
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		_, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"30"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`)),
		}, nil
	}))

	exec := NewLobsteraiServerExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.LobsteraiServer,
		Attributes: map[string]string{"access_token": "acct-token", "base_url": lobsteraiserverauth.DefaultProxyBaseURL},
	}
	payload := []byte(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)

	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "deepseek-v4-flash", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if errExec == nil {
		t.Fatal("expected an error for a 429 upstream response")
	}
	statusErr, ok := errExec.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error %T does not expose a status code", errExec)
	}
	if got := statusErr.StatusCode(); got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", got)
	}
}

func TestLobsteraiServerCountTokensEstimates(t *testing.T) {
	exec := NewLobsteraiServerExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: constant.LobsteraiServer, Attributes: map[string]string{"access_token": "acct-token"}}
	payload := []byte(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"count these tokens please"}]}`)
	resp, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{Model: "deepseek-v4-flash", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("CountTokens() returned an empty payload")
	}
}

func TestLobsteraiServerEnterpriseHeadersFollowTheCredential(t *testing.T) {
	// The backend scopes an enterprise account to its pool from this header pair,
	// so the inference path must present it — and a personal account must send
	// neither header rather than an empty one.
	base := map[string]string{"access_token": "acct-token", "base_url": lobsteraiserverauth.DefaultProxyBaseURL}
	for name, tt := range map[string]struct {
		extra map[string]string
		mode  string
		id    string
	}{
		"personal":   {extra: nil},
		"enterprise": {extra: map[string]string{"account_mode": "enterprise", "enterprise_id": "1001"}, mode: "enterprise", id: "1001"},
		"mode only":  {extra: map[string]string{"account_mode": "enterprise"}},
		"id only":    {extra: map[string]string{"enterprise_id": "1001"}},
	} {
		attrs := map[string]string{}
		for key, value := range base {
			attrs[key] = value
		}
		for key, value := range tt.extra {
			attrs[key] = value
		}
		req := httptest.NewRequest(http.MethodPost, "http://upstream.invalid/chat/completions", nil)
		if errPrepare := (&LobsteraiServerExecutor{}).PrepareRequest(req, &cliproxyauth.Auth{Attributes: attrs}); errPrepare != nil {
			t.Fatalf("%s: PrepareRequest: %v", name, errPrepare)
		}
		if got := req.Header.Get(lobsteraiserverauth.HeaderAccountMode); got != tt.mode {
			t.Fatalf("%s: account mode header = %q, want %q", name, got, tt.mode)
		}
		if got := req.Header.Get(lobsteraiserverauth.HeaderEnterpriseID); got != tt.id {
			t.Fatalf("%s: enterprise id header = %q, want %q", name, got, tt.id)
		}
	}
}

const lobsterClaudeSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","role":"assistant","type":"message","model":"native","content":[],"usage":{"input_tokens":4}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"lookup","id":"tool_1","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`

func lobsterFixture(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestLobsteraiServerSessionPresetAndNativeTools(t *testing.T) {
	exec := NewLobsteraiServerExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://test.invalid/api/proxy/v1", "access_token": "token", "account_mode": "enterprise", "enterprise_id": "71"}}
	const turn = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	h := http.Header{}
	h.Set("X-Lobster-Session-Id", "client.1")
	h.Set("X-Lobster-Turn-Id", turn)
	h.Set("Traceparent", "00-"+turn+"-1234567890abcdef-01")
	calls := 0
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get(lobsteraiserverauth.HeaderEnterpriseID) != "71" || r.Header.Get("User-Agent") != lobsteraiserverauth.UserAgent || r.Header.Get("X-Lobster-Turn-Id") != turn {
			t.Errorf("unexpected request context on %s", r.URL.Path)
		}
		switch r.URL.String() {
		case "https://test.invalid/api/models/yd-ultra/resolve":
			if ojson.GetBytes(body, "sessionId").String() != "client.1" || !ojson.GetBytes(body, "requiresImage").Bool() {
				t.Errorf("resolution: %s", body)
			}
			return lobsterFixture(`{"code":0,"data":{"modelId":"native","apiFormat":"anthropic","accessible":true}}`), nil
		case "https://test.invalid/api/proxy/v1/messages":
			if calls != 2 || ojson.GetBytes(body, "model").String() != "native" || r.Header.Get("X-Lobster-Model-Preset") != "ultimate" || !ojson.GetBytes(body, "stream").Bool() {
				t.Errorf("unexpected request: %s", body)
			}
			return lobsterFixture(lobsterClaudeSSE), nil
		default:
			t.Fatalf("unexpected URL %s", r.URL)
			return nil, nil
		}
	}))
	req := cliproxyexecutor.Request{Model: "yd-ultra", Payload: []byte(`{"model":"yd-ultra","max_tokens":100,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YQ=="}}]}]}`)}
	resp, err := exec.Execute(ctx, auth, req, cliproxyexecutor.Options{Headers: h, SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"content.0.text": "hello", "content.1.input.q": "1", "stop_reason": "tool_use", "usage.output_tokens": "9", "usage.input_tokens": "4"} {
		if got := ojson.GetBytes(resp.Payload, path).String(); got != want {
			t.Errorf("%s = %q, response: %s", path, got, resp.Payload)
		}
	}
}

func TestLobsteraiServerCatalogueProtocolAndPayloadOrder(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	auth := &cliproxyauth.Auth{ID: t.Name(), Attributes: map[string]string{"access_token": "test"}}
	reg.RegisterClient(auth.ID, constant.LobsteraiServer, []*registry.ModelInfo{{ID: "lobster-native", Type: constant.LobsteraiServer, UpstreamAPIFormat: "anthropic"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	cfg := &config.Config{}
	cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "lobster-native"}}, Params: map[string]any{"stream": false, "max_tokens": 57}}}
	exec := NewLobsteraiServerExecutor(cfg)
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/api/proxy/v1/messages" || ojson.GetBytes(body, "stream").Raw != "false" || ojson.GetBytes(body, "max_tokens").Int() != 57 {
			t.Errorf("wire shape %s %s", r.URL.Path, body)
		}
		if r.Header.Get("Traceparent") == "" || r.Header.Get("X-Lobster-Turn-Id") != "" {
			t.Error("synthetic trace must not create a user turn")
		}
		return lobsterFixture(lobsterClaudeSSE), nil
	}))
	req := cliproxyexecutor.Request{Model: "lobster-native", Payload: []byte(`{"model":"lobster-native","messages":[{"role":"user","content":"hi"}]}`)}
	for _, stream := range []bool{false, true} {
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream, OriginalRequest: req.Payload}
		start := helps.PayloadConfigEvaluationCount()
		if stream {
			result, err := exec.ExecuteStream(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				out.Write(chunk.Payload)
			}
			if !strings.Contains(out.String(), "hello") || !strings.Contains(out.String(), "lookup") {
				t.Fatal(out.String())
			}
		} else {
			resp, err := exec.Execute(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			if ojson.GetBytes(resp.Payload, "choices.0.message.content").String() != "hello" {
				t.Fatalf("response %s", resp.Payload)
			}
		}
		if count := helps.PayloadConfigEvaluationCount() - start; count != 1 {
			t.Errorf("payload evaluated %d times", count)
		}
	}
}

func TestLobsteraiServerFailureAndTruncation(t *testing.T) {
	for _, test := range []struct {
		body   string
		status int
		detail string
	}{
		{"event:error\ndata:{\"error\":{\"code\":42901,\"message\":\"limited\"}}\n", 429, "42901"},
		{`{"code":40301,"message":"inaccessible"}`, 403, "40301"},
		{"data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n", 502, "incomplete"},
	} {
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp := lobsterFixture(test.body)
			resp.Header.Set("Retry-After", "12")
			resp.Header.Set("X-Lobster-Trace-Id", "trace-id")
			return resp, nil
		}))
		exec := NewLobsteraiServerExecutor(&config.Config{})
		req := cliproxyexecutor.Request{Model: "sample", Payload: []byte(`{"model":"sample","messages":[]}`)}
		for _, stream := range []bool{false, true} {
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}
			var failure error
			if stream {
				result, err := exec.ExecuteStream(ctx, &cliproxyauth.Auth{}, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						failure = chunk.Err
					}
				}
			} else {
				_, failure = exec.Execute(ctx, &cliproxyauth.Auth{}, req, opts)
			}
			se, ok := failure.(statusErr)
			if !ok || se.StatusCode() != test.status || !strings.Contains(se.Error(), test.detail) {
				t.Fatalf("stream=%v failure=%v", stream, failure)
			}
			if test.status == 429 && (se.RetryAfter() == nil || *se.RetryAfter() != 12*time.Second || !strings.Contains(se.Error(), "trace-id")) {
				t.Fatalf("lost retry/trace %v", se)
			}
		}
	}
}

func TestLobsteraiServerFormatIsCredentialScoped(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	exec := NewLobsteraiServerExecutor(&config.Config{})
	model := "lobster-shared"
	for _, format := range []string{"anthropic", "openai"} {
		id := t.Name() + format
		reg.RegisterClient(id, constant.LobsteraiServer, []*registry.ModelInfo{{ID: model, Type: constant.LobsteraiServer, UpstreamAPIFormat: format}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	for _, format := range []string{"anthropic", "openai"} {
		auth := &cliproxyauth.Auth{ID: t.Name() + format, Attributes: map[string]string{"client_version": "2026.10.13"}}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("X-LobsterAI-Client-Version") != lobsteraiserverauth.ClientVersion {
				t.Fatal("stale login version")
			}
			if format == "anthropic" {
				if r.URL.Path != "/api/proxy/v1/messages" {
					t.Fatalf("expected messages, got %s", r.URL.Path)
				}
				return lobsterFixture(lobsterClaudeSSE), nil
			}
			if r.URL.Path != "/api/proxy/v1/chat/completions" {
				t.Fatalf("expected chat, got %s", r.URL.Path)
			}
			return lobsterFixture("data: " + `{"object":"chat.completion.chunk","model":"lobster-shared","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"), nil
		}))
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"lobster-shared","input":"hi"}`)}
		resp, err := exec.Execute(ctx, auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: req.Payload})
		if err != nil || !strings.Contains(string(resp.Payload), "hello") {
			t.Fatalf("%s: %s, %v", format, resp.Payload, err)
		}
	}
}

func TestLobsteraiServerResolutionRejectionStopsInference(t *testing.T) {
	for _, body := range []string{`{"code":40301,"message":"inaccessible"}`, `{"code":0,"data":{"modelId":"yd-fast","apiFormat":"openai"}}`, `{"code":0,"data":{"modelId":"busy","busy":true,"apiFormat":"openai"}}`} {
		calls := 0
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != "/api/models/yd-fast/resolve" {
				t.Fatalf("unexpected inference %s", r.URL.Path)
			}
			return lobsterFixture(body), nil
		}))
		exec := NewLobsteraiServerExecutor(&config.Config{})
		_, err := exec.ExecuteStream(ctx, &cliproxyauth.Auth{}, cliproxyexecutor.Request{Model: "yd-fast", Payload: []byte(`{"messages":[]}`)}, cliproxyexecutor.Options{Headers: http.Header{"X-Lobster-Session-Id": {"session-id"}}})
		if err == nil || calls != 1 {
			t.Fatalf("resolution %s, error %v, calls %d", body, err, calls)
		}
	}
}
