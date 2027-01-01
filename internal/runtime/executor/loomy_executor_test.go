package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestLoomyExecutorIdentifier(t *testing.T) {
	exec := NewLoomyExecutor(nil)
	if got := exec.Identifier(); got != constant.Loomy {
		t.Fatalf("Identifier() = %q, want %q", got, constant.Loomy)
	}
}

func TestLoomyRequestToFormatIsAlwaysOpenAI(t *testing.T) {
	exec := NewLoomyExecutor(nil)
	for _, source := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse} {
		if got := exec.RequestToFormat(cliproxyexecutor.Request{}, cliproxyexecutor.Options{SourceFormat: source}); got != sdktranslator.FormatOpenAI {
			t.Fatalf("RequestToFormat(%q) = %q, want openai", source, got)
		}
	}
}

func TestLoomyChatURLUsesCredentialBaseURL(t *testing.T) {
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://gateway.example/api/v1/"}}
	want := "https://gateway.example/api/v1/chat/completions"
	if got := loomyChatURL(auth); got != want {
		t.Fatalf("chat URL = %q, want %q", got, want)
	}
	if got := loomyChatURL(nil); got != loomyauth.APIBase+"/chat/completions" {
		t.Fatalf("default chat URL = %q", got)
	}
}

func TestLoomySessionPrefersAccessToken(t *testing.T) {
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"access_token": "session-a", "api_key": "session-b"}}
	if got := loomySession(auth); got != "session-a" {
		t.Fatalf("session = %q", got)
	}
	meta := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": "session-c"}}
	if got := loomySession(meta); got != "session-c" {
		t.Fatalf("metadata session = %q", got)
	}
}

// TestLoomyInBandErrorDetectsEnvelopeAndFrame verifies both documented shapes,
// because publishing either as success would return an empty completion.
func loomyInBandError(line []byte) (error, bool) {
	var frames helps.LoomyStream
	data, _ := frames.Frame(line)
	failure := loomyUpstreamError(http.StatusOK, nil, data)
	return failure, failure != nil
}

func TestLoomyInBandErrorDetectsEnvelopeAndFrame(t *testing.T) {
	envelope := []byte(`{"code":"100002","desc":"缺少 token"}`)
	errEnvelope, okEnvelope := loomyInBandError(envelope)
	if !okEnvelope {
		t.Fatal("bare error envelope not detected")
	}
	// A stale session must map to 401 so the manager stops selecting it instead
	// of cooling the model as a transient failure.
	if status, _ := errEnvelope.(interface{ StatusCode() int }); status == nil || status.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("auth envelope classification = %#v", errEnvelope)
	}
	if scoped, _ := errEnvelope.(interface{ IsCredentialScoped() bool }); scoped == nil || !scoped.IsCredentialScoped() {
		t.Fatalf("auth envelope is not credential scoped: %#v", errEnvelope)
	}

	// A parameter error must not cool a model.
	badRequest, okBadRequest := loomyInBandError([]byte(`{"code":"100001","desc":"未知 task key"}`))
	if !okBadRequest {
		t.Fatal("bad-request envelope not detected")
	}
	if status, _ := badRequest.(interface{ StatusCode() int }); status == nil || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("bad-request classification = %#v", badRequest)
	}

	frame := []byte(`data:{"error":{"code":"invalid_model_error","message":"Unsupported model \"x\""}}`)
	err, ok := loomyInBandError(frame)
	if !ok {
		t.Fatal("SSE error frame not detected")
	}
	if !strings.Contains(err.Error(), "Unsupported model") {
		t.Fatalf("error message = %q", err.Error())
	}

	if _, okNormal := loomyInBandError([]byte(`data:{"choices":[{"delta":{"content":"hi"}}]}`)); okNormal {
		t.Fatal("a normal chunk must not be read as an error")
	}
	if _, okSuccess := loomyInBandError([]byte(`{"code":"000000","data":{"ok":true}}`)); okSuccess {
		t.Fatal("a success envelope must not be read as an error")
	}
}

