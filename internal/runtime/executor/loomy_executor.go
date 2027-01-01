// Package executor provides per-provider runtime executors.
//
// This file implements the Loomy managed-account executor.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// compile-time assertion that the executor satisfies the full ProviderExecutor
// contract.
var _ cliproxyauth.ProviderExecutor = (*LoomyExecutor)(nil)

// LoomyExecutor proxies requests to the Loomy business gateway.
//
// Four measured upstream behaviours shape this executor (all recorded by the
// reference implementation in docs/providers/loomy-integration.md):
//
//   - Inference is a plain OpenAI Chat Completions surface with standard SSE, so
//     the shared OpenAI translators produce both the body and the client-visible
//     response. The provider identity stays separate from the wire format.
//   - The chat endpoint requires `Authorization: Bearer <session>` while every
//     business endpoint requires the lowercase `token` header; the desktop client
//     sends both on the chat call, and so does this executor.
//   - Application failures can arrive as an HTTP 200 with an envelope, or as an
//     SSE data frame carrying `error`. Treating either as success would surface an
//     empty completion.
//   - There is no refresh endpoint. Refresh only probes liveness; an expired
//     session requires a new login.
type LoomyExecutor struct {
	cfg *config.Config
}

// NewLoomyExecutor creates the Loomy executor.
func NewLoomyExecutor(cfg *config.Config) *LoomyExecutor {
	return &LoomyExecutor{cfg: cfg}
}

// Identifier returns the executor/provider identifier.
func (e *LoomyExecutor) Identifier() string { return constant.Loomy }

// RequestToFormat reports the upstream wire format. The gateway implements only
// OpenAI Chat Completions, so every request is translated to OpenAI regardless of
// the client's source format.
func (e *LoomyExecutor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatOpenAI
}

// PrepareRequest injects Loomy credentials into an outgoing HTTP request.
func (e *LoomyExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	session := loomySession(auth)
	if session != "" {
		req.Header.Del("x-api-key")
		req.Header.Set("Authorization", "Bearer "+session)
		// Business endpoints only accept this header; the chat endpoint accepts
		// both, matching the desktop client.
		req.Header.Set("token", session)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Loomy credentials and executes the request.
func (e *LoomyExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("loomy executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if errPrepare := e.PrepareRequest(httpReq, auth); errPrepare != nil {
		return nil, errPrepare
	}
	return e.loomyHTTPClient(ctx, auth, nil).Do(httpReq)
}

// Never forward the custom token header to a redirected origin.
func (e *LoomyExecutor) loomyHTTPClient(ctx context.Context, auth *cliproxyauth.Auth, reporter *helps.UsageReporter) *http.Client {
	client := *helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return reporter.TrackHTTPClient(&client)
}

// request builds both wire modes through the same final payload barrier.
func (e *LoomyExecutor) request(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, reporter *helps.UsageReporter) (*http.Response, []byte, error) {
	if opts.Alt == "responses/compact" {
		return nil, nil, statusErr{code: 501, msg: "/responses/compact not supported"}
	}
	model := thinking.ParseSuffix(req.Model).ModelName
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	from, to := opts.SourceFormat, sdktranslator.FormatOpenAI
	baseline, translated, changed, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, model, original, req.Payload, true, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return nil, nil, err
	}
	doc := ojson.NewDoc(translated)
	if errThinking := helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), changed); errThinking != nil {
		return nil, nil, errThinking
	}
	headers := make(http.Header)
	if errHeaders := helps.LoomyAttribution(doc, headers); errHeaders != nil {
		return nil, nil, statusErr{code: 400, msg: errHeaders.Error(), requestScoped: true, requestStop: true}
	}
	doc = helps.LoomyChatBody(doc, model, req)
	helps.ApplyPayloadConfigWithRequestForExecutorDoc(e.cfg, e.Identifier(), model, to.String(), from.String(), "", doc, baseline, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
	body := doc.Bytes()
	url := loomyChatURL(auth)
	call, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		return nil, nil, errReq
	}
	call.Header = headers
	call.Header.Set("Content-Type", "application/json;charset=utf-8")
	call.Header.Set("Accept", "application/json")
	if doc.Get("stream").Bool() {
		call.Header.Set("Accept", "text/event-stream")
	}
	if parent := opts.Headers.Get("Traceparent"); parent != "" {
		call.Header.Set("Traceparent", helps.LoomyTraceparent(parent))
	}
	if errPrepare := e.PrepareRequest(call, auth); errPrepare != nil {
		return nil, nil, errPrepare
	}
	if estimate, ok := auth.LoomySessionEstimate(); ok && !estimate.After(time.Now()) {
		if errProbe := e.probeSession(ctx, auth); errProbe != nil {
			return nil, nil, errProbe
		}
	}
	e.recordRequest(ctx, url, call.Header.Clone(), body, auth)
	client := e.loomyHTTPClient(ctx, auth, reporter)
	response, errDo := client.Do(call)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return nil, nil, errDo
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, response.StatusCode, response.Header.Clone())
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 8<<20))
		if errClose := response.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("loomy: closing error response")
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, raw)
		return nil, nil, loomyChatRejection(response.StatusCode, response.Header, raw, len(body))
	}
	return response, body, nil
}

