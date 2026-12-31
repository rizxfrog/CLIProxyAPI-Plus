package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	devEcoTestChat  = `/sse/codeGenie/maas/v2/no-stream/chat/completions`
	devEcoTestSSE   = `/sse/codeGenie/maas/v2/chat/completions`
	devEcoTestExit  = `/sse/codeGenie/exitSessionQueue`
	devEcoTestText  = `{"id":"chat-1","model":"example","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`
	devEcoTestDelta = `data: {"id":"chat-1","model":"example","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}` + "\r\n\r\n"
)

func devEcoTestAuth(t *testing.T) *coreauth.Auth {
	t.Helper()
	t.Setenv("TZ", "Asia/Shanghai")
	return &coreauth.Auth{ID: t.Name(), Provider: "deveco", Metadata: map[string]any{
		"access_token": "test-access", "refresh_token": "test.jwt.signature", "account_id": "account-a",
		"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
		"deveco_models": map[string]any{"example": map[string]any{
			"thinking": true, "tools": true, "levels": []any{"low", "high"}, "default_effort": "high",
		}},
	}}
}

func devEcoTestResponse(status int, contentType, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(body)))}
}

// Capture cleanup separately because it must outlive a canceled client context.
func devEcoTestTransport(ctx context.Context, chat roundTripperFunc) (context.Context, <-chan *http.Request) {
	exits := make(chan *http.Request, 2)
	return context.WithValue(ctx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == devEcoTestExit {
			exits <- req
			return devEcoTestResponse(200, "application/json", `{}`), nil
		}
		return chat(req)
	})), exits
}

func devEcoAwaitExit(t *testing.T, exits <-chan *http.Request) *http.Request {
	t.Helper()
	select {
	case req := <-exits:
		if req.Method != http.MethodPost || req.Context().Err() != nil || req.Header.Get("Authorization") != "Bearer test-access" {
			t.Fatal("queue release lost its method, credentials or detached context")
		}
		return req
	case <-time.After(2 * time.Second):
		t.Fatal("upstream session queue was not released")
		return nil
	}
}