// TestLoomyQuotaRejectionIsCredentialScoped pins that a points rejection cools
// the credential rather than a single model.
func TestLoomyQuotaRejectionIsCredentialScoped(t *testing.T) {
	err, ok := loomyInBandError([]byte(`data:{"error":{"message":"积分不足"}}`))
	if !ok {
		t.Fatal("quota rejection not detected")
	}
	scoped, isScoped := err.(interface{ IsCredentialScoped() bool })
	if !isScoped || !scoped.IsCredentialScoped() {
		t.Fatalf("quota error is not credential scoped: %#v", err)
	}
	status, isStatus := err.(interface{ StatusCode() int })
	if !isStatus || status.StatusCode() != http.StatusPaymentRequired {
		t.Fatalf("quota status = %#v", err)
	}
	// The HTTP-error path must agree with the in-band path.
	upstream := loomyUpstreamError(http.StatusOK, nil, []byte(`{"error":{"message":"余额不足"}}`))
	upstreamScoped, okScoped := upstream.(interface{ IsCredentialScoped() bool })
	if !okScoped || !upstreamScoped.IsCredentialScoped() {
		t.Fatalf("HTTP quota error is not credential scoped: %#v", upstream)
	}
}

func TestLoomyAggregateChunksFolds(t *testing.T) {
	raw := []byte(`{"id":"a","object":"chat.completion.chunk","model":"spark-x","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}
{"id":"a","object":"chat.completion.chunk","model":"spark-x","choices":[{"index":0,"delta":{"content":"hello "}}]}
{"id":"a","object":"chat.completion.chunk","model":"spark-x","choices":[{"index":0,"delta":{"content":"loomy"},"finish_reason":"stop"}]}`)
	out := loomyAggregateChunks(raw)
	if got := ojson.GetBytes(out, "object").String(); got != "chat.completion" {
		t.Fatalf("object = %q (payload=%s)", got, out)
	}
	if got := ojson.GetBytes(out, "choices.0.message.content").String(); got != "hello loomy" {
		t.Fatalf("content = %q", got)
	}
	if got := ojson.GetBytes(out, "choices.0.finish_reason").String(); got != "stop" {
		t.Fatalf("finish_reason = %q", got)
	}
}

// TestLoomyExecuteSendsBothAuthHeaders pins the header split: the chat endpoint
// requires Bearer and the desktop client also sends `token`.
func TestLoomyExecuteSendsBothAuthHeaders(t *testing.T) {
	var upstreamURL, bearer, tokenHeader, body string
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		upstreamURL = req.URL.String()
		bearer = req.Header.Get("Authorization")
		tokenHeader = req.Header.Get("token")
		raw, _ := io.ReadAll(req.Body)
		body = string(raw)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				`data:{"id":"a","object":"chat.completion.chunk","model":"spark-x","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n" +
					`data:{"id":"a","object":"chat.completion.chunk","model":"spark-x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
					"data:[DONE]\n\n",
			)),
		}, nil
	}))

	exec := NewLoomyExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.Loomy,
		Attributes: map[string]string{"access_token": "session-xyz", "base_url": "https://gateway.example/api/v1"},
	}
	payload := []byte(`{"model":"spark-x","messages":[{"role":"user","content":"hi"}]}`)
	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "spark-x", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if upstreamURL != "https://gateway.example/api/v1/chat/completions" {
		t.Fatalf("upstreamURL = %q", upstreamURL)
	}
	if bearer != "Bearer session-xyz" {
		t.Fatalf("Authorization = %q", bearer)
	}
	if tokenHeader != "session-xyz" {
		t.Fatalf("token header = %q", tokenHeader)
	}
	if ojson.GetBytes([]byte(body), "stream").Raw != "true" {
		t.Fatalf("expected streaming upstream request: %s", body)
	}
	if got := ojson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "hello" {
		t.Fatalf("response content = %q (payload=%s)", got, resp.Payload)
	}
}