// Execute accepts native Chat Completions and gateways that always return SSE.
func (e *LoomyExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	if opts.SourceFormat.String() == "openai-video" {
		return e.executeVideo(ctx, auth, req, opts, reporter)
	}
	if path := openAICompatImageEndpointPath(opts); path != "" {
		return e.executeImages(ctx, auth, req, opts, path, reporter)
	}
	response, body, err := e.request(ctx, auth, req, opts, reporter)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := response.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("loomy: closing response")
		}
	}()
	raw, errRead := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	if len(raw) > 64<<20 {
		return resp, statusErr{code: 502, msg: "loomy: response exceeds limit", requestStop: true}
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, raw)
	completion := bytes.TrimSpace(raw)
	if ojson.ValidBytes(completion) {
		if failure := loomyUpstreamError(http.StatusOK, response.Header, completion); failure != nil {
			return resp, failure
		}
	} else {
		var frames helps.LoomyStream
		var chunks bytes.Buffer
		terminal := false
		for line := range bytes.SplitSeq(raw, []byte("\n")) {
			data, done := frames.Frame(line)
			terminal = terminal || done
			if len(data) == 0 {
				continue
			}
			if bytes.Equal(data, []byte("[DONE]")) {
				break
			}
			if failure := loomyUpstreamError(http.StatusOK, response.Header, data); failure != nil {
				return resp, failure
			}
			if !ojson.ValidBytes(data) {
				return resp, statusErr{code: 502, msg: "loomy: malformed event", requestStop: true}
			}
			chunks.Write(data)
			chunks.WriteByte('\n')
		}
		if !terminal {
			return resp, statusErr{code: 502, msg: "loomy: incomplete upstream stream", streamTruncated: true, requestStop: true}
		}
		completion = loomyAggregateChunks(chunks.Bytes())
	}
	if !ojson.ValidBytes(completion) || !ojson.GetBytes(completion, "choices.0.message").IsObject() {
		return resp, statusErr{code: 502, msg: "loomy: invalid upstream completion", requestStop: true}
	}
	reporter.ObserveResponseModel(completion)
	reporter.Publish(ctx, helps.ParseOpenAIUsage(completion))
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatOpenAI, responseFormat, req.Model, opts.OriginalRequest, body, completion, &param)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: response.Header.Clone()}, nil
}

