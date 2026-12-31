package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

var (
	_ cliproxyauth.ProviderExecutor    = (*DevEcoExecutor)(nil)
	_ cliproxyauth.RequestAuthPreparer = (*DevEcoExecutor)(nil)
)

// DevEcoExecutor speaks OpenAI Chat Completions over DevEco Code's MaaS gateway.
type DevEcoExecutor struct {
	cfg *config.Config
}

func NewDevEcoExecutor(cfg *config.Config) *DevEcoExecutor { return &DevEcoExecutor{cfg: cfg} }

func (e *DevEcoExecutor) Identifier() string { return constant.DevEco }

func (e *DevEcoExecutor) RequestToFormat(cliproxyexecutor.Request, cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatOpenAI
}

func (e *DevEcoExecutor) SupportsApplyPatch() bool { return e != nil }

func (e *DevEcoExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	return sdkauth.DevEcoNeedsRefresh(auth)
}

func (e *DevEcoExecutor) PrepareRequestAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if !e.ShouldPrepareRequestAuth(auth) {
		return auth, nil
	}
	return e.Refresh(ctx, auth)
}

func (e *DevEcoExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	ctx = cliproxyexecutor.WithoutRequestProxyURL(ctx)
	return sdkauth.RefreshDevEco(ctx, helps.DevEcoClient(ctx, e.cfg, auth), auth)
}

// PrepareRequest binds the credential only to the vendor's HTTPS authority.
func (e *DevEcoExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if err := deveco.CheckRegion(); err != nil {
		return err
	}
	if req == nil || req.URL == nil || req.URL.User != nil || req.URL.Opaque != "" || req.URL.Scheme+"://"+req.URL.Host != deveco.BaseURL || (req.Host != "" && req.Host != req.URL.Host) {
		return statusErr{code: http.StatusBadRequest, msg: "deveco: invalid upstream authority", requestScoped: true}
	}
	var token string
	if auth != nil {
		token, _ = auth.Metadata["access_token"].(string)
	}
	if strings.TrimSpace(token) == "" {
		return statusErr{code: http.StatusUnauthorized, msg: "deveco: missing access token"}
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Del("X-Api-Key")
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func (e *DevEcoExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("deveco: missing HTTP request")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	call := req.Clone(ctx)
	if err := e.PrepareRequest(call, auth); err != nil {
		return nil, err
	}
	return helps.DevEcoClient(ctx, e.cfg, auth).Do(call)
}

func (e *DevEcoExecutor) refusal(resp *http.Response, body []byte) error {
	now := time.Now()
	failure := helps.DevEcoRefusal(resp.StatusCode, body, now)
	if failure == nil {
		return nil
	}
	retry := parseRetryAfterHeader(resp.Header, now)
	if !failure.Until.IsZero() {
		delay := failure.Until.Sub(now)
		retry = &delay
	}
	return statusErr{code: failure.Status, msg: failure.Message, retryAfter: retry, credentialScoped: failure.Credential}
}

// request owns the queue slot until it hands cleanup to the response consumer.
func (e *DevEcoExecutor) request(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool, reporter *helps.UsageReporter) (*http.Response, []byte, func(), error) {
	if opts.Alt == "responses/compact" || opts.SourceFormat == sdktranslator.FormatOpenAIDecisions {
		return nil, nil, nil, statusErr{code: http.StatusNotImplemented, msg: "deveco: unsupported endpoint", requestScoped: true}
	}
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		if err := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); err != nil {
			return nil, nil, nil, compactionExpandError(err)
		}
	}
	endpoint := deveco.BaseURL + "/sse/codeGenie/maas/v2/"
	accept := "text/event-stream"
	if !stream {
		endpoint += "no-stream/"
		accept = "application/json"
	}
	endpoint += "chat/completions"
	payload, err := helps.DevEcoPayload(ctx, e.cfg, auth, req, opts, stream)
	if err != nil {
		return nil, nil, nil, err
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, nil, err
	}
	if errPrepare := e.PrepareRequest(call, auth); errPrepare != nil {
		return nil, nil, nil, errPrepare
	}
	call.Header.Set("Accept", accept)
	helps.DevEcoChatHeaders(call, opts.Headers, payload, auth)
	reporter.SetTranslatedReasoningEffort(payload, sdktranslator.FormatOpenAI.String())
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL: endpoint, Method: call.Method, Headers: call.Header, Body: payload,
		Provider: e.Identifier(), AuthID: auth.ID, AuthLabel: auth.Label,
	})
	client := helps.DevEcoClient(ctx, e.cfg, auth)
	var tracked *http.Client
	if stream {
		tracked = reporter.TrackHTTPClientRoundTripOnly(client)
	} else {
		tracked = reporter.TrackHTTPClient(client)
	}
	resp, err := tracked.Do(call)
	cleanup := sync.OnceFunc(func() {
		if resp != nil {
			if errClose := resp.Body.Close(); errClose != nil {
				log.WithError(errClose).Debug("deveco: closing chat response")
			}
		}
		helps.DevEcoExitQueue(ctx, client, call.Header, ojson.GetBytesNoCopy(payload, "model").String())
	})
	if err != nil {
		cleanup()
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, nil, nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header)
	// Also interrupt a blocked body read when an injected transport only
	// observes cancellation during RoundTrip, not while consuming the body.
	stop := context.AfterFunc(ctx, cleanup)
	finish := func() {
		stop()
		cleanup()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (stream && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "application/json")) {
		defer finish()
		body, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		if errRefused := e.refusal(resp, body); errRefused != nil {
			return nil, nil, nil, errRefused
		}
		return nil, nil, nil, statusErr{code: http.StatusBadGateway, msg: "deveco: expected an event stream"}
	}
	return resp, payload, finish, nil
}