func TestLoomyExecuteTranslatesAnthropicClient(t *testing.T) {
	var body []byte
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				`data:{"id":"a","created":1,"model":"spark-x","object":"chat.completion.chunk","usage":null,"choices":[{"index":0,"finish_reason":null,"delta":{"role":"assistant","content":"hello"},"message":null}]}` + "\n\n" +
					`data:{"id":"a","created":1,"model":"spark-x","object":"chat.completion.chunk","choices":[{"index":0,"finish_reason":"stop","delta":{}}]}` + "\n\n" +
					"data:[DONE]\n\n",
			)),
		}, nil
	}))

	exec := NewLoomyExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.Loomy,
		Attributes: map[string]string{"access_token": "session-xyz", "base_url": "https://gateway.example/api/v1"},
	}
	payload := []byte(`{"model":"spark-x","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "spark-x", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if got := ojson.GetBytes(body, "model").String(); got != "spark-x" {
		t.Fatalf("upstream model = %q (body=%s)", got, body)
	}
	if got := ojson.GetBytes(resp.Payload, "content.0.text").String(); got != "hello" {
		t.Fatalf("response content = %q (payload=%s)", got, resp.Payload)
	}
}

func TestLoomyExecutePreservesUpstreamStatus(t *testing.T) {
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		_, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"30"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limited"}}`)),
		}, nil
	}))

	exec := NewLoomyExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.Loomy,
		Attributes: map[string]string{"access_token": "session-xyz", "base_url": "https://gateway.example/api/v1"},
	}
	payload := []byte(`{"model":"spark-x","messages":[{"role":"user","content":"hi"}]}`)
	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "spark-x", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if errExec == nil {
		t.Fatal("expected an error for a 429 upstream response")
	}
	status, ok := errExec.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("error = %#v", errExec)
	}
	retryAfter, okRetry := errExec.(interface{ RetryAfter() *time.Duration })
	if !okRetry || retryAfter.RetryAfter() == nil || *retryAfter.RetryAfter() != 30*time.Second {
		t.Fatalf("Retry-After not preserved: %#v", errExec)
	}
}

// TestLoomyRefreshReportsExpiredSessionAsUnauthorized pins that a dead session is
// terminal rather than retried: Loomy cannot rotate it.
func TestLoomyRefreshReportsExpiredSessionAsUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":"100002","desc":"缺少 token"}`))
	}))
	defer server.Close()

	exec := NewLoomyExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.Loomy,
		Attributes: map[string]string{"access_token": "stale", "base_url": server.URL},
	}
	_, errRefresh := exec.Refresh(context.Background(), auth)
	if errRefresh == nil {
		t.Fatal("expired session reported as refreshed")
	}
	status, ok := errRefresh.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("refresh error = %#v", errRefresh)
	}
}

func TestLoomyRefreshKeepsLiveSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("token") != "live" {
			t.Errorf("probe token header = %q", r.Header.Get("token"))
		}
		_, _ = w.Write([]byte(`{"code":"000000","data":{"balance":1}}`))
	}))
	defer server.Close()

	exec := NewLoomyExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider:   constant.Loomy,
		Attributes: map[string]string{"access_token": "live", "base_url": server.URL},
	}
	refreshed, errRefresh := exec.Refresh(context.Background(), auth)
	if errRefresh != nil {
		t.Fatalf("Refresh() error = %v", errRefresh)
	}
	if refreshed == nil || refreshed.Metadata["last_refresh"] == nil {
		t.Fatalf("refresh did not record last_refresh: %#v", refreshed)
	}
}

func TestLoomyRestrictionStopsManagerReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "json"
		if stream {
			name = "sse"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, ": keepalive\n\nevent: error\ndata: "+`{"message":"account restricted"}`+"\n\n")
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"code":90123,"desc":"账号受限"}`)
				}
			}))
			defer server.Close()
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			manager.RegisterExecutor(NewLoomyExecutor(&config.Config{}))
			for _, id := range []string{t.Name() + "-1", t.Name() + "-2"} {
				a := &cliproxyauth.Auth{ID: id, Provider: constant.Loomy, Status: cliproxyauth.StatusActive, Attributes: map[string]string{"access_token": "test", "base_url": server.URL}}
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatal(errReg)
				}
				registry.GetGlobalRegistry().RegisterClient(id, constant.Loomy, []*registry.ModelInfo{{ID: "loomy-risk-test"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			req := cliproxyexecutor.Request{Model: "loomy-risk-test", Payload: []byte(`{"model":"loomy-risk-test","messages":[{"role":"user","content":"hi"}]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream, OriginalRequest: req.Payload}
			var err error
			if stream {
				var result *cliproxyexecutor.StreamResult
				result, err = manager.ExecuteStream(context.Background(), []string{constant.Loomy}, req, opts)
				if err == nil {
					for chunk := range result.Chunks {
						if len(chunk.Payload) > 0 {
							t.Errorf("published a failure as output: %s", chunk.Payload)
						}
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
				}
			} else {
				_, err = manager.Execute(context.Background(), []string{constant.Loomy}, req, opts)
			}
			var status cliproxyexecutor.StatusError
			if !errors.As(err, &status) || status.StatusCode() != 403 || calls.Load() != 1 {
				t.Fatalf("calls=%d error=%v", calls.Load(), err)
			}
		})
	}
}

func TestLoomyWireModesAndPayloadOrder(t *testing.T) {
	const answer = `{"id":"chat-1","object":"chat.completion","model":"spark-x","choices":[{"index":0,"message":{"role":"assistant","content":"风控","tool_calls":[{"id":"call_a","type":"function","function":{"name":"run","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"points_consumed":3,"prompt_tokens":1,"completion_tokens":2}}`
	for _, stream := range []bool{false, true} {
		cfg := &config.Config{}
		cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "spark-x"}}, Params: map[string]any{"stream": false, "model": "override"}}}
		exec := NewLoomyExecutor(cfg)
		headers := http.Header{}
		headers.Set("Traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-00")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			for field, value := range map[string]string{"ChatId": "chat-1", "MsgId": "123", "TurnId": "turn-1", "X-Loomy-Request-Purpose": "chat.message", "Accept": "application/json"} {
				if r.Header.Get(field) != value {
					t.Errorf("wrong %s = %q", field, r.Header.Get(field))
				}
			}
			if trace := r.Header.Get("Traceparent"); !strings.HasPrefix(trace, "00-0123456789abcdef0123456789abcdef-") || !strings.HasSuffix(trace, "-00") || trace == headers.Get("Traceparent") {
				t.Errorf("unexpected trace %q", trace)
			}
			for _, key := range []string{"chat_id", "msg_id", "turn_id", "request_purpose"} {
				if ojson.GetBytes(raw, key).Exists() {
					t.Errorf("leaked %s into body", key)
				}
			}
			if ojson.GetBytes(raw, "stream").Raw != "false" || ojson.GetBytes(raw, "model").String() != "override" {
				t.Errorf("payload overwritten %s", raw)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(strings.Replace(answer, `"choices"`, "\n"+`"choices"`, 1)))}, nil
		}))
		req := cliproxyexecutor.Request{Model: "spark-x", Payload: []byte(`{"model":"spark-x","chat_id":"chat-1","msg_id":123,"turn_id":"turn-1","request_purpose":"chat.message","messages":[{"role":"user","content":"hi"}]}`)}
		opts := cliproxyexecutor.Options{Headers: headers, SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}
		start := helps.PayloadConfigEvaluationCount()
		if stream {
			result, err := exec.ExecuteStream(ctx, &cliproxyauth.Auth{}, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			var payload string
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				payload += string(chunk.Payload)
			}
			if ojson.Get(payload, "choices.0.delta.tool_calls.0.index").Raw != "0" || ojson.Get(payload, "usage.points_consumed").Int() != 3 {
				t.Fatal(payload)
			}
		} else {
			result, err := exec.Execute(ctx, &cliproxyauth.Auth{}, req, opts)
			if err != nil || ojson.GetBytes(result.Payload, "usage.points_consumed").Int() != 3 {
				t.Fatalf("payload=%s err=%v", result.Payload, err)
			}
		}
		if count := helps.PayloadConfigEvaluationCount() - start; count != 1 {
			t.Fatalf("payload evaluated %d times", count)
		}
	}
}

