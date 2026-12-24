// Package executor provides per-provider runtime executors.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"

	lobsteraiserverauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/lobsteraiserver"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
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
var _ cliproxyauth.ProviderExecutor = (*LobsteraiServerExecutor)(nil)

// LobsteraiServerExecutor proxies requests to the LobsterAI managed gateway.
type LobsteraiServerExecutor struct {
	cfg *config.Config
}

// NewLobsteraiServerExecutor creates the LobsterAI executor.
func NewLobsteraiServerExecutor(cfg *config.Config) *LobsteraiServerExecutor {
	return &LobsteraiServerExecutor{cfg: cfg}
}

// Identifier returns the executor/provider identifier.
func (e *LobsteraiServerExecutor) Identifier() string { return constant.LobsteraiServer }

// RequestToFormat reports the known protocol before account-specific resolution.
func (e *LobsteraiServerExecutor) RequestToFormat(req cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	if info, ok := cliproxyauth.ResolvedModelInfo(req); ok && info.UpstreamAPIFormat != "" {
		return helps.LobsterFormat(info.UpstreamAPIFormat)
	}
	if info := registry.GetGlobalRegistry().GetModelInfo(thinking.ParseSuffix(req.Model).ModelName, e.Identifier()); info != nil && info.Type == e.Identifier() {
		return helps.LobsterFormat(info.UpstreamAPIFormat)
	}
	return sdktranslator.FormatOpenAI
}

// PrepareRequest injects LobsterAI credentials into an outgoing HTTP request.
func (e *LobsteraiServerExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	token := lobsteraiServerCredential(auth)
	if strings.TrimSpace(token) != "" {
		req.Header.Del("x-api-key")
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-LobsterAI-Client-Capabilities", lobsteraiserverauth.ClientCapabilities)
	req.Header.Set("X-LobsterAI-Client-Version", lobsteraiServerClientVersion(auth))
	req.Header.Set("User-Agent", lobsteraiserverauth.UserAgent)
	lobsteraiServerApplyEnterpriseHeaders(req, auth)
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects LobsterAI credentials into the request and executes it.
func (e *LobsteraiServerExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("lobsterai-server executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// resolvePreset binds a virtual selection to the caller's session on the
// authenticated backend. Never send a virtual ID to the inference gateway.
func (e *LobsteraiServerExecutor) resolvePreset(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, model, session string) (string, string, error) {
	if session == "" {
		return "", "", statusErr{code: 400, requestScoped: true, msg: "lobsterai-server: a stable X-Lobster-Session-Id is required for a virtual model"}
	}
	doc := ojson.NewDocString("{}")
	_ = doc.Set("sessionId", session)
	_ = doc.Set("requiresImage", helps.LobsterRequiresImage(req.Payload))
	endpoint := lobsteraiServerBackendURL(auth) + "/api/models/" + model + "/resolve"
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(doc.Bytes()))
	if err != nil {
		return "", "", err
	}
	if errHeaders := e.applyHeaders(call, auth, false); errHeaders != nil {
		return "", "", errHeaders
	}
	helps.LobsterTrace(call.Header, opts.Headers, session, "")
	resp, errDo := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0).Do(call)
	if errDo != nil {
		return "", "", fmt.Errorf("lobsterai-server: resolve preset: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("lobsterai-server: closing preset response")
		}
	}()
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return "", "", errRead
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", lobsteraiServerUpstreamError(resp.StatusCode, resp.Header, data)
	}
	if failure := lobsteraiServerFailure(data, resp.Header); failure != nil {
		return "", "", failure
	}
	root := ojson.ParseBytes(data)
	resolved := root.Get("data")
	id := strings.TrimSpace(resolved.Get("modelId").String())
	format := strings.ToLower(strings.TrimSpace(resolved.Get("apiFormat").String()))
	if !ojson.ValidBytes(data) || root.Get("code").String() != "0" || id == "" || helps.LobsterPreset(id) != "" || (format != "anthropic" && format != "openai") {
		return "", "", statusErr{code: 502, msg: "lobsterai-server: invalid model resolution"}
	}
	if resolved.Get("busy").Bool() {
		return "", "", statusErr{code: 503, msg: "lobsterai-server: resolved model is busy"}
	}
	if allowed := resolved.Get("accessible"); allowed.Exists() && !allowed.Bool() {
		return "", "", statusErr{code: 403, msg: "lobsterai-server: resolved model is inaccessible"}
	}
	return id, format, nil
}

// request shares routing and final payload processing between both output modes.
func (e *LobsteraiServerExecutor) request(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, reporter *helps.UsageReporter) (*http.Response, sdktranslator.Format, []byte, error) {
	if opts.Alt == "responses/compact" {
		return nil, "", nil, statusErr{code: 501, msg: "/responses/compact not supported"}
	}
	parsed := thinking.ParseSuffix(req.Model)
	model := parsed.ModelName
	session := helps.LobsterSession(ctx, opts.Headers)
	preset := helps.LobsterPreset(model)
	to := sdktranslator.FormatOpenAI
	if preset != "" {
		id, format, err := e.resolvePreset(ctx, auth, req, opts, model, session)
		if err != nil {
			return nil, "", nil, err
		}
		model = id
		req.Model = id
		to = helps.LobsterFormat(format)
		reporter.SetUpstreamModel(id)
	} else {
		to = e.RequestToFormat(req, opts)
		if auth != nil && auth.ID != "" {
			requested := thinking.ParseSuffix(helps.PayloadRequestedModel(opts, req.Model)).ModelName
			route := registry.GetGlobalRegistry().LookupClientModelRoute(auth.ID, requested, model, auth.Prefix+"/"+model)
			if route.UpstreamAPIFormat != "" {
				to = helps.LobsterFormat(route.UpstreamAPIFormat)
			}
		}
	}
	from := opts.SourceFormat
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	baseline, translated, changed, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, model, original, req.Payload, true, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return nil, "", nil, err
	}
	doc := ojson.NewDoc(translated)
	_ = doc.Set("model", model)
	_ = doc.Set("stream", true)
	if errThinking := helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), changed); errThinking != nil {
		return nil, "", nil, errThinking
	}
	url := lobsteraiServerChatURL(auth)
	if to == sdktranslator.FormatClaude {
		url = lobsteraiServerProxyBaseURL(auth) + "/messages"
	} else if strings.Contains(strings.ToLower(model), "gemini") {
		helps.LobsterGeminiTools(doc)
	}
	helps.ApplyPayloadConfigWithRequestForExecutorDoc(e.cfg, e.Identifier(), model, to.String(), from.String(), "", doc, baseline, helps.PayloadRequestedModel(opts, parsed.ModelName), helps.PayloadRequestPath(opts), opts.Headers, parsed.ModelName)
	body := doc.Bytes()
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		return nil, "", nil, errReq
	}
	if errHeaders := e.applyHeaders(httpReq, auth, doc.Get("stream").Bool()); errHeaders != nil {
		return nil, "", nil, errHeaders
	}
	if doc.Get("model").String() != model {
		preset = ""
	}
	helps.LobsterTrace(httpReq.Header, opts.Headers, session, preset)
	e.recordRequest(ctx, url, httpReq.Header.Clone(), body, auth)
	client := reporter.TrackHTTPClient(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return nil, "", nil, errDo
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("lobsterai-server: closing error response")
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		return nil, "", nil, lobsteraiServerUpstreamError(resp.StatusCode, resp.Header, data)
	}
	return resp, to, body, nil
}

