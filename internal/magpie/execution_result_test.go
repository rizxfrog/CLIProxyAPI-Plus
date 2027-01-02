package magpie

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

type resultTestBody struct {
	io.ReadCloser
	closed atomic.Int32
}

func (b *resultTestBody) Close() error {
	b.closed.Add(1)
	return b.ReadCloser.Close()
}

func testResult(t *testing.T, status int, body string) *http.Response {
	t.Helper()
	reader := &resultTestBody{ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(body)))}
	t.Cleanup(func() {
		if n := reader.closed.Load(); n != 1 {
			t.Errorf("body closed %d times, want once", n)
		}
	})
	return &http.Response{StatusCode: status, Body: reader, Header: http.Header{
		"Set-Cookie": {"secret"}, "X-Magpie-Internal": {"secret"}, "X-Request-Id": {"secret"}, "Content-Length": {"1234567"},
	}}
}

func TestExecutionResultPreservesJSON(t *testing.T) {
	for format, body := range map[string]string{
		"openai":          ` {"choices":[{"message":{"role":"assistant","content":"account_suspended", "tool_calls":[{"id":"f","type":"function","function":{"name":"next","arguments":"{}"}}],"reasoning_content":"step"},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}} `,
		"openai-response": `{"object":"response","status":"completed","error":null,"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"error"}]},{"type":"function_call","name":"next","call_id":"f","arguments":"{}"}],"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}`,
		"claude":          `{"type":"message","content":[{"type":"thinking","thinking":"quota exceeded","signature":"sig"},{"type":"tool_use","id":"f","name":"next","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":7,"output_tokens":3}}`,
	} {
		t.Run(format, func(t *testing.T) {
			resp := testResult(t, 200, body)
			result, err := executionResponse(t.Context(), format, resp)
			if err != nil || string(result.Payload) != body || len(result.Headers) != 0 {
				t.Fatalf("unexpected result: %+v %v", result, err)
			}
			usage := helps.ParsePluginExecutorResponseUsage(format, result.Payload)
			if usage.InputTokens != 7 || usage.OutputTokens != 3 {
				t.Fatalf("usage lost: %+v", usage)
			}
		})
	}
}

func TestExecutionResultAggregatesStream(t *testing.T) {
	for _, tc := range []struct {
		format string
		frames []string
		want   map[string]string
	}{
		{"openai", []string{
			`{"id":"x","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"reason","tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"get","arguments":"{\"k\":"}},{"index":0,"id":"a","type":"function","function":{"name":"put","arguments":"{}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`, `[DONE]`,
		}, map[string]string{"id": "x", "object": "chat.completion", "choices.0.message.reasoning_content": "reason", "choices.0.message.tool_calls.0.id": "a", "choices.0.message.tool_calls.1.function.arguments": `{"k":2}`, "choices.0.finish_reason": "tool_calls"}},
		{"openai-response", []string{
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"a","name":"lookup","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"k\":"}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"2}"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","encrypted_content":"opaque"}}`,
			`{"type":"response.completed","response":{"id":"x","status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`,
		}, map[string]string{"id": "x", "output.0.encrypted_content": "opaque", "output.1.call_id": "a", "output.1.arguments": `{"k":2}`}},
		{"claude", []string{
			`{"type":"message_start","message":{"type":"message","role":"assistant","content":[],"usage":{"input_tokens":7}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reason"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"lookup","id":"a","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"k\":"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"2}"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`,
			`{"type":"message_stop"}`,
		}, map[string]string{"content.0.thinking": "reason", "content.0.signature": "sig", "content.1.id": "a", "content.1.input.k": "2", "stop_reason": "tool_use"}},
	} {
		t.Run(tc.format, func(t *testing.T) {
			body := ": heartbeat\r\n\r\ndata: " + strings.Join(tc.frames, "\r\n\r\ndata: ") + "\r\n\r\n"
			result, err := executionResponse(t.Context(), tc.format, testResult(t, 200, body))
			if err != nil {
				t.Fatal(err)
			}
			for path, want := range tc.want {
				if got := ojson.GetBytes(result.Payload, path).String(); got != want {
					t.Errorf("%s = %q, want %q in %s", path, got, want, result.Payload)
				}
			}
			usage := helps.ParsePluginExecutorResponseUsage(tc.format, result.Payload)
			if usage.InputTokens != 7 || usage.OutputTokens != 3 {
				t.Fatalf("usage lost: %+v in %s", usage, result.Payload)
			}
		})
	}
}