func TestLoomyErrorDetails(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   int
		stop   bool
		code   string
	}{
		{200, `{"error":{"code":100002,"message":"expired"}}`, 401, false, "100002"},
		{200, `{"code":"020002","msg":"expired"}`, 401, false, "020002"},
		{200, `{"error":{"code":402,"msg":"quota"}}`, 402, false, "quota"},
		{200, `{"code":100001,"desc":"bad parameter"}`, 400, true, "100001"},
		{200, `{"error":{"code":429,"message":"limited"}}`, 429, true, "429"},
		{403, `{"error":{"message":"forbidden"}}`, 502, false, "forbidden"},
		{401, `proxy denied`, 502, false, "proxy denied"},
		{403, `{"code":"020002","desc":"expired"}`, 401, false, "020002"},
		{401, `{"code":"100002","desc":"expired"}`, 401, false, "100002"},
		{403, `{"desc":"restricted","code":"account_restricted"}`, 403, true, "restricted"},
		{200, `{"error":{"code":"risk_control","message":"restricted"}}`, 403, true, "risk_control"},
		{200, `{"code":999,"desc":"积分不足"}`, 402, false, "999"},
	} {
		err := loomyUpstreamError(tc.status, http.Header{"Retry-After": {"23"}}, []byte(tc.body))
		se, ok := err.(statusErr)
		if !ok || se.StatusCode() != tc.want || se.IsRequestStop() != tc.stop || !strings.Contains(se.Error(), tc.code) || se.RetryAfter() == nil || *se.RetryAfter() != 23*time.Second {
			t.Errorf("%s: %#v", tc.body, err)
		}
	}
}

func TestLoomyBodySizeRefusal(t *testing.T) {
	const boundary = 3<<20 - 4096
	for _, tc := range []struct {
		status, sent int
		message      string
		want         int
	}{
		{400, boundary, "请求有误，请重试", 400},
		{400, boundary + 1, "请求有误，请重试", 413},
		{422, boundary + 1, "若多次出现请更新应用版本", 413},
		{422, boundary + 1, "bad model", 422},
		{413, 123, "entity too large", 413},
		{503, boundary + 1, "请求有误，请重试", 503},
	} {
		got := loomyChatRejection(tc.status, nil, []byte(tc.message), tc.sent).(statusErr)
		if got.StatusCode() != tc.want || tc.want == 413 && (!got.IsRequestStop() || !got.requestScoped || got.credentialScoped) {
			t.Errorf("%+v: %+v", tc, got)
		}
	}
}

func TestLoomyGatewayDenialAndLargeRequestThroughManager(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"proxy", 403}, {"oversized", 400}} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var attempts []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				defer mu.Unlock()
				attempts = append(attempts, r.Header.Get("token"))
				if len(attempts) == 1 {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"message":"请求有误，请重试"}`)
					return
				}
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			}))
			defer server.Close()
			const model = "loomy-gateway-test"
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			manager.RegisterExecutor(NewLoomyExecutor(&config.Config{}))
			for _, id := range []string{t.Name() + "-a", t.Name() + "-b"} {
				a := &cliproxyauth.Auth{ID: id, Provider: constant.Loomy, Status: cliproxyauth.StatusActive, Attributes: map[string]string{"access_token": id, "base_url": server.URL}}
				if _, err := manager.Register(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(id, constant.Loomy, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			content := "hi"
			if tc.status == 400 {
				content = strings.Repeat("x", 3<<20)
			}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"loomy-gateway-test","messages":[{"role":"user","content":"` + content + `"}]}`)}
			resp, err := manager.Execute(t.Context(), []string{constant.Loomy}, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
			mu.Lock()
			defer mu.Unlock()
			if tc.status == 403 {
				if err != nil || len(attempts) != 2 || attempts[0] == attempts[1] || ojson.GetBytes(resp.Payload, "choices.0.message.content").String() != "ok" {
					t.Fatalf("attempts=%v err=%v", attempts, err)
				}
				return
			}
			var status cliproxyexecutor.StatusError
			if !errors.As(err, &status) || status.StatusCode() != 413 || len(attempts) != 1 {
				t.Fatalf("attempts=%v err=%v", attempts, err)
			}
			first, _ := manager.GetByID(attempts[0])
			if blocked, reason, _ := cliproxyauth.ModelAvailability(first, model, time.Now()); blocked {
				t.Fatalf("request error blocked account: %s", reason)
			}
		})
	}
}