func TestDevEcoFrontends(t *testing.T) {
	const toolAnswer = `{"id":"chat-1","model":"example","choices":[{"index":0,"message":{"role":"assistant","content":"hello","tool_calls":[{"id":"call_A","type":"function","function":{"name":"lookup","arguments":"{\"n\":1}"}},{"id":"call_B","type":"function","function":{"name":"lookup","arguments":"{\"n\":2}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`
	const toolEvents = devEcoTestDelta +
		`data: {"id":"chat-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_A","type":"function","function":{"name":"lookup","arguments":"{\"n\":"}},{"index":1,"id":"call_B","type":"function","function":{"name":"lookup","arguments":"{\"n\":"}}]}}]}` + "\r\r" +
		`data: {"id":"chat-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}},{"index":1,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: {\"choices\":[],\n" + `data: "usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		format                         translator.Format
		request, tool, terminal, usage string
	}{
		{translator.FormatOpenAI, `{"messages":[{"role":"user","content":"find"},{"role":"assistant","tool_calls":[{"id":"call_prev","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_prev","content":"found"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`, `"tool_calls"`, `"finish_reason":"tool_calls"`, `"prompt_tokens":7`},
		{translator.FormatOpenAIResponse, `{"input":[{"role":"user","content":"find"},{"type":"function_call","call_id":"call_prev","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_prev","output":"found"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`, `"function_call"`, `response.completed`, `"input_tokens":7`},
		{translator.FormatClaude, `{"max_tokens":100,"messages":[{"role":"user","content":"find"},{"role":"assistant","content":[{"type":"tool_use","id":"call_prev","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_prev","content":"found"}]}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`, `"tool_use"`, `message_stop`, `"input_tokens":7`},
	} {
		for _, stream := range []bool{false, true} {
			path, accept := devEcoTestChat, "application/json"
			if stream {
				path, accept = devEcoTestSSE, "text/event-stream"
			}
			t.Run(tc.format.String()+"/"+accept, func(t *testing.T) {
				auth := devEcoTestAuth(t)
				ctx, capture := captureUpstreamUsage(t)
				var chatHeaders http.Header
				ctx, exits := devEcoTestTransport(ctx, func(r *http.Request) (*http.Response, error) {
					chatHeaders = r.Header
					if r.URL.String() != deveco.BaseURL+path || r.Method != http.MethodPost || r.Header.Get("Accept") != accept {
						t.Fatalf("wrong chat transport: %s %s %s", r.Method, r.URL, r.Header.Get("Accept"))
					}
					if r.Header.Get("Authorization") != "Bearer test-access" || r.Header.Get("X-Session-Affinity") != "" || r.Header.Get("X-DevEco-Improvement-Enabled") != "false" || r.Header.Get("X-DevEco-Client") != "deveco-code@"+deveco.ClientVersion || r.Header.Get("User-Agent") != "deveco/"+deveco.ClientVersion {
						t.Fatal("wrong account, client or privacy headers")
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					wire := ojson.ParseBytes(body)
					if wire.Get("model").String() != "example" || wire.Get("stream").Bool() != stream || wire.Get("stream_options.include_usage").Bool() != stream || wire.Get("thinking.type").String() != "enabled" || wire.Get("reasoning_effort").String() != "high" {
						t.Fatalf("wrong model policy: %s", body)
					}
					if wire.Get("tools.0.function.name").String() != "lookup" || wire.Get(`messages.#(role=="tool").tool_call_id`).String() != "call_prev" || !strings.Contains(wire.Get(`messages.#(role=="tool").content`).String(), "found") {
						t.Fatalf("lost tool round trip: %s", body)
					}
					if stream {
						return devEcoTestResponse(200, accept, toolEvents), nil
					}
					return devEcoTestResponse(200, accept, toolAnswer), nil
				})
				doc := ojson.NewDocString(tc.request)
				_ = doc.Set("stream", stream)
				req := coreexecutor.Request{Model: "example", Payload: doc.Bytes()}
				opts := coreexecutor.Options{SourceFormat: tc.format, Stream: stream, Headers: http.Header{"X-Session-Affinity": {"caller"}, "Authorization": {"caller-secret"}}}
				exec := NewDevEcoExecutor(&config.Config{})
				var answer strings.Builder
				if stream {
					result, err := exec.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						answer.Write(chunk.Payload)
					}
					if !strings.Contains(answer.String(), tc.terminal) || !strings.Contains(answer.String(), "1}") || !strings.Contains(answer.String(), "2}") {
						t.Fatalf("missing terminal event or argument fragments: %s", answer.String())
					}
				} else {
					result, err := exec.Execute(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					answer.Write(result.Payload)
				}
				for _, want := range []string{"hello", tc.tool, "call_A", "call_B", "lookup", tc.usage} {
					if !strings.Contains(answer.String(), want) {
						t.Fatalf("missing %s in %s", want, answer.String())
					}
				}
				record := capture.await(t)
				if record.Failed || record.Detail.TotalTokens != 11 || record.UpstreamEndpoint != "POST "+path {
					t.Fatalf("wrong usage: %+v", record)
				}
				exit := devEcoAwaitExit(t, exits)
				if exit.URL.Query().Get("modelId") != "example" || len(chatHeaders.Get("Chat-Id")) != 32 || len(chatHeaders.Get("Session-Id")) != 30 || len(chatHeaders.Get("X-DevEco-Task")) != 30 {
					t.Fatal("invalid queue identifiers")
				}
				for _, key := range []string{"Chat-Id", "Session-Id", "X-DevEco-Session", "X-DevEco-Task"} {
					if exit.Header.Get(key) != chatHeaders.Get(key) {
						t.Fatalf("exit did not release the same %s", key)
					}
				}
			})
		}
	}
}