func TestExecutionResultClassifiesRefusals(t *testing.T) {
	for _, tc := range []struct {
		name               string
		httpStatus, status int
		body               string
		account, request   bool
	}{
		{"unauthorized", 401, 401, `{"error":{"message":"secret"}}`, true, false},
		{"suspension", 403, 403, `{"error":{"type":"permission_error","code":"account_suspended","message":"secret"}}`, true, false},
		{"model denial", 403, 403, `{"error":{"code":"model_access_denied"}}`, false, false},
		{"limit", 429, 429, `secret`, false, false},
		{"account limit", 200, 429, `{"error":{"code":"insufficient_quota","message":"secret"}}`, true, false},
		{"model limit", 200, 429, `{"error":{"type":"rate_limit_error"}}`, false, false},
		{"queue", 200, 429, `{"error":{"type":"UserSessionLimitExceeded","code":"403"}}`, false, false},
		{"client", 200, 400, `{"error":{"type":"invalid_request_error"}}`, false, true},
		{"model", 200, 404, `{"error":{"type":"invalid_request_error","code":"model_not_found"}}`, false, false},
		{"stream refusal", 200, 401, ": ping\n\nevent: error\ndata: {\"error\":{\"type\":\"authentication_error\",\"message\":\"secret\"}}\n\n", true, false},
		{"responses", 200, 429, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\"}}}\n\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				resp := testResult(t, tc.httpStatus, tc.body)
				resp.Header.Set("Retry-After", "73")
				var err error
				if stream {
					result, errStream := executionStream(t.Context(), "openai", resp)
					err = errStream
					if len(result.Headers) != 0 {
						t.Fatal("unsafe stream headers")
					}
					if err == nil {
						for chunk := range result.Chunks {
							if err != nil || chunk.Err == nil || len(chunk.Payload) != 0 {
								t.Fatalf("unexpected stream delivery: %+v", chunk)
							}
							err = chunk.Err
						}
					}
				} else {
					result, errExecute := executionResponse(t.Context(), "openai", resp)
					err = errExecute
					if len(result.Payload) != 0 {
						t.Fatal("refusal body leaked")
					}
				}
				var failure *resultError
				if !errors.As(err, &failure) || failure.StatusCode() != tc.status || failure.IsCredentialScoped() != tc.account || failure.IsRequestScoped() != tc.request || failure.RetryAfter() == nil || *failure.RetryAfter() != 73*time.Second || strings.Contains(failure.Error(), "secret") {
					t.Fatalf("stream=%v: wrong classification: %#v", stream, err)
				}
			}
		})
	}
}

func TestExecutionResultStreamingImmediateAndNoReplay(t *testing.T) {
	const text = `{"choices":[{"delta":{"content":"雪"}}]}`
	sendFailure := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "secret")
		_, _ = io.WriteString(w, ": ping\r\n\r\ndata: {\"choices\":\r\ndata: [{\"delta\":{\"content\":\"雪\"}}]}\r\n\r\n")
		w.(http.Flusher).Flush()
		select {
		case <-sendFailure:
		case <-req.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"retry_after\":12,\"message\":\"secret\"},\"usage\":{\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executionStream(ctx, "openai", resp)
	if err != nil {
		t.Fatal(err)
	}
	first := <-result.Chunks
	if len(result.Headers) != 0 || first.Err != nil || string(first.Payload) != "data: "+strings.Replace(text, ":[", ": [", 1)+"\n\n" {
		t.Fatalf("first frame: %q %v", first.Payload, first.Err)
	}
	close(sendFailure)
	last := <-result.Chunks
	var failure *resultError
	if !errors.As(last.Err, &failure) || failure.StatusCode() != 429 || !failure.IsRequestStop() || failure.RetryAfter() == nil || *failure.RetryAfter() != 12*time.Second || strings.Contains(string(last.Payload), "secret") {
		t.Fatalf("stream failure: %+v", last)
	}
	var usage helps.StreamUsageBuffer
	helps.ObservePluginExecutorStreamUsage("openai", last.Payload, &usage)
	if detail, ok := usage.Detail(); !ok || detail.OutputTokens != 3 {
		t.Fatalf("missing failure usage: %+v", detail)
	}
	if _, ok := <-result.Chunks; ok {
		t.Fatal("output after failure")
	}
}