// ExecuteStream checks business errors before publishing any downstream data.
func (e *LoomyExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	if opts.SourceFormat.String() == "openai-video" {
		return e.streamVideoContent(ctx, auth, req, opts, reporter)
	}
	if openAICompatImageEndpointPath(opts) != "" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "loomy: streaming media generation is not supported", requestScoped: true, requestStop: true}
	}
	response, body, err := e.request(ctx, auth, req, opts, reporter)
	if err != nil {
		return nil, err
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	out := make(chan cliproxyexecutor.StreamChunk, 1)
	go func() {
		defer close(out)
		defer func() {
			if errClose := response.Body.Close(); errClose != nil {
				log.WithError(errClose).Warn("loomy: closing response")
			}
		}()
		var param any
		var usage helps.StreamUsageBuffer
		defer usage.Publish(ctx, reporter)
		fail := func(failure error) {
			usage.PublishFailure(ctx, reporter, failure)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: failure}:
			case <-ctx.Done():
			}
		}
		emit := func(data []byte) bool {
			line := append([]byte("data: "), data...)
			reporter.ObserveResponseModel(line)
			usage.ObserveOpenAIStream(line)
			for _, chunk := range sdktranslator.TranslateStream(ctx, sdktranslator.FormatOpenAI, responseFormat, req.Model, opts.OriginalRequest, body, line, &param) {
				if responseFormat == sdktranslator.FormatOpenAIResponse {
					chunk = helps.EnsureResponsesUsageDetails(chunk)
				}
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
				case <-ctx.Done():
					return false
				}
			}
			return true
		}
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(nil, 52_428_800)
		scanner.Split(helps.ScanLoomyResponse)
		var frames helps.LoomyStream
		terminal, seen := false, false
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			data, done := frames.Frame(line)
			if len(data) == 0 {
				continue
			}
			if bytes.Equal(data, []byte("[DONE]")) {
				if !seen {
					fail(statusErr{code: 502, msg: "loomy: empty upstream stream", requestStop: true})
					return
				}
				emit(data)
				return
			}
			if failure := loomyUpstreamError(http.StatusOK, response.Header, data); failure != nil {
				fail(failure)
				return
			}
			if !ojson.ValidBytes(data) {
				fail(statusErr{code: 502, msg: "loomy: malformed event", requestStop: true})
				return
			}
			if ojson.GetBytes(data, "choices.0.message").IsObject() {
				chunk := helps.LoomyCompletionChunk(data)
				if len(chunk) == 0 {
					fail(statusErr{code: 502, msg: "loomy: malformed completion", requestStop: true})
					return
				}
				if emit(chunk) {
					emit([]byte("[DONE]"))
				}
				return
			}
			if !ojson.GetBytes(data, "choices").IsArray() && !ojson.GetBytes(data, "usage").IsObject() {
				continue
			}
			seen = seen || ojson.GetBytes(data, "choices.0").Exists()
			terminal = terminal || done
			if !emit(data) {
				return
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			fail(errScan)
		} else if !terminal {
			fail(statusErr{code: 502, msg: "loomy: incomplete upstream stream", streamTruncated: true, requestStop: true})
		} else {
			emit([]byte("[DONE]"))
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: response.Header.Clone(), Chunks: out}, nil
}

// CountTokens estimates input tokens with the OpenAI estimator, so token
// counting stays available without an upstream round trip.
func (e *LoomyExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	to := sdktranslator.FormatOpenAI
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	body := helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, from != to, helps.APIKeyModelIsCompat(req))
	body, errThinking := helps.ApplyRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier())
	if errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}
	enc, errEnc := helps.TokenizerForModel(baseModel)
	if errEnc != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("loomy executor: tokenizer init failed: %w", errEnc)
	}
	count, errCount := helps.CountOpenAIChatTokens(enc, body)
	if errCount != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("loomy executor: token counting failed: %w", errCount)
	}
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, helps.BuildOpenAIUsageJSON(count))
	return cliproxyexecutor.Response{Payload: out}, nil
}

// probeSession checks an estimated deadline without changing the credential.
func (e *LoomyExecutor) probeSession(ctx context.Context, auth *cliproxyauth.Auth) error {
	session := loomySession(auth)
	if session == "" {
		return statusErr{code: http.StatusUnauthorized, msg: "loomy credential has no session", credentialScoped: true}
	}
	client := loomyauth.NewClientWithBaseURLs(e.cfg, auth.ProxyURL, loomyAttribute(auth, "base_url"), "").
		WithHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	err := client.Probe(ctx, session)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var upstream *loomyauth.Error
	if errors.As(err, &upstream) {
		switch upstream.Code {
		case loomyauth.AuthErrorCode, loomyauth.SessionErrorCode:
			return statusErr{code: http.StatusUnauthorized, msg: "loomy session expired; sign in again", credentialScoped: true, requestStop: true}
		}
		switch upstream.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return loomyUpstreamError(upstream.StatusCode, nil, []byte(upstream.Message))
		case http.StatusTooManyRequests:
			return statusErr{code: upstream.StatusCode, msg: "loomy: session probe rejected", requestStop: true}
		}
	}
	return err
}

// Refresh only probes liveness. Loomy does not issue a refresh token.
func (e *LoomyExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("loomy executor: refresh called")
	if refreshed, handled, errHome := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, errHome
	}
	if auth == nil {
		return nil, fmt.Errorf("loomy executor: auth is nil")
	}
	if errProbe := e.probeSession(ctx, auth); errProbe != nil {
		return nil, errProbe
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	return auth, nil
}