func TestDevEcoPayloadBarrierAndCount(t *testing.T) {
	auth := devEcoTestAuth(t)
	models := []config.PayloadModelRule{{Name: "example"}}
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: models, Params: map[string]any{"model": "wire-id", "reasoning_effort": "custom", "thinking.type": "disabled"}}},
		Filter:   []config.PayloadFilterRule{{Models: models, Params: []string{"messages.0", "stream_options.include_usage"}}},
	}}
	req := coreexecutor.Request{Model: "example(low)", Payload: []byte(`{"messages":[{"role":"user","content":"first removed message with many extra tokens"},{"role":"user","content":"remaining"}]}`)}
	opts := coreexecutor.Options{SourceFormat: translator.FormatOpenAI}
	plain, err := helps.DevEcoPayload(t.Context(), &config.Config{}, auth, req, opts, false)
	if err != nil || ojson.GetBytes(plain, "reasoning_effort").String() != "low" {
		t.Fatalf("canonical suffix lost: %s, %v", plain, err)
	}
	exec := NewDevEcoExecutor(cfg)
	for _, stream := range []bool{false, true} {
		ctx, exits := devEcoTestTransport(t.Context(), func(r *http.Request) (*http.Response, error) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			wire := ojson.ParseBytes(body)
			if wire.Get("messages.#").Int() != 1 || wire.Get("messages.0.content").String() != "remaining" || wire.Get("model").String() != "wire-id" || wire.Get("thinking.type").String() != "disabled" || wire.Get("reasoning_effort").String() != "custom" || wire.Get("stream_options.include_usage").Exists() {
				t.Fatalf("payload filters or overrides were lost or repeated: %s", body)
			}
			if stream {
				return devEcoTestResponse(200, "text/event-stream", devEcoTestDelta+"data: [DONE]\n\n"), nil
			}
			return devEcoTestResponse(200, "application/json", devEcoTestText), nil
		})
		if stream {
			result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
			if errStream != nil {
				t.Fatal(errStream)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
		} else if _, errExecute := exec.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatal(errExecute)
		}
		if got := devEcoAwaitExit(t, exits).URL.Query().Get("modelId"); got != "wire-id" {
			t.Fatalf("released wrong model %s", got)
		}
	}
	count, err := exec.CountTokens(t.Context(), auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := helps.TokenizerForModel("wire-id")
	if err != nil {
		t.Fatal(err)
	}
	want, err := enc.Count("user\nremaining")
	if err != nil || want < 1 || ojson.GetBytes(count.Payload, "usage.prompt_tokens").Int() != int64(want) {
		t.Fatalf("count ignored final payload: %s, want %d (%v)", count.Payload, want, err)
	}
}

func TestDevEcoCancelDuringRead(t *testing.T) {
	auth := devEcoTestAuth(t)
	pipe, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, exits := devEcoTestTransport(ctx, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pipe}, nil
	})
	result, err := NewDevEcoExecutor(&config.Config{}).ExecuteStream(ctx, auth, coreexecutor.Request{Model: "example", Payload: []byte(`{"messages":[{"role":"user","content":"input"}]}`)}, coreexecutor.Options{SourceFormat: translator.FormatOpenAI})
	if err != nil {
		t.Fatal(err)
	}
	if _, errWrite := io.WriteString(writer, devEcoTestDelta); errWrite != nil {
		t.Fatal(errWrite)
	}
	select {
	case chunk := <-result.Chunks:
		if chunk.Err != nil || !strings.Contains(string(chunk.Payload), "hello") {
			t.Fatalf("invalid first chunk: %+v", chunk)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream buffered until EOF")
	}
	cancel()
	devEcoAwaitExit(t, exits)
	for chunk := range result.Chunks {
		if !errors.Is(chunk.Err, context.Canceled) {
			t.Fatalf("unexpected output after cancellation: %+v", chunk)
		}
	}
}
