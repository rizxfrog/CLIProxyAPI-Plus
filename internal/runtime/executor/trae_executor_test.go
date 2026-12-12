package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestTraeSSEDoneEmitsRawJSONOnly(t *testing.T) {
	state := newTraeSSEState("glm-5.2")
	frames := state.dispatchEvent("done", `{"finish_reason":"tool_calls"}`)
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
	out := traeNormalizeMessages(body)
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
	if len(frames) != 2 {
		t.Fatalf("tool output frames = %d, want role + tool call", len(frames))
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
