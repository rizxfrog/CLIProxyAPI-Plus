package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// executeImages sends a plain JSON generation request, without chat translation.
func (e *LoomyExecutor) executeImages(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, path string, reporter *helps.UsageReporter) (resp cliproxyexecutor.Response, err error) {
	if path != openAICompatImagesGenerationsPath || opts.Stream || ojson.GetBytesNoCopy(req.Payload, "stream").Bool() {
		return resp, statusErr{code: http.StatusBadRequest, msg: "loomy: only non-streaming image generation is supported", requestScoped: true, requestStop: true}
	}
	if loomySession(auth) == "" {
		return resp, statusErr{code: http.StatusUnauthorized, msg: "loomy: missing session", credentialScoped: true}
	}
	if estimate, ok := auth.LoomySessionEstimate(); ok && !estimate.After(time.Now()) {
		if errProbe := e.probeSession(ctx, auth); errProbe != nil {
			return resp, errProbe
		}
	}
	model := thinking.ParseSuffix(req.Model).ModelName
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	doc := ojson.NewDoc(req.Payload)
	_ = doc.Set("model", model)
	_ = doc.Delete("stream")
	helps.NewPayloadFinalizer(e.cfg, e.Identifier(), model, "openai", "", original, req, opts, auth).FinalizeDoc(doc)
	body := doc.Bytes()
	url := strings.TrimSuffix(loomyChatURL(auth), "/chat/completions") + path
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return resp, err
	}
	call.Header.Set("Content-Type", "application/json;charset=utf-8")
	call.Header.Set("Accept", "application/json")
	call.Header.Set("X-Loomy-Request-Purpose", "image_generate")
	call.Header.Set("TurnId", uuid.NewString())
	call.Header.Set("Traceparent", helps.LoomyTraceparent(opts.Headers.Get("Traceparent")))
	if errPrepare := e.PrepareRequest(call, auth); errPrepare != nil {
		return resp, errPrepare
	}
	e.recordRequest(ctx, url, call.Header.Clone(), body, auth)
	response, err := e.loomyHTTPClient(ctx, auth, reporter).Do(call)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := response.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("loomy: closing image response")
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, response.StatusCode, response.Header.Clone())
	raw, errRead := io.ReadAll(response.Body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, raw)
	if failure := loomyUpstreamError(response.StatusCode, response.Header, raw); failure != nil {
		return resp, failure
	}
	if !json.Valid(raw) || (ojson.GetBytesNoCopy(raw, "data.0.url").String() == "" && ojson.GetBytesNoCopy(raw, "data.0.b64_json").String() == "") {
		return resp, statusErr{code: http.StatusBadGateway, msg: "loomy: missing image in response"}
	}
	reporter.Publish(ctx, helps.ParseOpenAIImageUsage(body, raw, call.Header.Get("Content-Type")))
	reporter.EnsurePublished(ctx)
	return cliproxyexecutor.Response{Payload: raw, Headers: response.Header.Clone()}, nil
}
