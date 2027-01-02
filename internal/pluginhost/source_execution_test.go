package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type sourceTestExecutor struct {
	fakeExecutor
	formats map[string]string
}

func (e *sourceTestExecutor) ExecutionFormat(model string) (string, bool) {
	format, ok := e.formats[model]
	return format, ok
}

func sourceTestAdapter(exec *sourceTestExecutor) (*executorAdapter, *coreauth.Auth) {
	const provider = "magpie-test-execution"
	record := normalizeTestCapabilityRecord(capabilityRecord{
		id: "js-test-execution", source: &sourceLease{generation: 7},
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			Executor: exec, ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		}},
	})
	h := newHostWithRecords(record)
	h.sourced = map[string]capabilityRecord{record.id: record}
	a := newExecutorAdapterRegistration(h, record, provider, exec).adapter
	gate := accountCatalogGate(func(auth *coreauth.Auth, generation uint64) bool {
		return auth.Metadata["magpie_revision"] == "current" && generation == 7
	})
	a.catalogGate.Store(&gate)
	return a, &coreauth.Auth{
		ID: "account-a", Provider: provider,
		Metadata: map[string]any{"magpie_instance": record.id, "magpie_revision": "current", "magpie_execution": true},
	}
}

func TestSourceExecutionRequiresLiveAccountAndExactModel(t *testing.T) {
	exec := &sourceTestExecutor{formats: map[string]string{"org/model": "openai"}}
	exec.execute = func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
		t.Fatal("unapproved execution reached source")
		return pluginapi.ExecutorResponse{}, nil
	}
	exec.countTokens = exec.execute
	exec.executeStream = func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
		t.Fatal("unapproved stream reached source")
		return pluginapi.ExecutorStreamResponse{}, nil
	}
	exec.httpRequest = func(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
		t.Fatal("generic HTTP reached source")
		return pluginapi.ExecutorHTTPResponse{}, nil
	}
	a, auth := sourceTestAdapter(exec)
	req := coreexecutor.Request{Model: "org/model", Payload: []byte(`{"messages":[]}`)}
	opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	if !a.AllowsPluginAccount(auth) {
		t.Fatal("active owner denied its published account")
	}
	for _, mutate := range []func(*coreauth.Auth){
		func(b *coreauth.Auth) { b.Provider = "magpie-other" },
		func(b *coreauth.Auth) { b.Metadata["magpie_execution"] = "true" },
		func(b *coreauth.Auth) { b.Metadata["magpie_instance"] = "other" },
		func(b *coreauth.Auth) { b.Metadata["magpie_revision"] = "stale" },
		func(b *coreauth.Auth) { b.Disabled = true },
	} {
		invalid := auth.Clone()
		mutate(invalid)
		if a.AllowsPluginAccount(invalid) {
			t.Fatal("foreign, stale or disabled account admitted")
		}
		if _, err := a.Execute(t.Context(), invalid, req, opts); err == nil {
			t.Fatal("Execute accepted invalid account")
		}
		if _, err := a.ExecuteStream(t.Context(), invalid, req, opts); err == nil {
			t.Fatal("ExecuteStream accepted invalid account")
		}
		if _, err := a.CountTokens(t.Context(), invalid, req, opts); err == nil {
			t.Fatal("CountTokens accepted invalid account")
		}
	}
	if _, err := a.HttpRequest(t.Context(), auth, httptest.NewRequest(http.MethodPost, "/", nil)); err == nil {
		t.Fatal("source account admitted to generic HTTP proxy")
	}
	if _, err := a.Execute(t.Context(), nil, req, opts); err == nil {
		t.Fatal("anonymous static execution accepted")
	}
	for _, model := range []string{"ORG/model", "model", "magpie-test-execution/org/model"} {
		unapproved := req
		unapproved.Model = model
		if _, err := a.Execute(t.Context(), auth, unapproved, opts); err == nil {
			t.Fatalf("unapproved model %q accepted", model)
		}
	}
	if _, err := a.Execute(t.Context(), auth, req, coreexecutor.Options{ResponseFormat: "unknown"}); err == nil {
		t.Fatal("missing reverse translation silently accepted")
	}
	live := a.host.sourced[a.pluginID]
	live.source = &sourceLease{generation: 8}
	a.host.sourced[a.pluginID] = live
	if a.AllowsPluginAccount(auth) {
		t.Fatal("retired adapter retained access after same-artifact reload")
	}
}