func TestLoomyRedirectDoesNotForwardSession(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed gateway redirect") }))
	defer other.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, 307) }))
	defer gateway.Close()
	req, err := http.NewRequest(http.MethodGet, gateway.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := NewLoomyExecutor(&config.Config{}).HttpRequest(t.Context(), &cliproxyauth.Auth{Attributes: map[string]string{"access_token": "synthetic"}}, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Error(err)
	}
	if resp.StatusCode != 307 {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}
}

func TestLoomyRejectsTruncatedStream(t *testing.T) {
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(`data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}`))}, nil
	}))
	exec := NewLoomyExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: "spark-x", Payload: []byte(`{"model":"spark-x","messages":[]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	if _, err := exec.Execute(ctx, &cliproxyauth.Auth{}, req, opts); !cliproxyauth.IsRequestStopError(err) {
		t.Fatalf("partial completion: %v", err)
	}
	opts.Stream = true
	result, err := exec.ExecuteStream(ctx, &cliproxyauth.Auth{}, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		err = chunk.Err
	}
	if !cliproxyauth.IsRequestStopError(err) {
		t.Fatalf("partial stream: %v", err)
	}
}

func TestLoomyEstimatedExpiryThroughManager(t *testing.T) {
	for _, tc := range []struct {
		name, probe            string
		httpStatus, wantStatus int
	}{
		{"live", `{"code":"000000","data":{}}`, 200, 200},
		{"expired", `{"code":"020002","desc":"expired"}`, 200, 401},
		{"denied", `{"code":"000000","data":{}}`, 403, 502},
		{"rate limit", "limited", 429, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes, chats atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/points/records":
					probes.Add(1)
					if r.Method != "GET" || r.Header.Get("token") != "session" || r.Header.Get("Authorization") != "" {
						t.Error("bad probe")
					}
					w.WriteHeader(tc.httpStatus)
					_, _ = io.WriteString(w, tc.probe)
				case "/chat/completions":
					chats.Add(1)
					_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
				default:
					t.Error("unexpected path")
				}
			}))
			defer server.Close()
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			manager.RegisterExecutor(NewLoomyExecutor(&config.Config{}))
			issued := time.Date(2024, 1, 1, 0, 0, 0, 333000000, time.UTC)
			expired := loomyauth.SessionExpiry(issued).Format(time.RFC3339)
			a := &cliproxyauth.Auth{ID: t.Name(), Provider: constant.Loomy, Status: cliproxyauth.StatusActive, Metadata: map[string]any{
				"type": "loomy", "auth_kind": "oauth", "access_token": "session", "base_url": server.URL, "expired": expired, "timestamp": float64(issued.UnixMilli()),
			}}
			if _, err := manager.Register(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			const model = "loomy-expiry-test"
			registry.GetGlobalRegistry().RegisterClient(a.ID, constant.Loomy, []*registry.ModelInfo{{ID: model}})
			defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"loomy-expiry-test","messages":[{"role":"user","content":"hi"}]}`)}
			resp, err := manager.Execute(t.Context(), []string{constant.Loomy}, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
			if probes.Load() != 1 || a.Metadata["expired"] != expired {
				t.Fatalf("probes=%d, err=%v", probes.Load(), err)
			}
			if tc.wantStatus == 200 {
				if err != nil || chats.Load() != 1 || ojson.GetBytes(resp.Payload, "choices.0.message.content").String() != "ok" {
					t.Fatalf("chats=%d err=%v response=%s", chats.Load(), err, resp.Payload)
				}
			} else {
				var status interface{ StatusCode() int }
				if chats.Load() != 0 || !errors.As(err, &status) || status.StatusCode() != tc.wantStatus {
					t.Fatalf("chats=%d err=%v", chats.Load(), err)
				}
			}
		})
	}
}

