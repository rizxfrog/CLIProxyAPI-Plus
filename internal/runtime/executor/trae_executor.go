// Package executor provides per-provider runtime executors.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	traeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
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

// The gateway host, app id and IDE version live in internal/auth/trae so the
// catalogue probe and the executor authenticate with one definition.
const (
	// TraeAgentHost is the SOLO CN agent gateway used by the desktop IDE.
	TraeAgentHost = traeauth.AgentHost
	// TraeOAuthHost hosts ExchangeToken / GetUserInfo.
	TraeOAuthHost = traeauth.OAuthHost

	// TraeClientID is the public OAuth client id shipped with the SOLO desktop client.
	TraeClientID = traeauth.ClientID
	// TraeFunction is the SOLO work-lite free chat function.
	TraeFunction = "solo_work_lite"

	// TraeIdeVersion is the desktop IDE version identifier sent in headers.
	// The upstream gates newer config_names (e.g. glm-5.3, kimi-k3) on the reported
	// client build: an outdated version makes the model list omit them and chat
	// requests answer 4001 "param is invalid". Keep in sync with the shipped
	// desktop client.
	TraeIdeVersion = traeauth.IdeVersion

	// TraeChatPath is the llm_utils_chat endpoint path.
	TraeChatPath = "/api/agent/v3/llm_utils_chat"
	// TraeExchangePath is the OAuth token exchange endpoint path.
	TraeExchangePath = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	// TraeUserInfoPath is the OAuth GetUserInfo endpoint path.
	TraeUserInfoPath = "/cloudide/api/v3/trae/GetUserInfo"

	// TraeDefaultModel is used when the client does not supply a model. glm-5.2
	// was retired upstream (verified: the live solo_work_lite catalogue now
	// starts at glm-5.3), so this tracks a model the gateway still serves.
	TraeDefaultModel = "glm-5.3"
)

// traeAuthCredentials carries the resolved Trae credential snapshot for one
// execution or refresh operation.
type traeAuthCredentials struct {
	accessToken  string
	refreshToken string
	apiHost      string
	uid          string
	machineID    string
	deviceID     string
}

// agentHeaders maps the executor credential snapshot onto the shared desktop
// identity used by the agent gateway helpers.
func (c traeAuthCredentials) agentHeaders() traeauth.AgentHeaders {
	return traeauth.AgentHeaders{
		AccessToken: c.accessToken,
		UID:         c.uid,
		MachineID:   c.machineID,
		DeviceID:    c.deviceID,
	}
}

// TraeExecutor bridges the CN SOLO chat and V5 generate streams through OpenAI format.
type TraeExecutor struct {
	cfg *config.Config
}

// NewTraeExecutor constructs a Trae SOLO CN executor.
func NewTraeExecutor(cfg *config.Config) *TraeExecutor {
	return &TraeExecutor{cfg: cfg}
}

// Identifier returns the executor identifier.
func (e *TraeExecutor) Identifier() string { return constant.Trae }

// RequestToFormat reports the upstream request format. Trae accepts an
// OpenAI-shaped body (the executor rewrites it before dispatch).
func (e *TraeExecutor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatOpenAI
}

// PrepareRequest injects Trae SOLO desktop headers into an ad-hoc request.
// It is primarily useful for management-plane ad-hoc calls; normal chat
// execution builds headers inline via applyTraeHeaders.
func (e *TraeExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	creds := traeCredentialsFromAuth(auth)
	applyTraeChatHeaders(req, auth, creds, true, false, "")
	if auth != nil {
		util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	}
	return nil
}

// HttpRequest injects Trae credentials and executes the request.
func (e *TraeExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("trae executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if errPrepare := e.PrepareRequest(httpReq, auth); errPrepare != nil {
		return nil, errPrepare
	}
	return helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0).Do(httpReq)
}