func TestSourceExecutionDefersPayloadRulesUntilHTTP(t *testing.T) {
	upstream := newPayloadUpstream(t)
	exec := &sourceTestExecutor{formats: map[string]string{"claude-model": "openai"}}
	a, auth := sourceTestAdapter(exec)
	cfg := payloadRulesConfig("openai", "openai", map[string]any{"max_tokens": 64})
	cfg.Payload.Filter[0].Params = []string{"messages.0", "secret"}
	a.host.runtimeConfig = cfg
	var finalized int
	send := func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.HTTPResponse, error) {
		doc := ojson.NewDoc(req.Payload)
		if !SourceExecutionContext(ctx) || req.Model != "claude-model" || doc.Get("model").String() != req.Model || doc.Get("reasoning_effort").String() != "high" {
			t.Fatalf("wrong source context or canonical model/thinking: %s", req.Payload)
		}
		if doc.Get("defaulted").Exists() || doc.Get("max_tokens").Int() != 8 || doc.Get("messages.0.content").String() != "drop" {
			t.Fatalf("payload rules ran before loader rewrite: %s", req.Payload)
		}
		if err := doc.Set("secret", "loader-added"); err != nil {
			t.Fatal(err)
		}
		if err := doc.Set("max_tokens", 16); err != nil {
			t.Fatal(err)
		}
		helps.FinalizePayloadDoc(ctx, doc)
		return req.HTTPClient.Do(ctx, pluginapi.HTTPRequest{Method: http.MethodPost, URL: upstream.URL, Body: doc.Bytes()})
	}
	exec.execute = func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
		resp, err := send(ctx, req)
		return pluginapi.ExecutorResponse{Payload: resp.Body}, err
	}
	exec.executeStream = func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
		_, err := send(ctx, req)
		return sourceTestStream(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`), err
	}
	req := coreexecutor.Request{Model: "claude-model(high)", Payload: []byte(`{"model":"public/claude-model(high)","max_tokens":8,"reasoning_effort":"low","messages":[{"role":"user","content":"drop"},{"role":"user","content":"keep"}]}`)}
	opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Metadata: map[string]any{
		coreexecutor.FinalizedResponseFormatCallbackMetadataKey: func(string) { finalized++ },
	}}
	for i, stream := range []bool{false, true} {
		if stream {
			result, err := a.ExecuteStream(t.Context(), auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
		} else if _, err := a.Execute(t.Context(), auth, req, opts); err != nil {
			t.Fatal(err)
		}
		sent := ojson.NewDoc(upstream.last(t))
		if finalized != i+1 || !sent.Get("defaulted").Bool() || sent.Get("max_tokens").Int() != 64 || sent.Get("secret").Exists() ||
			sent.Get("messages.0.content").String() != "keep" || sent.Get("messages.1").Exists() || sent.Get("stream").Bool() != stream {
			t.Fatalf("stream=%t, finalizer calls=%d, sent=%s", stream, finalized, sent.String())
		}
	}
}

func TestSourceExecutionNativeExecutorKeepsEarlyFinalization(t *testing.T) {
	h := New()
	h.runtimeConfig = payloadRulesConfig("openai", "openai", map[string]any{"max_tokens": 64})
	exec := &sourceTestExecutor{formats: map[string]string{"claude-model": "claude"}}
	exec.execute = func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
		if SourceExecutionContext(ctx) || req.Format != "openai" || ojson.GetBytesNoCopy(req.Payload, "max_tokens").Int() != 64 {
			t.Fatalf("native executor received deferred or wrong protocol payload: %s", req.Payload)
		}
		return pluginapi.ExecutorResponse{Payload: []byte(`{"choices":[]}`)}, nil
	}
	formats := []sdktranslator.Format{sdktranslator.FormatOpenAI}
	a := newCurrentExecutorAdapterForTest(h, "native", exec, formats, formats)
	req := coreexecutor.Request{Model: "claude-model", Payload: []byte(`{"messages":[],"max_tokens":8}`)}
	if _, err := a.Execute(t.Context(), nil, req, coreexecutor.Options{}); err != nil {
		t.Fatal(err)
	}
	_, auth := sourceTestAdapter(exec)
	if _, err := a.Execute(t.Context(), auth, req, coreexecutor.Options{}); err == nil {
		t.Fatal("native adapter received a source credential")
	}
}

func TestSourceExecutionPerModelTranslation(t *testing.T) {
	exec := &sourceTestExecutor{formats: map[string]string{"org/chat": "openai", "org/responses": "openai-response", "org/messages": "claude"}}
	a, auth := sourceTestAdapter(exec)
	for _, tc := range []struct {
		model, input, request, toolPath, response, outputPath string
	}{
		{"org/chat", "claude", `{"messages":[{"role":"user","content":"go"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`, "tools.0.function.name",
			`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_A","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, "content.0.id"},
		{"org/responses", "openai", `{"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`, "tools.0.name",
			`{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_A","name":"lookup","arguments":"{}"}]}`, "choices.0.message.tool_calls.0.id"},
		{"org/messages", "openai-response", `{"input":"go","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`, "tools.0.name",
			`{"type":"message","role":"assistant","id":"msg_1","content":[{"type":"tool_use","id":"call_A","name":"lookup","input":{}}],"stop_reason":"tool_use"}`, "output.0.call_id"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			exec.execute = func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				if !SourceExecutionContext(ctx) || req.Format != exec.formats[tc.model] || req.Model != tc.model || ojson.GetBytesNoCopy(req.Payload, tc.toolPath).String() != "lookup" {
					t.Fatalf("wrong request for %s: format=%s, payload=%s", tc.model, req.Format, req.Payload)
				}
				return pluginapi.ExecutorResponse{Payload: []byte(tc.response)}, nil
			}
			req := coreexecutor.Request{Model: tc.model, Payload: []byte(tc.request)}
			opts := coreexecutor.Options{SourceFormat: sdktranslator.Format(tc.input)}
			resp, err := a.Execute(t.Context(), auth, req, opts)
			if err != nil || ojson.GetBytesNoCopy(resp.Payload, tc.outputPath).String() != "call_A" {
				t.Fatalf("tool call was not translated back: %v, payload=%s", err, resp.Payload)
			}
		})
	}
}

