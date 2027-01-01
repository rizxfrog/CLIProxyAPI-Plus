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
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
	traeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// The gateway host, app id and IDE version live in internal/auth/trae so the
// catalogue probe and the executor authenticate with one definition.
const (
	// TraeOAuthHost hosts ExchangeToken / GetUserInfo.
	TraeOAuthHost    = traeauth.OAuthHost
	TraeExchangePath = "/cloudide/api/v3/trae/oauth/ExchangeToken"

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

// TraeExecutor bridges CN Agent streams through OpenAI format.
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

// PrepareRequest injects desktop credentials into an ad-hoc request.
func (e *TraeExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	creds := traeCredentialsFromAuth(auth)
	traeauth.ApplyAgentHeaders(req, creds.agentHeaders(), true)
	traeauth.ApplyDesktopHeaders(req, creds.agentHeaders())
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
	response     *http.Response
	state        *traeSSEState
	body         []byte
	format       sdktranslator.Format
	reporter     *helps.UsageReporter
	post         func(context.Context, string, *ojson.Doc) (*http.Response, error)
	continuation *ojson.Doc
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
	route, err := traeauth.ResolveModelRoute(ctx, accountKey, model)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, traeStatusError{code: 400, msg: err.Error()}
	}
	base := traeBaseURL(auth)
	if base == "" || base == traeauth.AgentHost {
		base = traeauth.GenerationHost
	}
	identity := creds.agentHeaders()
	identity.MachineID, identity.DeviceID = traeauth.DesktopIdentity(identity.UID, identity.MachineID, identity.DeviceID)
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	upload := func(mime string, data []byte) (string, error) {
		client := *helps.NewProxyAwareHTTPClient(httptransport.WithoutDecorator(ctx), e.cfg, auth, 0)
		client.CheckRedirect = noRedirect
		request := &http.Request{Header: make(http.Header)}
		traeauth.ApplyGenerationHeaders(request, identity, "")
		util.ApplyCustomHeadersFromAttrs(request, auth.Attributes)
		return helps.UploadTraeImage(ctx, &client, base, request.Header, mime, data)
	}
	path := traeauth.GeneratePath
	build := helps.TraeV5Body
	if os.Getenv("DSH_TRAE_AGENT_V3") == "1" {
		path, build = traeauth.TaskPath, helps.TraeTaskBody
	}
	doc, err := build(src, identity, opts.Headers, route, upload)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var status interface{ StatusCode() int }
		if errors.As(err, &status) {
			return nil, err
		}
		return nil, traeStatusError{code: 400, msg: err.Error()}
	}
	reporter.SetTranslatedReasoningEffort(translated, to.String())
	client := *reporter.TrackHTTPClientRoundTripOnly(helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0))
	client.CheckRedirect = noRedirect
	state := newTraeSSEState(route.ModelID)
	state.aggregate = !stream
	run = &traeRun{state: state, body: translated, format: cliproxyexecutor.ResponseFormatOrSource(opts), reporter: reporter}
	if path == traeauth.GeneratePath && doc.Get("run_context.capabilities.mcp_tools.0").Exists() {
		run.continuation = helps.TraeContinuationBase(doc)
	}
	finalize := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), model, to.String(), "", original, req, opts, auth)
	run.post = func(ctx context.Context, path string, doc *ojson.Doc) (*http.Response, error) {
		finalize.FinalizeDoc(doc)
		if doc.Len() > traeauth.MaxRequestBytes || path == traeauth.TaskPath && len(doc.Get("user_input").Raw) > 256<<10 {
			return nil, traeStatusError{code: http.StatusRequestEntityTooLarge, msg: "trae: request exceeds agent input limit", stop: true}
		}
		headers := &http.Request{Header: make(http.Header)}
		traeauth.ApplyGenerationHeaders(headers, identity, path)
		util.ApplyCustomHeadersFromAttrs(headers, auth.Attributes)
		body, errSeal := traeauth.SealGeneration(headers.Header, doc.Bytes())
		if errSeal != nil {
			return nil, fmt.Errorf("trae: seal request: %w", errSeal)
		}
		request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
		if errRequest != nil {
			return nil, errRequest
		}
		request.Header = headers.Header
		return doTraeRequest(&client, request)
	}
	run.response, err = run.post(ctx, path, doc)
	if err != nil {
		return nil, err
	}
	if path == traeauth.GeneratePath {
		state.v5 = helps.NewTraeV5Events(doc)
	} else {
		state.task = helps.NewTraeTaskEvents(doc)
	}
	return run, nil
}