func TestLoomyOFMChatContract(t *testing.T) {
	const model = "GLM-5.3-Flash"
	payload := []byte(`{
		"model":"alias","messages":[{"role":"system","content":"test"},{"role":"user","content":"hi"}],
		"temperature":0,"max_completion_tokens":42,"stop":"END","reasoning_effort":"high",
		"tools":[{"type":"function","function":{"name":"lookup","description":"","parameters":{"type":"object"},"strict":true}}],
		"stream_options":{"include_usage":true},"metadata":{"key":"value"},"top_p":0.9
	}`)
	for _, stream := range []bool{false, true} {
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Content-Type") != "application/json;charset=utf-8" || r.Header.Get("Traceparent") != "" {
				t.Error("unexpected chat transport headers")
			}
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			doc := ojson.ParseBytes(raw)
			for key, want := range map[string]string{
				"model": model, "stream": "true", "messages.0.role": "system", "messages.1.content": "hi",
				"max_tokens": "42", "temperature": "0", "stop.0": "END", "reasoning_effort": "high",
				"tools.0.type": "function", "tools.0.function.name": "lookup", "tools.0.function.parameters.type": "object",
			} {
				if got := doc.Get(key).String(); got != want {
					t.Errorf("stream=%v %s=%q want %q: %s", stream, key, got, want, raw)
				}
			}
			for _, key := range []string{"stream_options", "metadata", "max_completion_tokens", "top_p", "tools.0.function.description", "tools.0.function.strict"} {
				if doc.Get(key).Exists() {
					t.Errorf("unexpected %s", key)
				}
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + `{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))}, nil
		}))
		exec := NewLoomyExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{Provider: constant.Loomy, Metadata: map[string]any{"access_token": "test"}}
		req := cliproxyexecutor.Request{Model: model, Payload: payload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload, Stream: stream}
		if stream {
			result, err := exec.ExecuteStream(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			for ch := range result.Chunks {
				if ch.Err != nil {
					t.Fatal(ch.Err)
				}
			}
		} else if _, err := exec.Execute(ctx, auth, req, opts); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoomyLegacyImagesAndUnsupportedEffort(t *testing.T) {
	src := ojson.NewDocString(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}},{"type":"text","text":"test"},{"type":"image_url","image_url":"data:image/png;base64,AQ=="},{"type":"image_url","image_url":{"url":"https://example.org/image"}}]}],"stop":[],"tools":[],"reasoning_effort":"unknown"}`)
	doc := helps.LoomyChatBody(src, "provider/DeepSeek-V4-Flash-0731", cliproxyexecutor.Request{})
	const want = "<image_base64>data:image/png;base64,AA==</image_base64>\ntest\n<image_base64>data:image/png;base64,AQ==</image_base64>"
	if doc.Get("messages.0.content.0.text").String() != want || doc.Get("messages.0.content.1.type").String() != "image_url" || doc.Get("tools").Exists() || doc.Get("stop").Exists() || doc.Get("reasoning_effort").Exists() {
		t.Fatal(doc.String())
	}
	other := helps.LoomyChatBody(src, "GLM-5.3-Flash", cliproxyexecutor.Request{})
	if other.Get("messages").Raw != src.Get("messages").Raw || other.Get("reasoning_effort").Exists() {
		t.Fatal(other.String())
	}
}