func sourceTestStream(events ...string) pluginapi.ExecutorStreamResponse {
	chunks := make(chan pluginapi.ExecutorStreamChunk, len(events))
	for _, event := range events {
		chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: " + event + "\n\n")}
	}
	close(chunks)
	return pluginapi.ExecutorStreamResponse{Chunks: chunks}
}

func TestSourceExecutionStreamNamedEvents(t *testing.T) {
	for format, event := range map[string]string{"claude": "message_stop", "openai-response": "response.completed"} {
		exec := &sourceTestExecutor{formats: map[string]string{"m": format}}
		exec.executeStream = func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			if !SourceExecutionContext(ctx) || !req.Stream {
				t.Fatal("stream did not receive inference context with nil config")
			}
			return sourceTestStream(`{"type":"` + event + `"}`), nil
		}
		a, auth := sourceTestAdapter(exec)
		result, err := a.ExecuteStream(t.Context(), auth, coreexecutor.Request{Model: "m", Payload: []byte(`{}`)}, coreexecutor.Options{SourceFormat: sdktranslator.Format(format)})
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			output.Write(chunk.Payload)
		}
		if want := "event: " + event + "\ndata: {\"type\":\"" + event + "\"}\n\n"; output.String() != want {
			t.Fatalf("%s stream = %q, want %q", format, output.String(), want)
		}
	}
}