func (e *LoomyExecutor) recordRequest(ctx context.Context, url string, headers http.Header, body []byte, auth *cliproxyauth.Auth) {
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   headers,
		Body:      body,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
}

// loomyChatURL resolves the inference URL for the credential.
func loomyChatURL(auth *cliproxyauth.Auth) string {
	base := loomyAttribute(auth, "base_url")
	if base == "" {
		base = loomyauth.APIBase
	}
	return strings.TrimRight(base, "/") + "/chat/completions"
}

// loomySession resolves the session token that authorizes the gateway.
func loomySession(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if token := strings.TrimSpace(auth.Attributes["access_token"]); token != "" {
			return token
		}
		if token := strings.TrimSpace(auth.Attributes["api_key"]); token != "" {
			return token
		}
	}
	return loomyAttribute(auth, "access_token")
}

// loomyAttribute reads a credential attribute, falling back to metadata.
func loomyAttribute(auth *cliproxyauth.Auth, key string) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes[key]); value != "" {
			return value
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// The gateway also uses this vague upgrade message for small invalid requests.
// Only reinterpret it with evidence from the final serialized request size.
func loomyChatRejection(status int, headers http.Header, raw []byte, sent int) error {
	if status == 400 || status == 413 || status == 422 {
		const nearGatewayLimit = 3<<20 - 4096
		if status == 413 || sent > nearGatewayLimit && (bytes.Contains(raw, []byte("请求有误，请重试")) || bytes.Contains(raw, []byte("若多次出现请更新应用版本"))) {
			return statusErr{code: http.StatusRequestEntityTooLarge, msg: fmt.Sprintf("loomy: request body too large (%d bytes); reduce messages or tool schemas", sent), requestScoped: true, requestStop: true}
		}
	}
	return loomyUpstreamError(status, headers, raw)
}

// loomyUpstreamError classifies the same rejection consistently across HTTP,
// JSON and SSE. A request-stop marker prevents retries across credentials.
func loomyUpstreamError(status int, headers http.Header, body []byte) error {
	code, message, failed := helps.LoomyError(body)
	if !failed {
		if status >= 200 && status < 300 {
			return nil
		}
		message = strings.TrimSpace(string(body))
	}
	if status >= 200 && status < 400 {
		status = http.StatusBadGateway
	}
	text := strings.ToLower(code + " " + message)
	restricted := false
	for _, marker := range []string{"风控", "账号已被封禁", "账号受限", "账户受限", "risk_control", "risk control",
		"account_suspended", "account_restricted", "account suspended", "account restricted", "account banned"} {
		if strings.Contains(text, marker) {
			restricted = true
			break
		}
	}
	scoped, stop := false, status == http.StatusTooManyRequests
	switch {
	case restricted:
		status, scoped, stop = http.StatusForbidden, true, true
	case code == "402" || loomyIsQuotaBody(text):
		status, scoped = http.StatusPaymentRequired, true
	case code == loomyauth.AuthErrorCode || code == loomyauth.SessionErrorCode:
		status, scoped = http.StatusUnauthorized, true
	case code == loomyauth.BadRequestCode:
		status, stop = http.StatusBadRequest, true
	case status == http.StatusTooManyRequests || code == "429" || code == "rate_limit_exceeded":
		status, stop = http.StatusTooManyRequests, true
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		// An intermediary may deny access without invalidating the session.
		status = http.StatusBadGateway
	}
	if code != "" {
		message = fmt.Sprintf("loomy [%s]: %s", code, message)
	}
	result := newOpenAICompatStatusError(status, headers, body)
	result.msg = message
	result.credentialScoped = scoped
	result.requestStop = stop
	if result.retryAfter == nil {
		result.retryAfter = parseRetryAfterHeader(headers, time.Now())
	}
	return result
}

// loomyIsQuotaBody reports the points-exhaustion rejection.
func loomyIsQuotaBody(lower string) bool {
	for _, marker := range []string{"积分不足", "余额不足", "insufficient points", "insufficient balance", "insufficient_credits", "insufficient_points", "insufficient_balance", "insufficient credits"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// loomyAggregateChunks preserves reasoning, tool argument fragments and raw usage.
func loomyAggregateChunks(raw []byte) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return aggregateCodeBuddyCNChunks(raw)
}