func doTraeRequest(client *http.Client, request *http.Request) (*http.Response, error) {
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.Header.Get("Content-Encoding") != "" {
		response.Body, err = helps.DecodeResponseBody(response.Body, response.Header)
		if err != nil {
			return nil, fmt.Errorf("trae: decode response: %w", err)
		}
		response.Header.Del("Content-Encoding")
		response.Header.Del("Content-Length")
	}
	if err = traeResponseError(response); err != nil {
		_ = response.Body.Close()
		return nil, err
	}
	return response, nil
}

func (r *traeRun) read(ctx context.Context, emit func([]byte) error) (err error) {
	defer func() {
		if v5 := r.state.v5; ctx.Err() != nil && v5 != nil && v5.ContextID != "" && !r.state.finished {
			stop := ojson.NewDocString(`{"action":"cancel"}`)
			_ = stop.Set("context_id", v5.ContextID)
			go func() {
				if resp, errStop := r.post(context.WithoutCancel(ctx), traeauth.StopPath, stop); errStop == nil {
					_ = resp.Body.Close()
				}
			}()
		}
		if !r.state.finished {
			r.state.finalizeUsage()
		}
		// Keep the original refusal if an accounting-only tail is malformed.
		if r.state.pending != nil && ctx.Err() == nil {
			err = r.state.pending
		}
		if failure, ok := err.(traeStatusError); ok && r.state.consumed() {
			// Don't replay a billed turn, even for aggregate requests where
			// nothing has yet been sent downstream.
			failure.stop = true
			failure.retry = nil
			err = failure
		}
		usage := helps.ParseOpenAIUsage(r.state.usageFrame())
		if err != nil {
			r.reporter.PublishFailureWithDetail(ctx, usage, err)
		} else {
			r.reporter.Publish(ctx, usage)
		}
	}()
	response := r.response
	for round := 1; ; round++ {
		r.state.more = false
		err = r.readRound(ctx, response, emit)
		if err != nil || !r.state.more || r.state.pending != nil {
			return err
		}
		if round >= 10 || r.continuation == nil || r.state.v5.ContextID == "" {
			return traeStatusError{code: 502, msg: "trae: cannot continue tool discovery", stop: true}
		}
		next := helps.TraeContinuation(r.continuation, r.state.v5)
		response, err = r.post(ctx, traeauth.GeneratePath, next)
		if err != nil {
			return err
		}
	}
}