func TestSourceExecutionTranslatesStreamedToolArguments(t *testing.T) {
	exec := &sourceTestExecutor{formats: map[string]string{"m": "openai"}}
	a, auth := sourceTestAdapter(exec)
	exec.executeStream = func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
		if len(req.Headers) != 0 || len(req.OriginalRequest) != 0 || len(req.Query) != 0 {
			t.Fatal("downstream request details crossed the source boundary")
		}
		return sourceTestStream(
			`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_A","type":"function","function":{"name":"lookup","arguments":"{\"a\":"}}]}}]}`,
			`{"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"id":"c","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7}}`,
		), nil
	}
	req := coreexecutor.Request{Model: "m", Payload: []byte(`{"messages":[{"role":"user","content":"go"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`)}
	opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: http.Header{"X-Client": {"private"}}, OriginalRequest: req.Payload}
	result, err := a.ExecuteStream(t.Context(), auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var args strings.Builder
	var id string
	var stops int
	var tokens int64
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for line := range bytes.SplitSeq(chunk.Payload, []byte("\n")) {
			data := helps.ExtractStreamJSONPayload(line)
			switch ojson.GetBytesNoCopy(data, "type").String() {
			case "content_block_start":
				id = ojson.GetBytesNoCopy(data, "content_block.id").String()
			case "content_block_delta":
				args.WriteString(ojson.GetBytesNoCopy(data, "delta.partial_json").String())
			case "message_delta":
				tokens = ojson.GetBytesNoCopy(data, "usage.output_tokens").Int()
			case "message_stop":
				stops++
			}
		}
	}
	if id != "call_A" || args.String() != `{"a":1}` || stops != 1 || tokens != 7 {
		t.Fatalf("translated tool id=%q args=%q stops=%d tokens=%d", id, args.String(), stops, tokens)
	}
}

func TestSourceExecutionErrorsPreserveUsageWithoutSuccessTail(t *testing.T) {
	exec := &sourceTestExecutor{formats: map[string]string{"m": "openai"}}
	a, auth := sourceTestAdapter(exec)
	a.provider, auth.Provider = "magpie-test-failures", "magpie-test-failures"
	capture := newTestUsageCapturePlugin(auth.Provider)
	registerTestUsagePlugin(t, "source-execution-errors", capture)
	failure := errors.New("upstream failure")
	const metering = `{"usage":{"prompt_tokens":13,"completion_tokens":4,"total_tokens":17}}`
	exec.execute = func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
		return pluginapi.ExecutorResponse{Payload: []byte(metering)}, failure
	}
	exec.executeStream = func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
		chunks := make(chan pluginapi.ExecutorStreamChunk, 2)
		chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: " + `{"id":"text","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}` + "\n\n")}
		chunks <- pluginapi.ExecutorStreamChunk{Err: failure, Payload: []byte("data: " + metering + "\n\n")}
		close(chunks)
		return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
	}
	req := coreexecutor.Request{Model: "m", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	if resp, err := a.Execute(t.Context(), auth, req, opts); !errors.Is(err, failure) || len(resp.Payload) != 0 {
		t.Fatalf("nonstream error = %v, payload=%q", err, resp.Payload)
	}
	result, err := a.ExecuteStream(t.Context(), auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	var streamErr error
	for chunk := range result.Chunks {
		if streamErr != nil {
			t.Fatal("output after terminal error")
		}
		output.Write(chunk.Payload)
		streamErr = chunk.Err
	}
	if !errors.Is(streamErr, failure) || !strings.Contains(output.String(), "partial") || strings.Contains(output.String(), "message_stop") || strings.Contains(output.String(), "prompt_tokens") {
		t.Fatalf("stream error = %v, output=%q", streamErr, output.String())
	}
	for range 2 {
		rec := capture.waitRecord(t, time.Second)
		if !rec.Failed || rec.Detail.TotalTokens != 17 {
			t.Fatalf("wrong failure usage: failed=%t tokens=%d", rec.Failed, rec.Detail.TotalTokens)
		}
	}
	drainTestUsageQueue(t)
	if len(capture.records) != 0 {
		t.Fatal("duplicate usage after failure")
	}
}