// Execute accepts both native JSON and stream-only gateway responses.
func (e *LobsteraiServerExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	httpResp, to, body, err := e.request(ctx, auth, req, opts, reporter)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("lobsterai-server: closing inference response")
		}
	}()
	data, errRead := io.ReadAll(io.LimitReader(httpResp.Body, (64<<20)+1))
	if errRead != nil {
		return resp, errRead
	}
	if len(data) > 64<<20 {
		return resp, statusErr{code: 502, msg: "lobsterai-server: response exceeds limit"}
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	completion := bytes.TrimSpace(data)
	if ojson.ValidBytes(completion) {
		if failure := lobsteraiServerFailure(completion, httpResp.Header); failure != nil {
			return resp, failure
		}
	} else {
		terminal := false
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			if failure := lobsteraiServerFailure(line, httpResp.Header); failure != nil {
				return resp, failure
			}
			terminal = terminal || helps.LobsterTerminal(line)
		}
		if !terminal {
			return resp, statusErr{code: 502, msg: "lobsterai-server: incomplete upstream stream"}
		}
		if to == sdktranslator.FormatClaude {
			var errFold error
			completion, errFold = helps.LobsterClaudeMessage(data)
			if errFold != nil {
				return resp, statusErr{code: 502, msg: "lobsterai-server: " + errFold.Error()}
			}
		} else {
			completion = lobsteraiServerSSEToCompletion(data)
		}
	}
	if !ojson.ValidBytes(completion) || (to == sdktranslator.FormatOpenAI && !ojson.GetBytes(completion, "choices").IsArray()) || (to == sdktranslator.FormatClaude && !ojson.GetBytes(completion, "content").IsArray()) {
		return resp, statusErr{code: 502, msg: "lobsterai-server: invalid upstream response"}
	}
	reporter.ObserveResponseModel(completion)
	if to == sdktranslator.FormatClaude {
		reporter.Publish(ctx, helps.ParseClaudeUsage(completion))
	} else {
		reporter.Publish(ctx, helps.ParseOpenAIUsage(completion))
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, opts.OriginalRequest, body, completion, &param)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}, nil
}