func (r *traeRun) readRound(ctx context.Context, response *http.Response, emit func([]byte) error) (err error) {
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			log.WithError(closeErr).Debug("trae: close response body")
		}
	}()
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(nil, 16<<20)
	state := r.state
	state.headers = response.Header
	dispatch := func(data string) error {
		frames := state.dispatchEvent(state.event, data)
		state.event = ""
		if emit != nil {
			for _, frame := range frames {
				if errEmit := emit(frame); errEmit != nil {
					return errEmit
				}
			}
		}
		// A refusal may be followed by usage. Drain only accounting events
		// and never expose output after the first failure.
		if state.pending != nil {
			return nil
		}
		return state.err
	}
	var partial strings.Builder
	for scanner.Scan() {
		line := strings.TrimLeft(scanner.Text(), " \t")
		switch {
		case line == "":
			if partial.Len() != 0 {
				return traeStatusError{code: 502, msg: "trae: malformed stream event"}
			}
			if state.event != "" {
				if err = dispatch(""); err != nil || state.finished || state.more {
					return err
				}
			}
			continue
		case strings.HasPrefix(line, "event:"):
			if partial.Len() != 0 {
				return traeStatusError{code: 502, msg: "trae: malformed stream event"}
			}
			state.event = strings.TrimSpace(line[6:])
			continue
		case strings.HasPrefix(line, "data:"):
			line = strings.TrimPrefix(line[5:], " ")
			if line == "" {
				continue
			}
		case !strings.HasPrefix(line, "{"):
			continue
		}
		// Trae can split one object over several data lines or send a
		// sequence of complete objects without intervening blank lines.
		if partial.Len() != 0 || strings.HasPrefix(strings.TrimSpace(line), "{") && !json.Valid([]byte(line)) {
			if partial.Len()+len(line) > 16<<20 {
				return traeStatusError{code: 502, msg: "trae: stream event too large"}
			}
			partial.WriteString(line)
			if !strings.HasSuffix(strings.TrimSpace(line), "}") || !json.Valid([]byte(partial.String())) {
				continue
			}
			line = partial.String()
			partial.Reset()
		}
		if err = dispatch(strings.TrimSpace(line)); err != nil || state.finished || state.more {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if state.pending != nil {
		return nil
	}
	if err = scanner.Err(); err != nil {
		return traeStatusError{code: 502, msg: fmt.Sprintf("trae: read stream: %v", err)}
	}
	if partial.Len() == 0 && state.event == "" && state.finish != "" {
		return dispatch("[DONE]")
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
		payload, _ = json.Marshal(map[string]string{"ClientID": traeauth.ClientID, "RefreshToken": creds.refreshToken, "ClientSecret": "-", "UserID": creds.uid})
	}
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(host, "/")+path, bytes.NewReader(payload))
	if errRequest != nil {
		return nil, errRequest
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Trae/"+traeauth.IdeVersion)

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

// traeCredentialsFromAuth resolves Trae credential fields from auth attributes
// (immutable) and metadata (mutable runtime state).
func traeCredentialsFromAuth(auth *cliproxyauth.Auth) traeAuthCredentials {
	var creds traeAuthCredentials
	if auth == nil {
		return creds
	}
	creds.accessToken = traeauth.CredentialValue(auth.Attributes, auth.Metadata, "access_token", "api_key")
	creds.refreshToken = traeauth.CredentialValue(auth.Attributes, auth.Metadata, "refresh_token")
	creds.apiHost = traeauth.CredentialValue(auth.Attributes, auth.Metadata, "api_host")
	creds.uid = traeauth.CredentialValue(auth.Attributes, auth.Metadata, "uid")
	creds.machineID = traeauth.CredentialValue(auth.Attributes, auth.Metadata, "machine_id")
	creds.deviceID = traeauth.CredentialValue(auth.Attributes, auth.Metadata, "device_id")
	if creds.apiHost == "" {
		creds.apiHost = TraeOAuthHost
	}
	return creds
}

// traeBaseURL resolves the configured gateway override for catalogue lookups.
func traeBaseURL(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return traeauth.GatewayOverride(auth.Attributes, auth.Metadata)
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
	var detail any
	if json.Unmarshal(body, &detail) != nil {
		detail = string(body)
	}
	var fields traeErrorFields
	switch v := detail.(type) {
	case map[string]any:
		fields = traeFields(v)
		var state traeSSEState
		state.observeUsage(v)
		fields.committed = state.consumed()
	case float64:
		fields.code = max(0, traeNumber(v))
	case string:
		fields.message = v
	}
	return fields.failure(response.StatusCode, response.Header)
}

// traeStatusError carries an HTTP-like status code.
type traeStatusError struct {
	code  int
	msg   string
	retry *time.Duration
	stop  bool
}

func (e traeStatusError) RetryAfter() *time.Duration { return e.retry }

func (e traeStatusError) Error() string         { return e.msg }
func (e traeStatusError) StatusCode() int       { return e.code }
func (e traeStatusError) IsRequestScoped() bool { return e.stop }
func (e traeStatusError) IsRequestStop() bool   { return e.stop }

type traeErrorFields struct {
	code          int64
	message       string
	committed     bool
	symbolicQuota bool
}

func traeRefusalPriority(code int64) int {
	switch code {
	case 1005:
		return 3
	case 4008:
		return 2
	case 4011:
		return 1
	}
	return 0
}

func traeNumber(value any) int64 {
	switch v := value.(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		if v >= 0 && v <= 1<<53-1 && float64(int64(v)) == v {
			return int64(v)
		}
	case string:
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 53); err == nil {
			return int64(n)
		}
	}
	return -1
}

// Only inspect documented error envelopes. A trace ID or generated text
// containing a business code must never change credential availability.
func traeFields(raw map[string]any) traeErrorFields {
	meta, _ := raw["ResponseMetadata"].(map[string]any)
	inner, _ := meta["Error"].(map[string]any)
	detail, _ := raw["error"].(map[string]any)
	var fields traeErrorFields
	var messages []string
	for _, row := range []map[string]any{inner, detail, raw} {
		if row == nil {
			continue
		}
		for _, key := range []string{"message", "msg", "Message", "error", "code", "Code"} {
			value := row[key]
			text, _ := value.(string)
			text = strings.TrimSpace(text)
			if key == "code" || key == "Code" {
				n := traeNumber(value)
				if n > 0 && (fields.code == 0 || traeRefusalPriority(n) > traeRefusalPriority(fields.code)) {
					fields.code = n
				}
				if !strings.EqualFold(text, "insufficient_quota") && !strings.EqualFold(text, "quota_exceeded") {
					continue
				}
				fields.symbolicQuota = true
			}
			if text != "" && !slices.Contains(messages, text) {
				messages = append(messages, text)
			}
		}
	}
	fields.message = strings.Join(messages, ", ")
	return fields
}

var (
	traeBusinessPattern = regexp.MustCompile(`(?i)(?:^|\bcode["']?\s*[:=]\s*["']?|\b(?:and|or)\s+|[,，/、]\s*)(1005|4008|4011)(?:$|[^\w.-])`)
	traeEmbeddedPattern = regexp.MustCompile(`(?i)\b(?:http(?:\s+error)?|(?:error|status)\s*(?:code)?)\s*[:=]?\s*(4\d\d)\b`)
	traeTooLargePattern = regexp.MustCompile(`(?i)\bEntryTooBig\b|request entity too large|payload too large`)
)

func (f traeErrorFields) failure(status int, headers http.Header) traeStatusError {
	code, msg := f.code, f.message
	if traeRefusalPriority(code) == 0 {
		for _, match := range traeBusinessPattern.FindAllStringSubmatch(msg, -1) {
			if n := traeNumber(match[1]); traeRefusalPriority(n) > traeRefusalPriority(code) {
				code = n
			}
		}
	}
	embedded := 0
	for _, match := range traeEmbeddedPattern.FindAllStringSubmatch(msg, -1) {
		n, _ := strconv.Atoi(match[1])
		if n == 413 || embedded == 0 && n != 408 && n != 425 {
			embedded = n
		}
	}
	inBand := status < 400
	stop := f.committed
	quota := false
	lower := strings.ToLower(msg)
	businessStatus := traeUpstreamStatusCode(code, msg)
	switch {
	case status == 413 || status < 500 && (code == 413 || embedded == 413 || traeTooLargePattern.MatchString(msg)):
		status, stop = 413, true
	case status == 444 || embedded == 444 || code == 444:
		status, stop = 444, true
	case businessStatus != http.StatusBadGateway:
		status = businessStatus
		stop = stop || code == 1005 || code == 4026 || strings.Contains(lower, "access_rejected") || strings.Contains(lower, "[u002]")
		quota = status == 429 && code == 4008
	case status < 500 && strings.Contains(lower, "quota"):
		status, quota = 429, true
	case status < 500 && (strings.Contains(lower, "rate limit") || strings.Contains(lower, "rate_limit")):
		status = 429
	case inBand && embedded != 0:
		status = embedded
	case inBand && code >= 400 && code < 600:
		status = int(code)
	case inBand:
		status = 502
	}
	failure := traeStatusError{code: status, stop: stop, msg: fmt.Sprintf("trae: upstream HTTP %d", status)}
	if inBand || code > 0 {
		failure.msg = fmt.Sprintf("trae error code=%d msg=%s", code, msg)
	}
	if !stop {
		delay := parseRetryAfterHeader(headers, time.Now())
		switch {
		case quota:
			wait := time.Hour
			delay = &wait
		case status == 429 || status == 404:
			wait := time.Minute
			if delay != nil {
				wait = min(*delay, 30*time.Minute)
			}
			delay = &wait
		}
		failure.retry = delay
	}
	return failure
}

func traeUpstreamStatusCode(code int64, msg string) int {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "access_rejected") || strings.Contains(lower, "[u002]") {
		return http.StatusForbidden
	}
	switch code {
	case 1001:
		return http.StatusUnauthorized
	case 1005:
		return http.StatusForbidden
	case 4008, 4011:
		return http.StatusTooManyRequests
	case 4015, 4019:
		return http.StatusForbidden
	case 4001, 4023, 4026, 4000104:
		return http.StatusBadRequest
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
	slots                            []*traeToolSlot
	headers                          http.Header
	cacheReads                       []int64
	reasoningTokens                  int64
	calls                            []any
	aggregate, roleEmitted, finished bool
	hasText, hasReasoning, committed bool
	err, pending                     error
	v5                               *helps.TraeV5Events
	task                             *helps.TraeTaskEvents
	more                             bool
}

type traeToolSlot struct {
	id, name       string
	index          int64
	args, snapshot strings.Builder
}

func newTraeSSEState(model string) *traeSSEState {
	return &traeSSEState{id: "chatcmpl-" + uuid.NewString(), model: model, created: time.Now().Unix()}
}

func (s *traeSSEState) dispatchEvent(event, data string) [][]byte {
	terminal := event == "done" || event == "request_completion" || event == "turn_completion" || event == "chat_done"
	if data == "[DONE]" || data == "" && terminal {
		data = "{}"
		if event == "" {
			event = "done"
		}
		terminal = true
	}
	if data == "" && event != "error" {
		return nil
	}
	var raw map[string]any
	if json.Unmarshal([]byte(data), &raw) != nil || raw == nil {
		if event == "error" {
			raw = map[string]any{"message": data}
		} else {
			s.err = traeStatusError{code: 502, msg: "trae: malformed stream event"}
			return nil
		}
	}
	if parent := raw["parent_agent_run_id"]; parent != nil && parent != "" {
		return nil
	}
	if event == "" {
		event, _ = raw["event"].(string)
		if event == "" {
			event, _ = raw["type"].(string)
		}
	}
	if event == "tool_call_delta" || event == "tool_call" {
		s.committed = true
	}
	// V5 usage belongs to the round, not necessarily the initial prompt.
	if s.v5 == nil || event != "token_usage" || s.pending != nil || raw["prompt_tokens"] == nil && raw["completion_tokens"] == nil {
		s.observeUsage(raw)
	}
	if s.pending != nil {
		if terminal {
			return s.complete()
		}
		return nil
	}
	if event == "error" || raw["code"] != nil || raw["Code"] != nil || raw["error"] != nil || raw["ResponseMetadata"] != nil {
		fields := traeFields(raw)
		meta, _ := raw["ResponseMetadata"].(map[string]any)
		if event == "error" || fields.code != 0 && fields.code != 200 || meta["Error"] != nil ||
			raw["error"] != nil && raw["error"] != false && raw["error"] != "" || fields.symbolicQuota {
			s.err = fields.failure(http.StatusOK, s.headers)
			s.pending = s.err
			if terminal {
				return s.complete()
			}
			return nil
		}
	}
	if s.task != nil || s.v5 != nil && event != "" && event != "output" && event != "done" {
		var err error
		if s.v5 != nil {
			event, raw, err = s.v5.Handle(event, raw)
		} else {
			event, raw, err = s.task.Handle(event, raw)
		}
		if err != nil {
			s.err = traeStatusError{code: 502, msg: err.Error(), stop: true}
			return nil
		}
		switch event {
		case "":
			return nil
		case "continue":
			s.more, s.committed = true, true
			return nil
		case "error":
			s.err = traeFields(raw).failure(http.StatusOK, s.headers)
			s.pending = s.err
			return nil
		}
		terminal = event == "done"
		s.observeUsage(raw)
	}
	if f, ok := raw["finish_reason"].(string); ok && f != "" {
		s.finish = f
	}
	text, _ := raw["response"].(string)
	reasoning, _ := raw["reasoning_content"].(string)
	switch calls := raw["tool_calls"].(type) {
	case []any:
		for _, item := range calls {
			if call, ok := item.(map[string]any); ok {
				s.addCall(call)
			}
		}
	case map[string]any:
		s.addCall(calls)
	}
	if terminal {
		if _, exists := raw["finish_reason"]; exists && s.finish == "" {
			s.err = traeStatusError{code: 502, msg: "trae: malformed finish reason"}
			return nil
		}
		if s.err != nil {
			return nil
		}
		return s.complete()
	}
	s.hasText = s.hasText || strings.TrimSpace(text) != ""
	s.hasReasoning = s.hasReasoning || strings.TrimSpace(reasoning) != ""
	if s.err != nil {
		return nil
	}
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

func (s *traeSSEState) addCall(c map[string]any) {
	id, _ := c["id"].(string)
	fn, _ := c["function_call"].(map[string]any)
	if fn == nil {
		fn, _ = c["function"].(map[string]any)
	}
	name, _ := fn["name"].(string)
	arg := fn["arguments"]
	if tid, _ := c["tool_call_id"].(string); tid != "" {
		if id != "" && id != tid {
			s.err = traeStatusError{code: 502, msg: "trae: conflicting tool call IDs"}
			return
		}
		id = tid
	}
	idx := traeNumber(c["index"])
	if c["index"] != nil && idx < 0 {
		s.err = traeStatusError{code: 502, msg: "trae: invalid tool call index"}
		return
	}
	// An ID and its index may arrive on different frames. Match a partial
	// identity only when exactly one existing call is compatible.
	var slot, candidate *traeToolSlot
	ambiguous := false
	for _, existing := range s.slots {
		if id != "" && id == existing.id || idx >= 0 && idx == existing.index {
			if slot != nil || id != "" && existing.id != "" && id != existing.id || idx >= 0 && existing.index >= 0 && idx != existing.index {
				s.err = traeStatusError{code: 502, msg: "trae: conflicting tool call IDs"}
				return
			}
			slot = existing
		} else if (id == "" || existing.id == "") && (idx < 0 || existing.index < 0) {
			ambiguous = candidate != nil
			candidate = existing
		}
	}
	if slot == nil {
		if ambiguous {
			s.err = traeStatusError{code: 502, msg: "trae: ambiguous tool call fragment"}
			return
		}
		slot = candidate
	}
	if slot == nil {
		slot = &traeToolSlot{index: -1}
		s.slots = append(s.slots, slot)
	}
	if id != "" {
		slot.id = id
	}
	if idx >= 0 {
		slot.index = idx
	}
	if name != "" {
		if slot.name != "" && slot.name != name {
			s.err = traeStatusError{code: 502, msg: "trae: conflicting tool names"}
			return
		}
		slot.name = name
	}
	var piece string
	switch a := arg.(type) {
	case nil:
		return
	case string:
		piece = a
	case map[string]any:
		b, _ := json.Marshal(a)
		piece = string(b)
	default:
		s.err = traeStatusError{code: 502, msg: "trae: invalid tool arguments"}
		return
	}
	// Keep literal concatenation authoritative when valid: a nested object
	// can legitimately repeat the beginning of the outer object.
	prev := slot.args.String()
	if slot.snapshot.Len() > 0 {
		prev = slot.snapshot.String()
	}
	if prev != "" && strings.HasPrefix(piece, prev) && strings.HasPrefix(strings.TrimSpace(prev), "{") {
		slot.snapshot.Reset()
		slot.snapshot.WriteString(piece)
	} else if slot.snapshot.Len() > 0 {
		slot.snapshot.WriteString(piece)
	}
	slot.args.WriteString(piece)
}

func (s *traeSSEState) observeUsage(raw map[string]any) {
	meta, _ := raw["ResponseMetadata"].(map[string]any)
	for _, value := range []any{raw, raw["data"], raw["error"], meta["Error"]} {
		row, _ := value.(map[string]any)
		if row == nil {
			continue
		}
		text, _ := row["response"].(string)
		reasoning, _ := row["reasoning_content"].(string)
		s.committed = s.committed || text != "" || reasoning != ""
		if calls, ok := row["tool_calls"].([]any); ok {
			for _, item := range calls {
				if _, ok := item.(map[string]any); ok {
					s.committed = true
					break
				}
			}
		}
		nested, _ := row["usage"].(map[string]any)
		for _, src := range []map[string]any{row, nested} {
			for key, val := range src {
				switch key {
				case "input_tokens", "prompt_tokens", "inputTokens", "promptTokens":
					s.observeCount("prompt_tokens", val)
				case "completion_tokens", "output_tokens", "outputTokens", "completionTokens":
					s.observeCount("completion_tokens", val)
				case "total_tokens", "totalTokens":
					s.observeCount("total_tokens", val)
				case "reasoning_tokens", "reasoningTokens", "reasoning_tokens_total":
					s.observeCount("reasoning_tokens", val)
				case "cached_tokens", "cache_read_input_tokens", "cacheReadInputTokens", "prompt_cache_hit_tokens", "cache_read_input_tokens_total":
					s.observeCount("cached_tokens", val)
				case "input_tokens_details", "prompt_tokens_details", "completion_tokens_details", "output_tokens_details":
					details, _ := val.(map[string]any)
					s.observeCount("cached_tokens", details["cached_tokens"])
					s.observeCount("reasoning_tokens", details["reasoning_tokens"])
				}
			}
		}
	}
}

func (s *traeSSEState) observeCount(key string, value any) {
	n := traeNumber(value)
	if n < 0 {
		return
	}
	if s.usage == nil {
		s.usage = make(map[string]any)
	}
	s.committed = s.committed || n > 0
	switch key {
	case "cached_tokens":
		s.cacheReads = append(s.cacheReads, n)
	case "reasoning_tokens":
		s.reasoningTokens = max(s.reasoningTokens, n)
	default:
		old, _ := s.usage[key].(int64)
		s.usage[key] = max(old, n)
	}
}

func (s *traeSSEState) consumed() bool {
	return s.committed || s.hasText || s.hasReasoning || len(s.slots) != 0
}

func (s *traeSSEState) finalizeUsage() {
	if s.usage == nil {
		return
	}
	prompt, _ := s.usage["prompt_tokens"].(int64)
	var cached int64
	for _, n := range s.cacheReads {
		if prompt == 0 || n <= prompt {
			cached = max(cached, n)
		}
	}
	if cached > 0 {
		s.usage["prompt_tokens_details"] = map[string]int64{"cached_tokens": cached}
		if prompt == 0 {
			prompt = cached
			s.usage["prompt_tokens"] = prompt
		}
	}
	if s.reasoningTokens > 0 {
		s.usage["completion_tokens_details"] = map[string]int64{"reasoning_tokens": s.reasoningTokens}
	}
	completion, _ := s.usage["completion_tokens"].(int64)
	total, _ := s.usage["total_tokens"].(int64)
	s.usage["total_tokens"] = max(total, prompt+completion)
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
	s.finalizeUsage()
	if s.pending != nil {
		return nil
	}
	if !s.hasText && len(s.slots) == 0 && !(s.hasReasoning && s.finish == "length") {
		if s.model == "deepseek-v4.1-flash-1214" && s.hasReasoning && (s.finish == "stop" || s.finish == "") {
			s.err = traeStatusError{code: 502, msg: "trae: TRAE_REASONING_ONLY: the model finished with reasoning but no answer or tool call", stop: true}
			if !s.aggregate && len(s.usage) != 0 {
				b, _ := json.Marshal(map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model, "choices": []any{}, "usage": s.usage})
				return [][]byte{b}
			}
		} else {
			s.err = traeStatusError{code: 502, msg: "trae: stream completed without content or tool calls"}
		}
		return nil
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
		sort.SliceStable(s.slots, func(i, j int) bool { return s.slots[i].index < s.slots[j].index })
		for i, slot := range s.slots {
			name := slot.name
			args := slot.args.String()
			if args == "" {
				args = "{}"
			} else if slot.snapshot.Len() > 0 && !json.Valid([]byte(args)) {
				args = slot.snapshot.String()
			}
			if name == "" || s.v5 != nil && !s.v5.Declares(name) || !json.Valid([]byte(args)) || !strings.HasPrefix(strings.TrimSpace(args), "{") {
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