func (e *DevEcoExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (result cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	resp, payload, cleanup, err := e.request(ctx, auth, req, opts, false, reporter)
	if err != nil {
		return result, err
	}
	defer cleanup()
	body, err := io.ReadAll(resp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return result, err
	}
	if err = e.refusal(resp, body); err != nil {
		return result, err
	}
	if !ojson.ValidBytes(body) || !ojson.GetBytesNoCopy(body, "choices.0.message").IsObject() {
		return result, statusErr{code: http.StatusBadGateway, msg: "deveco: missing chat completion"}
	}
	reporter.ObserveResponseModel(body)
	format := cliproxyexecutor.ResponseFormatOrSource(opts)
	var param any
	var patch helps.OpenAICompatApplyPatch
	if format == sdktranslator.FormatOpenAIResponse {
		ctx = context.WithValue(ctx, translatorcommon.ChatApplyPatchKey{}, &patch)
	}
	out := sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatOpenAI, format, req.Model, helps.ApplyPatchOriginalRequest(req, opts), payload, body, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return result, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage, diagnostic: patch.Diagnostic}
	}
	if message, failed := helps.TranslatedClaudeErrorPayload(format, out); failed {
		return result, statusErr{code: http.StatusBadGateway, msg: message}
	}
	if format == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Header}, nil
}

func (e *DevEcoExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	resp, payload, cleanup, err := e.request(ctx, auth, req, opts, true, reporter)
	if err != nil {
		return nil, err
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer cleanup()
		var usage helps.StreamUsageBuffer
		if errStream := e.translateStream(ctx, resp, req, opts, payload, reporter, &usage, out); errStream != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errStream)
			usage.PublishFailure(ctx, reporter, errStream)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errStream}:
			case <-ctx.Done():
			}
			return
		}
		usage.Publish(ctx, reporter)
		reporter.EnsurePublished(ctx)
	}()
	return &cliproxyexecutor.StreamResult{Headers: resp.Header, Chunks: out}, nil
}

func (e *DevEcoExecutor) translateStream(ctx context.Context, resp *http.Response, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, payload []byte, reporter *helps.UsageReporter, usage *helps.StreamUsageBuffer, out chan<- cliproxyexecutor.StreamChunk) error {
	from, to := sdktranslator.FormatOpenAI, cliproxyexecutor.ResponseFormatOrSource(opts)
	original := helps.ApplyPatchOriginalRequest(req, opts)
	inputTokens := helps.NewClaudeInputTokenState(opts.SourceFormat, from, to, original)
	var param any
	var patch helps.OpenAICompatApplyPatch
	if to == sdktranslator.FormatOpenAIResponse {
		ctx = context.WithValue(ctx, translatorcommon.ChatApplyPatchKey{}, &patch)
	}
	helps.InitializeApplyPatchStream(ctx, from, to, req.Model, original, payload, &param)
	var answered bool
	err := helps.ReadDevEcoStream(ctx, resp.Body, func(event string, data []byte) error {
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		done := bytes.Equal(data, []byte("[DONE]"))
		if !done {
			usage.ObserveOpenAIStream(data)
			if errRefused := e.refusal(resp, data); errRefused != nil {
				return errRefused
			}
			if openAICompatErrorEvent(event) || !ojson.ValidBytes(data) {
				return statusErr{code: http.StatusBadGateway, msg: "deveco: malformed SSE data"}
			}
			if ojson.GetBytesNoCopy(data, "choices.0").IsObject() {
				answered = true
			} else if !ojson.GetBytesNoCopy(data, "usage").IsObject() {
				return nil
			}
			helps.ObserveChatTokenEvent(reporter, data)
		}
		if done && (!answered || openAICompatErrorEvent(event)) {
			return statusErr{code: http.StatusBadGateway, msg: "deveco: stream ended without a valid completion"}
		}
		line := append([]byte("data: "), data...)
		chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, from, to, req.Model, original, payload, line, &param, inputTokens)
		if done {
			chunks = append(chunks, helps.FinalizeApplyPatchStream(param)...)
		}
		if helps.ApplyPatchTranslationError(param) != nil {
			return statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage, diagnostic: patch.Diagnostic}
		}
		if message, failed := helps.TranslatedClaudeStreamErrorPayload(to, chunks); failed {
			return statusErr{code: http.StatusBadGateway, msg: message}
		}
		for _, chunk := range chunks {
			select {
			case out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return statusErr{code: http.StatusBadGateway, msg: "deveco: stream closed before [DONE]", streamTruncated: true}
	}
	return err
}

// CountTokens estimates the finalized Chat request locally without consuming quota.
func (e *DevEcoExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (result cliproxyexecutor.Response, err error) {
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		if errExpand := helps.ExpandResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return result, compactionExpandError(errExpand)
		}
	}
	payload, err := helps.DevEcoPayload(ctx, e.cfg, auth, req, opts, false)
	if err != nil {
		return result, err
	}
	enc, err := helps.TokenizerForModel(ojson.GetBytesNoCopy(payload, "model").String())
	if err != nil {
		return result, err
	}
	count, err := helps.CountOpenAIChatTokens(enc, payload)
	if err != nil {
		return result, err
	}
	result.Payload = sdktranslator.TranslateTokenCount(ctx, sdktranslator.FormatOpenAI, cliproxyexecutor.ResponseFormatOrSource(opts), count, helps.BuildOpenAIUsageJSON(count))
	return result, nil
}