// Execute aggregates the same validated events as ExecuteStream before
// translating the complete OpenAI response to the caller's wire format.
func (e *TraeExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	run, err := e.start(ctx, auth, req, opts, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if err = run.read(ctx, nil); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	var param any
	body := sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatOpenAI, run.format, req.Model, helps.ApplyPatchOriginalRequest(req, opts), run.body, run.state.nonStreamResponse(), &param)
	return cliproxyexecutor.Response{Payload: body, Headers: run.response.Header.Clone()}, nil
}

func (e *TraeExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	run, err := e.start(ctx, auth, req, opts, true)
	if err != nil {
		return nil, err
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		var param any
		send := func(chunk cliproxyexecutor.StreamChunk) error {
			select {
			case out <- chunk:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		emit := func(frame []byte) error {
			if run.format == sdktranslator.FormatOpenAI {
				if string(frame) == "[DONE]" {
					return nil
				}
				return send(cliproxyexecutor.StreamChunk{Payload: frame})
			}
			chunks := sdktranslator.TranslateStream(ctx, sdktranslator.FormatOpenAI, run.format, req.Model, helps.ApplyPatchOriginalRequest(req, opts), run.body, append([]byte("data: "), frame...), &param)
			for _, p := range chunks {
				if len(p) > 0 {
					if errSend := send(cliproxyexecutor.StreamChunk{Payload: p}); errSend != nil {
						return errSend
					}
				}
			}
			return nil
		}
		if errRead := run.read(ctx, emit); errRead != nil {
			_ = send(cliproxyexecutor.StreamChunk{Err: errRead})
			return
		}
		_ = emit([]byte("[DONE]"))
	}()
	return &cliproxyexecutor.StreamResult{Headers: run.response.Header.Clone(), Chunks: out}, nil
}

type traeRun struct {
	response *http.Response
	state    *traeSSEState
	body     []byte
	format   sdktranslator.Format
	reporter *helps.UsageReporter
}

func (e *TraeExecutor) start(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) (run *traeRun, err error) {
	model := thinking.ParseSuffix(req.Model).ModelName
	if model == "" {
		model = TraeDefaultModel
	}
	reporter := helps.NewExecutorUsageReporter(ctx, e, model, auth)
	reporter.SetStream(stream)
	defer reporter.TrackFailure(ctx, &err)
	creds := traeCredentialsFromAuth(auth)
	if creds.accessToken == "" {
		return nil, traeStatusError{code: 401, msg: "trae: missing access token"}
	}
	if opts.SourceFormat == "" {
		opts.SourceFormat = sdktranslator.FormatOpenAI
	}
	from, to := opts.SourceFormat, sdktranslator.FormatOpenAI
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	original, translated, changed, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, opts.Headers, e.cfg, from, to, model, original, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return nil, err
	}
	src := ojson.NewDoc(translated)
	if err = helps.ApplyRequestThinkingDoc(src, req, opts, from.String(), to.String(), e.Identifier(), changed); err != nil {
		return nil, err
	}
	if session, _ := opts.Metadata[cliproxyexecutor.DerivedSessionIDMetadataKey].(string); session != "" && !src.Get("prompt_cache_key").Exists() {
		_ = src.Set("prompt_cache_key", session)
	}
	accountKey := traeauth.CatalogueAccountKey(auth.ID, traeBaseURL(auth), creds.accessToken)
	route, found := traeauth.LookupModelRoute(accountKey, model)
	if !found {
		route = traeauth.FallbackModelRoute(model)
	}
	doc, names, err := helps.TraeChatBody(src, model, creds.agentHeaders(), opts.Headers, route)
	if err != nil {
		return nil, traeStatusError{code: 400, msg: err.Error()}
	}
	baseModel, channel, rawModelName := traeauth.EffectiveRoute(model, route)
	path := TraeChatPath
	if rawModelName != "" {
		path = traeauth.RawChatPath
	}
	helps.ApplyPayloadConfigWithRequestForExecutorDoc(e.cfg, e.Identifier(), model, to.String(), from.String(), "", doc, original, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
	body := doc.Bytes()
	reporter.SetTranslatedReasoningEffort(translated, to.String())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.agentEndpoint(auth, path), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	applyTraeChatHeaders(request, auth, creds, true, rawModelName != "", channel)
	client := *reporter.TrackHTTPClientRoundTripOnly(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if err = traeResponseError(response); err != nil {
		_ = response.Body.Close()
		return nil, err
	}
	state := newTraeSSEState(baseModel)
	state.names = names
	state.aggregate = !stream
	return &traeRun{response, state, translated, cliproxyexecutor.ResponseFormatOrSource(opts), reporter}, nil
}

func (r *traeRun) read(ctx context.Context, emit func([]byte) error) (err error) {
	defer func() {
		if closeErr := r.response.Body.Close(); closeErr != nil {
			log.WithError(closeErr).Debug("trae: close response body")
		}
		usage := helps.ParseOpenAIUsage(r.state.usageFrame())
		if err != nil {
			r.reporter.PublishFailureWithDetail(ctx, usage, err)
		} else {
			r.reporter.Publish(ctx, usage)
		}
	}()
	scanner := bufio.NewScanner(r.response.Body)
	scanner.Buffer(nil, 16<<20)
	state := r.state
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "event:") {
			state.event = strings.TrimSpace(line[6:])
			continue
		}
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimSpace(line[5:])
		} else if !strings.HasPrefix(line, "{") {
			continue
		}
		frames := state.dispatchEvent(state.event, line)
		state.event = ""
		if state.err != nil {
			return state.err
		}
		if emit != nil {
			for _, frame := range frames {
				if err = emit(frame); err != nil {
					return err
				}
			}
		}
		if state.finished {
			return nil
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = scanner.Err(); err != nil {
		return fmt.Errorf("trae: read stream: %w", err)
	}
	if state.finish != "" {
		frames := state.complete()
		if state.err != nil {
			return state.err
		}
		if emit != nil {
			for _, f := range frames {
				if err = emit(f); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return traeStatusError{code: 502, msg: "trae: stream ended without a terminal event"}
}

// Refresh rotates the Trae access token via ExchangeToken. The desktop client
// issues a long-lived refresh token during the /authorize flow; the executor
// mirrors that refresh path so tokens can be kept alive indefinitely.
func (e *TraeExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, fmt.Errorf("trae executor: auth is nil")
	}
	creds := traeCredentialsFromAuth(auth)
	if strings.TrimSpace(creds.refreshToken) == "" {
		return auth, nil
	}

	host := creds.apiHost
	if strings.TrimSpace(host) == "" {
		host = TraeOAuthHost
	}
	path := TraeExchangePath
	payload, err := traeauth.BoundRefresh(auth.Metadata, creds.agentHeaders(), creds.refreshToken)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		path = traeauth.ExchangeV3Path
	} else {
		payload, _ = json.Marshal(map[string]string{"ClientID": TraeClientID, "RefreshToken": creds.refreshToken, "ClientSecret": "-", "UserID": creds.uid})
	}
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(host, "/")+path, bytes.NewReader(payload))
	if errRequest != nil {
		return nil, errRequest
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Trae/"+TraeIdeVersion)

	if path == traeauth.ExchangeV3Path && creds.accessToken != "" {
		request.Header.Set("Authorization", "Cloud-IDE-JWT "+creds.accessToken)
	}
	client := *helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	httpResp, errDo := client.Do(request)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("trae executor: close exchange body error: %v", errClose)
		}
	}()
	respBody, errRead := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if errRead != nil {
		return nil, errRead
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, traeStatusError{code: httpResp.StatusCode, msg: fmt.Sprintf("trae: token exchange HTTP %d", httpResp.StatusCode)}
	}
	token, err := traeauth.ParseExchange(respBody)
	if err != nil {
		return nil, err
	}
	if token.UID != "" && creds.uid != "" && token.UID != creds.uid {
		return nil, fmt.Errorf("trae: refreshed account identity mismatch")
	}
	prepared := auth.Clone()
	if prepared.Metadata == nil {
		prepared.Metadata = make(map[string]any)
	}
	prepared.Metadata["access_token"] = token.AccessToken
	if strings.TrimSpace(token.RefreshToken) != "" {
		prepared.Metadata["refresh_token"] = token.RefreshToken
	}
	expiresAt := token.ExpiresAt
	if expiresAt > 0 {
		prepared.Metadata["expires_at"] = expiresAt
		prepared.Metadata["expired"] = time.Unix(expiresAt, 0).UTC().Format(time.RFC3339)
	}
	if prepared.Attributes == nil {
		prepared.Attributes = make(map[string]string)
	}
	prepared.Attributes["api_key"] = token.AccessToken
	return prepared, nil
}

// CountTokens is not supported by the SOLO CN channel.
func (e *TraeExecutor) CountTokens(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("trae executor: count tokens is not supported")
}

// agentEndpoint resolves the agent gateway from auth attributes, falling back
// to the public TraeAgentHost.
func (e *TraeExecutor) agentEndpoint(auth *cliproxyauth.Auth, path string) string {
	base := TraeAgentHost
	if auth != nil && auth.Attributes != nil {
		if configured := strings.TrimSpace(auth.Attributes["base_url"]); configured != "" {
			base = configured
		}
	}
	return strings.TrimRight(base, "/") + path
}

// traeCredentialsFromAuth resolves Trae credential fields from auth attributes
// (immutable) and metadata (mutable runtime state).
func traeCredentialsFromAuth(auth *cliproxyauth.Auth) traeAuthCredentials {
	var creds traeAuthCredentials
	if auth == nil {
		return creds
	}
	if auth.Attributes != nil {
		creds.accessToken = strings.TrimSpace(auth.Attributes["api_key"])
		creds.apiHost = strings.TrimSpace(auth.Attributes["api_host"])
		creds.uid = strings.TrimSpace(auth.Attributes["uid"])
		creds.machineID = strings.TrimSpace(auth.Attributes["machine_id"])
		creds.deviceID = strings.TrimSpace(auth.Attributes["device_id"])
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["access_token"].(string); ok && strings.TrimSpace(v) != "" {
			creds.accessToken = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["refresh_token"].(string); ok {
			creds.refreshToken = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["api_host"].(string); ok && strings.TrimSpace(v) != "" {
			creds.apiHost = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["uid"].(string); ok && strings.TrimSpace(v) != "" {
			creds.uid = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["machine_id"].(string); ok && strings.TrimSpace(v) != "" {
			creds.machineID = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["device_id"].(string); ok && strings.TrimSpace(v) != "" {
			creds.deviceID = strings.TrimSpace(v)
		}
	}
	if creds.apiHost == "" {
		creds.apiHost = TraeOAuthHost
	}
	return creds
}

// traeBaseURL resolves the configured gateway override for catalogue lookups.
func traeBaseURL(auth *cliproxyauth.Auth) string {
	if auth != nil && auth.Attributes != nil {
		return strings.TrimRight(strings.TrimSpace(auth.Attributes["base_url"]), "/")
	}
	return ""
}

// applyTraeChatHeaders sets the SOLO agent request headers. The desktop
// identity mirrors the OFM TRAE channel so both clients authenticate as the
// same shipped desktop build.
func applyTraeChatHeaders(req *http.Request, auth *cliproxyauth.Auth, creds traeAuthCredentials, stream, raw bool, channel string) {
	identity := creds.agentHeaders()
	if raw {
		traeauth.ApplyRawChatHeaders(req, identity, channel)
	} else {
		traeauth.ApplyAgentHeaders(req, identity, stream)
		traeauth.ApplyDesktopHeaders(req, identity)
	}
	if auth != nil {
		util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	}
}

// traeResponseError inspects an upstream HTTP response and converts non-2xx
// responses into a traeStatusError.
func traeResponseError(response *http.Response) error {
	if response == nil {
		return fmt.Errorf("trae executor: nil upstream response")
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	var detail map[string]any
	if json.Unmarshal(body, &detail) == nil && (detail["code"] != nil || detail["error"] != nil) {
		if upstream := traeUpstreamError(detail); upstream.code != http.StatusBadGateway {
			upstream.retry = parseRetryAfterHeader(response.Header, time.Now())
			return upstream
		}
	}
	return traeStatusError{code: response.StatusCode, msg: fmt.Sprintf("trae: upstream HTTP %d", response.StatusCode), retry: parseRetryAfterHeader(response.Header, time.Now())}
}

// traeStatusError carries an HTTP-like status code.
type traeStatusError struct {
	code           int
	msg            string
	retry          *time.Duration
	accessRejected bool
}

func (e traeStatusError) RetryAfter() *time.Duration { return e.retry }

func (e traeStatusError) Error() string         { return e.msg }
func (e traeStatusError) StatusCode() int       { return e.code }
func (e traeStatusError) IsRequestScoped() bool { return e.accessRejected }
func (e traeStatusError) IsRequestStop() bool   { return e.accessRejected }

// HTTP errors and in-band stream failures share the same business codes.
func traeUpstreamError(raw map[string]any) traeStatusError {
	businessCode := raw["code"]
	if detail, ok := raw["error"].(map[string]any); ok {
		if detail["code"] != nil {
			businessCode = detail["code"]
		}
		if detail["message"] != nil || detail["msg"] != nil {
			raw = detail
		}
	}
	var code int64
	switch v := businessCode.(type) {
	case float64:
		code = int64(v)
	case string:
		if parsed, errParse := strconv.ParseInt(strings.TrimSpace(v), 10, 64); errParse == nil {
			code = parsed
		}
	}
	msg, _ := raw["message"].(string)
	if strings.TrimSpace(msg) == "" {
		if v, ok := raw["msg"].(string); ok {
			msg = v
		}
	}
	status := traeUpstreamStatusCode(code, msg)
	return traeStatusError{
		code: status,
		msg:  fmt.Sprintf("trae error code=%d msg=%s", code, msg),
		// Explicit denials must not trigger quota cooldown or account failover.
		accessRejected: code == 4011 && status == http.StatusForbidden,
	}
}

// TRAE uses 4011 for both rate limits and explicit access denials.
func traeUpstreamStatusCode(code int64, msg string) int {
	switch code {
	case 4011:
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "access_rejected") || strings.Contains(lower, "[u002]") {
			return http.StatusForbidden
		}
		return http.StatusTooManyRequests
	case 4008:
		return http.StatusTooManyRequests
	case 4015, 4019:
		return http.StatusForbidden
	case 4001, 4023, 4026, 4000104:
		return http.StatusBadRequest
	}
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "rate limit") || strings.Contains(lower, "exceeded") {
		return http.StatusTooManyRequests
	}
	return http.StatusBadGateway
}

// traeSSEState only buffers text for non-stream callers. Both modes validate
// complete tool arguments before exposing calls to a downstream executor.
type traeSSEState struct {
	id, model, event, finish         string
	created                          int64
	content, reason                  strings.Builder
	usage                            map[string]any
	names                            map[string]string
	slots                            map[int]*traeToolSlot
	calls                            []any
	aggregate, roleEmitted, finished bool
	hasText                          bool
	err                              error
}

type traeToolSlot struct {
	id, name string
	args     strings.Builder
}

func newTraeSSEState(model string) *traeSSEState {
	return &traeSSEState{id: "chatcmpl-" + uuid.NewString(), model: model, created: time.Now().Unix(), slots: make(map[int]*traeToolSlot)}
}

func (s *traeSSEState) dispatchEvent(event, data string) [][]byte {
	if data == "[DONE]" {
		return s.complete()
	}
	if data == "" {
		return nil
	}
	var raw map[string]any
	if json.Unmarshal([]byte(data), &raw) != nil || raw == nil {
		s.err = traeStatusError{code: 502, msg: "trae: malformed stream event"}
		return nil
	}
	code := raw["code"]
	if event == "error" || (code != nil && fmt.Sprint(code) != "0") || (raw["error"] != nil && raw["error"] != false && raw["error"] != "") {
		s.err = traeUpstreamError(raw)
		return nil
	}
	if f, ok := raw["finish_reason"].(string); ok && f != "" {
		s.finish = f
	}
	s.observeUsage(raw)
	if event == "done" || event == "request_completion" {
		return s.complete()
	}
	text, _ := raw["response"].(string)
	reasoning, _ := raw["reasoning_content"].(string)
	switch event {
	case "output_text_delta":
		text, _ = raw["delta"].(string)
	case "reasoning_delta":
		reasoning, _ = raw["delta"].(string)
	case "tool_call_delta":
		s.addCall(raw, true)
	}
	switch calls := raw["tool_calls"].(type) {
	case []any:
		for _, item := range calls {
			if call, ok := item.(map[string]any); ok {
				s.addCall(call, false)
			}
		}
	case map[string]any:
		s.addCall(calls, false)
	}
	s.hasText = s.hasText || text != ""
	if text == "" && reasoning == "" {
		return nil
	}
	if s.aggregate {
		s.content.WriteString(text)
		s.reason.WriteString(reasoning)
		return nil
	}
	delta := map[string]any{}
	if text != "" {
		delta["content"] = text
	}
	if reasoning != "" {
		delta["reasoning_content"] = reasoning
	}
	return s.delta(delta)
}

func (s *traeSSEState) addCall(c map[string]any, v5 bool) {
	id, _ := c["id"].(string)
	fn, _ := c["function_call"].(map[string]any)
	if fn == nil {
		fn, _ = c["function"].(map[string]any)
	}
	name, _ := fn["name"].(string)
	arg := fn["arguments"]
	if v5 {
		if tid, _ := c["tool_call_id"].(string); tid != "" {
			id = tid
		}
		name, _ = c["tool_name"].(string)
		arg = c["arguments_delta"]
		if arg == nil {
			arg = c["arguments"]
		}
	}
	idx, _ := strconv.Atoi(fmt.Sprint(c["index"]))
	if c["index"] == nil && id != "" {
		idx = len(s.slots)
		for k, slot := range s.slots {
			if slot.id == id {
				idx = k
				break
			}
		}
	}
	slot := s.slots[idx]
	if slot == nil {
		slot = &traeToolSlot{}
		s.slots[idx] = slot
	}
	if id != "" {
		if slot.id != "" && slot.id != id {
			s.err = traeStatusError{code: 502, msg: "trae: conflicting tool call IDs"}
			return
		}
		slot.id = id
	}
	if name != "" {
		slot.name = name
	}
	switch a := arg.(type) {
	case string:
		slot.args.WriteString(a)
	case map[string]any:
		b, _ := json.Marshal(a)
		slot.args.Write(b)
	}
}

func (s *traeSSEState) observeUsage(raw map[string]any) {
	if u, ok := raw["usage"].(map[string]any); ok {
		raw = u
	}
	if s.usage == nil {
		s.usage = map[string]any{}
	}
	read := func(src map[string]any, keys ...string) (int64, bool) {
		var best int64
		found := false
		for _, k := range keys {
			if v := src[k]; v != nil {
				if n, err := strconv.ParseInt(fmt.Sprint(v), 10, 64); err == nil && n >= best {
					best = n
					found = true
				}
			}
		}
		return best, found
	}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
		if n, ok := read(raw, k); ok {
			s.usage[k] = n
		}
	}
	details := func(field, key string, aliases ...string) {
		nested, _ := raw[field].(map[string]any)
		n, ok := read(raw, aliases...)
		if v, exists := read(nested, aliases...); exists && v >= n {
			n, ok = v, true
		}
		if ok {
			s.usage[field] = map[string]int64{key: n}
		}
	}
	details("prompt_tokens_details", "cached_tokens", "cached_tokens", "cache_read_input_tokens", "prompt_cache_hit_tokens", "cache_read_input_tokens_total")
	details("completion_tokens_details", "reasoning_tokens", "reasoning_tokens", "reasoning_tokens_total")
}

func (s *traeSSEState) usageFrame() []byte {
	if len(s.usage) == 0 {
		return nil
	}
	b, _ := json.Marshal(map[string]any{"usage": s.usage})
	return b
}

func (s *traeSSEState) complete() [][]byte {
	if s.finished {
		return nil
	}
	s.finished = true
	if !s.hasText && len(s.slots) == 0 {
		s.err = traeStatusError{code: 502, msg: "trae: stream completed without content or tool calls"}
		return nil
	}
	if len(s.usage) > 0 && s.usage["total_tokens"] == nil {
		prompt, _ := s.usage["prompt_tokens"].(int64)
		completion, _ := s.usage["completion_tokens"].(int64)
		s.usage["total_tokens"] = prompt + completion
	}
	if s.finish == "" {
		s.finish = "stop"
	}
	var frames [][]byte
	if len(s.slots) > 0 {
		if s.finish != "stop" && s.finish != "tool_calls" {
			s.err = traeStatusError{code: 502, msg: "trae: incomplete tool calls"}
			return nil
		}
		indices := make([]int, 0, len(s.slots))
		for idx := range s.slots {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for i, idx := range indices {
			slot := s.slots[idx]
			name := slot.name
			if s.names != nil {
				name = s.names[name]
			}
			args := slot.args.String()
			if name == "" || !json.Valid([]byte(args)) || !strings.HasPrefix(strings.TrimSpace(args), "{") {
				s.err = traeStatusError{code: 502, msg: "trae: invalid or undeclared tool call"}
				return nil
			}
			if slot.id == "" {
				slot.id = "call_" + uuid.NewString()
			}
			call := map[string]any{"id": slot.id, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
			if !s.aggregate {
				call["index"] = i
			}
			s.calls = append(s.calls, call)
		}
		s.finish = "tool_calls"
		if !s.aggregate {
			frames = s.delta(map[string]any{"tool_calls": s.calls})
		}
	}
	if s.aggregate {
		return nil
	}
	return append(frames, s.frame(map[string]any{}, s.finish))
}

func (s *traeSSEState) delta(d map[string]any) [][]byte {
	var frames [][]byte
	if !s.roleEmitted {
		frames = append(frames, s.frame(map[string]any{"role": "assistant", "content": ""}, nil))
		s.roleEmitted = true
	}
	return append(frames, s.frame(d, nil))
}

func (s *traeSSEState) frame(delta map[string]any, finish any) []byte {
	obj := map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	if finish != nil && len(s.usage) > 0 {
		obj["usage"] = s.usage
	}
	b, _ := json.Marshal(obj)
	return b
}

func (s *traeSSEState) nonStreamResponse() []byte {
	msg := map[string]any{"role": "assistant", "content": s.content.String()}
	if s.reason.Len() > 0 {
		msg["reasoning_content"] = s.reason.String()
	}
	if len(s.calls) > 0 {
		msg["tool_calls"] = s.calls
	}
	obj := map[string]any{"id": s.id, "object": "chat.completion", "created": s.created, "model": s.model, "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": s.finish}}}
	if len(s.usage) > 0 {
		obj["usage"] = s.usage
	}
	b, _ := json.Marshal(obj)
	return b
}