func TestExecutionResultRejectsInvalidAndTruncated(t *testing.T) {
	for _, tc := range []struct{ format, body string }{
		{"openai", `{}`},
		{"openai", `{"choices":[{"delta":{"content":"not JSON result"}}]}`},
		{"openai", "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"},
		{"openai", "data: {}\n\ndata: [DONE]\n\n"},
		{"openai", "data: {\"choices\":[{\"delta\":{\"content\":\"\xff\"}}]}\n\ndata: [DONE]\n\n"},
		{"openai-response", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n"},
		{"claude", "data: {\"type\":\"message_start\",\"message\":{\"type\":\"message\"}}\n\n"},
		{"claude", "event: message_stop\ndata: not-json\n\n"},
	} {
		stream, err := executionStream(t.Context(), tc.format, testResult(t, 200, tc.body))
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range stream.Chunks {
			err = chunk.Err
		}
		var failure *resultError
		if !errors.As(err, &failure) || !failure.IsRequestStop() || !failure.IsRequestScoped() || failure.IsCredentialScoped() {
			t.Fatalf("expected non-replayable error for %q, got %v", tc.body, err)
		}
	}
}

func TestExecutionResultStreamsToolsAndUsage(t *testing.T) {
	for _, tc := range []struct {
		format string
		events []string
	}{
		{"openai", []string{
			`{"choices":[{"delta":{"content":"雪","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"lookup","arguments":"{\"k\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		}},
		{"openai-response", []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"a","name":"lookup"}}`,
			`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}`,
			`{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`,
		}},
		{"claude", []string{
			`{"type":"message_start","message":{"type":"message","content":[],"usage":{"input_tokens":7}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"lookup","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`,
			`{"type":"message_stop"}`,
		}},
	} {
		t.Run(tc.format, func(t *testing.T) {
			var stream strings.Builder
			stream.WriteString(": heartbeat\n\n")
			for _, event := range tc.events {
				if kind := ojson.Get(event, "type").Str; kind != "" {
					stream.WriteString("event: " + kind + "\n")
				}
				stream.WriteString("data: " + event + "\n\n")
			}
			if tc.format == "openai" {
				stream.WriteString("data: [DONE]\n\n")
			}
			result, err := executionStream(t.Context(), tc.format, testResult(t, 200, stream.String()))
			if err != nil {
				t.Fatal(err)
			}
			var usage helps.StreamUsageBuffer
			i := 0
			for chunk := range result.Chunks {
				if chunk.Err != nil || i >= len(tc.events) || string(chunk.Payload) != "data: "+tc.events[i]+"\n\n" {
					t.Fatalf("unexpected frame %d: %q %v", i, chunk.Payload, chunk.Err)
				}
				helps.ObservePluginExecutorStreamUsage(tc.format, chunk.Payload, &usage)
				i++
			}
			if i != len(tc.events) {
				t.Fatalf("received %d of %d events", i, len(tc.events))
			}
			if detail, ok := usage.Detail(); !ok || detail.InputTokens != 7 || detail.OutputTokens != 3 {
				t.Fatalf("lost stream usage: %+v", detail)
			}
		})
	}
}

func TestExecutionResultAggregateTruncationPreservesUsage(t *testing.T) {
	body := "data: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"usage\":{\"input_tokens\":7}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n"
	result, err := executionResponse(t.Context(), "claude", testResult(t, 200, body))
	var failure *resultError
	if !errors.As(err, &failure) || !failure.IsRequestStop() || !failure.IsStreamTruncated() {
		t.Fatalf("missing terminal was not rejected: %v", err)
	}
	if usage := helps.ParsePluginExecutorResponseUsage("claude", result.Payload); usage.InputTokens != 7 || usage.OutputTokens != 3 {
		t.Fatalf("lost aggregate usage: %+v", usage)
	}
}

func TestExecutionResultBoundsSSE(t *testing.T) {
	line := "data: " + strings.Repeat(" ", 64<<10) + "\n"
	body := strings.Repeat(line, maxResultEvent/(64<<10)+1) + "\ndata: [DONE]\n\n"
	resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	_, err := executionResponse(t.Context(), "openai", resp)
	var failure *resultError
	if !errors.As(err, &failure) || !failure.IsRequestStop() || !strings.Contains(failure.Error(), "oversized") {
		t.Fatalf("missing data-line aggregate limit: %v", err)
	}
}

func TestExecutionResultCancellationClosesRead(t *testing.T) {
	for _, stream := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		pr, pw := io.Pipe()
		body := &resultTestBody{ReadCloser: pr}
		resp := &http.Response{StatusCode: 200, Body: body}
		done := make(chan error, 1)
		go func() {
			if stream {
				result, err := executionStream(ctx, "openai", resp)
				if err == nil {
					for chunk := range result.Chunks {
						err = chunk.Err
					}
				}
				done <- err
			} else {
				_, err := executionResponse(ctx, "openai", resp)
				done <- err
			}
		}()
		if _, err := io.WriteString(pw, "data: {"); err != nil {
			t.Fatal(err)
		}
		cancel()
		err := <-done
		_ = pw.Close()
		if body.closed.Load() != 1 || !stream && !errors.Is(err, context.Canceled) || stream && err != nil {
			t.Fatalf("stream=%v, closed=%d, err=%v", stream, body.closed.Load(), err)
		}
	}
}