// ExecuteStream performs a streaming request against the managed gateway.
func (e *LobsteraiServerExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	reporter := helps.NewExecutorUsageReporter(ctx, e, thinking.ParseSuffix(req.Model).ModelName, auth)
	defer reporter.TrackFailure(ctx, &err)
	httpResp, to, body, err := e.request(ctx, auth, req, opts, reporter)
	if err != nil {
		return nil, err
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	out := make(chan cliproxyexecutor.StreamChunk, 1)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("lobsterai-server executor: close response body error: %v", errClose)
			}
		}()
		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, 52_428_800)
		var param any
		var streamUsage helps.StreamUsageBuffer
		defer streamUsage.Publish(ctx, reporter)
		terminal := false
		for scanner.Scan() {
			line := scanner.Bytes()
			if bytes.Equal(bytes.TrimSpace(line), []byte("event:error")) || bytes.Equal(bytes.TrimSpace(line), []byte("event: error")) {
				continue
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			reporter.ObserveResponseModel(line)
			if failure := lobsteraiServerFailure(line, httpResp.Header); failure != nil {
				streamUsage.PublishFailure(ctx, reporter, failure)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: failure}:
				case <-ctx.Done():
				}
				return
			}
			terminal = terminal || helps.LobsterTerminal(line)
			if to == sdktranslator.FormatClaude {
				streamUsage.ObserveClaudeStream(line)
			} else {
				streamUsage.ObserveOpenAIStream(line)
			}
			chunks := sdktranslator.TranslateStream(ctx, to, responseFormat, req.Model, opts.OriginalRequest, body, bytes.Clone(line), &param)
			if responseFormat == sdktranslator.FormatOpenAIResponse {
				for i := range chunks {
					chunks[i] = helps.EnsureResponsesUsageDetails(chunks[i])
				}
			}
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					return
				}
			}
		}
		errScan := scanner.Err()
		if errScan == nil && !terminal {
			errScan = statusErr{code: 502, msg: "lobsterai-server: incomplete upstream stream"}
		}
		if errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			streamUsage.PublishFailure(ctx, reporter, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}

// CountTokens estimates input tokens for the request with the OpenAI estimator,
// so token counting stays available without an upstream round trip.
func (e *LobsteraiServerExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	to := sdktranslator.FormatOpenAI

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	stream := from != to
	body := helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	var errThinking error
	body, errThinking = helps.ApplyRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier())
	if errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}

	enc, errEnc := helps.TokenizerForModel(baseModel)
	if errEnc != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("lobsterai-server executor: tokenizer init failed: %w", errEnc)
	}
	count, errCount := helps.CountOpenAIChatTokens(enc, body)
	if errCount != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("lobsterai-server executor: token counting failed: %w", errCount)
	}
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, helps.BuildOpenAIUsageJSON(count))
	return cliproxyexecutor.Response{Payload: out}, nil
}

// Refresh rotates the LobsterAI credential against /api/auth/refresh. A refresh
// response that omits a replacement refresh token keeps the stored one.
func (e *LobsteraiServerExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("lobsterai-server executor: refresh called")
	if refreshed, handled, errHome := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, errHome
	}
	if auth == nil {
		return nil, fmt.Errorf("lobsterai-server executor: auth is nil")
	}
	refreshToken := lobsteraiServerAttributeString(auth, "refresh_token")
	if refreshToken == "" {
		// Nothing to rotate; the access token is authoritative until it expires.
		return auth, nil
	}
	client := lobsteraiserverauth.NewClientWithProxyURL(e.cfg, auth.ProxyURL, lobsteraiServerBackendURL(auth))
	client.SetKeyfromIdentity("", "", lobsteraiServerClientVersion(auth), "")
	token, errRefresh := client.Refresh(ctx, refreshToken)
	if errRefresh != nil {
		return nil, errRefresh
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["type"] = lobsteraiserverauth.Provider
	auth.Metadata["auth_kind"] = cliproxyauth.AuthKindOAuth
	auth.Metadata["access_token"] = token.AccessToken
	if strings.TrimSpace(token.RefreshToken) != "" {
		auth.Metadata["refresh_token"] = token.RefreshToken
		if auth.Attributes["refresh_token"] != "" {
			auth.Attributes["refresh_token"] = token.RefreshToken
		}
	}
	if token.ExpiresIn > 0 {
		auth.Metadata["expires_in"] = token.ExpiresIn
	}
	if !token.ExpiresAt.IsZero() {
		auth.Metadata["expired"] = token.ExpiresAt.UTC().Format(time.RFC3339)
	}
	auth.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[cliproxyauth.AttributeAuthKind] = cliproxyauth.AuthKindOAuth
	auth.Attributes["access_token"] = token.AccessToken
	if strings.TrimSpace(auth.Attributes["base_url"]) == "" {
		auth.Attributes["base_url"] = lobsteraiserverauth.DefaultProxyBaseURL
	}
	return auth, nil
}

// applyHeaders sets the LobsterAI credentials and client-identification headers.
func (e *LobsteraiServerExecutor) applyHeaders(httpReq *http.Request, auth *cliproxyauth.Auth, stream bool) error {
	if httpReq == nil {
		return nil
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	return e.PrepareRequest(httpReq, auth)
}

func (e *LobsteraiServerExecutor) recordRequest(ctx context.Context, url string, headers http.Header, body []byte, auth *cliproxyauth.Auth) {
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
