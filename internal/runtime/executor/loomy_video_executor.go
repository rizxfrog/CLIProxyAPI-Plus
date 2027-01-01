package executor

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

func (e *LoomyExecutor) videoRequest(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, reporter *helps.UsageReporter) (*http.Response, string, error) {
	if loomySession(auth) == "" {
		return nil, "", statusErr{code: 401, msg: "loomy: missing session", credentialScoped: true}
	}
	endpoint := strings.TrimSuffix(loomyChatURL(auth), "/chat/completions") + "/videos"
	method := http.MethodPost
	var id string
	var payload []byte
	var body io.Reader
	switch opts.Alt {
	case "videos/retrieve", "videos/content":
		id = ojson.GetBytesNoCopy(req.Payload, "request_id").String()
		if !helps.ValidLoomyVideoID(id) {
			return nil, "", statusErr{code: 404, msg: "loomy: invalid video task", requestScoped: true, requestStop: true}
		}
		method = http.MethodGet
		endpoint += "/" + id
		if opts.Alt == "videos/content" {
			endpoint += "/content"
		}
	case "":
		model := thinking.ParseSuffix(req.Model).ModelName
		doc, err := helps.LoomyVideoBody(model, req.Payload)
		if err != nil {
			return nil, "", statusErr{code: 400, msg: err.Error(), requestScoped: true, requestStop: true}
		}
		helps.NewPayloadFinalizer(e.cfg, e.Identifier(), model, "openai", "", req.Payload, req, opts, auth).FinalizeDoc(doc)
		payload = doc.Bytes()
		if len(payload) > helps.LoomyVideoMaxBytes {
			return nil, "", statusErr{code: 413, msg: "Loomy video request exceeds 3 MiB", requestScoped: true, requestStop: true}
		}
		body = bytes.NewReader(payload)
		reporter.SetTranslatedRequestMetadata(payload, "openai")
	default:
		return nil, "", statusErr{code: 400, msg: "loomy: unsupported video operation", requestScoped: true, requestStop: true}
	}
	call, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, "", err
	}
	if err := e.PrepareRequest(call, auth); err != nil {
		return nil, "", err
	}
	call.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		call.Header.Set("Content-Type", "application/json;charset=utf-8")
		call.Header.Set("Idempotency-Key", uuid.NewString())
		call.Header.Set("TurnId", uuid.NewString())
		// Never replay a billable start after an ambiguous transport failure.
		call.GetBody = nil
	}
	if estimate, ok := auth.LoomySessionEstimate(); ok && !estimate.After(time.Now()) {
		if err := e.probeSession(ctx, auth); err != nil {
			return nil, "", err
		}
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{URL: endpoint, Method: method, Headers: call.Header.Clone(), Body: payload, Provider: e.Identifier(), AuthID: auth.ID, AuthLabel: auth.Label})
	res, err := e.loomyHTTPClient(ctx, auth, reporter).Do(call)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", statusErr{code: 502, msg: "loomy: video request failed", requestStop: true}
	}
	if opts.Alt == "videos/content" {
		switch res.StatusCode {
		case 301, 302, 303, 307, 308:
			if err := res.Body.Close(); err != nil {
				log.WithError(err).Warn("loomy: closing video redirect")
			}
			base := *call.URL
			base.Path = strings.TrimSuffix(base.Path, "/videos/"+id+"/content") + "/"
			base.RawPath = ""
			res, err = helps.LoomyVideoDownload(ctx, e.cfg, auth, &base, res.Header.Get("Location"))
			if err != nil {
				return nil, "", statusErr{code: 502, msg: "loomy: video download failed", requestStop: true}
			}
			if res.StatusCode != http.StatusOK || strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "json") {
				if err := res.Body.Close(); err != nil {
					log.WithError(err).Warn("loomy: closing video download")
				}
				return nil, "", statusErr{code: 502, msg: "loomy: video download rejected", requestStop: true}
			}
			return res, id, nil
		}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		defer func() {
			if err := res.Body.Close(); err != nil {
				log.WithError(err).Warn("loomy: closing video error")
			}
		}()
		if res.StatusCode < 400 {
			return nil, "", statusErr{code: 502, msg: "loomy: unexpected video redirect", requestStop: true}
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		return nil, "", loomyUpstreamError(res.StatusCode, res.Header, raw)
	}
	return res, id, nil
}

func (e *LoomyExecutor) executeVideo(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, reporter *helps.UsageReporter) (out cliproxyexecutor.Response, err error) {
	if opts.Alt == "videos/content" {
		return out, statusErr{code: 400, msg: "loomy: video downloads require binary streaming", requestScoped: true, requestStop: true}
	}
	res, id, err := e.videoRequest(ctx, auth, req, opts, reporter)
	if err != nil {
		return out, err
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			log.WithError(err).Warn("loomy: closing video task")
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil || len(raw) > 8<<20 {
		return out, statusErr{code: 502, msg: "loomy: incomplete video task", requestStop: true}
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, res.StatusCode, res.Header.Clone())
	helps.AppendAPIResponseChunk(ctx, e.cfg, raw)
	// A failed task can contain error.code without rejecting the API request.
	switch ojson.GetBytesNoCopy(raw, "status").String() {
	case "failed", "cancelled", "expired":
	default:
		if failure := loomyUpstreamError(res.StatusCode, res.Header, raw); failure != nil {
			return out, failure
		}
	}
	task, ok := helps.LoomyVideoTask(raw, id)
	if !ok {
		return out, statusErr{code: 502, msg: "loomy: invalid video task", requestStop: true}
	}
	reporter.ObserveResponseModel(task)
	if id == "" {
		reporter.Publish(ctx, helps.ParseOpenAIUsage(task))
	} else {
		reporter.EnsurePublished(ctx)
	}
	return cliproxyexecutor.Response{Payload: task, Headers: res.Header.Clone()}, nil
}

func (e *LoomyExecutor) streamVideoContent(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, reporter *helps.UsageReporter) (*cliproxyexecutor.StreamResult, error) {
	if opts.Alt != "videos/content" {
		return nil, statusErr{code: 400, msg: "loomy: only video downloads can stream", requestScoped: true, requestStop: true}
	}
	res, _, err := e.videoRequest(ctx, auth, req, opts, reporter)
	if err != nil {
		return nil, err
	}
	closeBody := func() {
		if err := res.Body.Close(); err != nil {
			log.WithError(err).Warn("loomy: closing video content")
		}
	}
	contentType := strings.ToLower(res.Header.Get("Content-Type"))
	reader := bufio.NewReader(res.Body)
	first, err := reader.Peek(1)
	if err != nil || strings.Contains(contentType, "json") || strings.HasPrefix(contentType, "text/") || first[0] == '{' || first[0] == '<' || first[0] == '[' {
		defer closeBody()
		raw, _ := io.ReadAll(io.LimitReader(reader, 8<<20))
		if failure := loomyUpstreamError(res.StatusCode, res.Header, raw); failure != nil {
			return nil, failure
		}
		return nil, statusErr{code: 502, msg: "loomy: expected video content", requestStop: true}
	}
	if !strings.HasPrefix(contentType, "video/") {
		contentType = "video/mp4"
	}
	headers := http.Header{"Content-Type": {contentType}}
	if length := res.Header.Get("Content-Length"); length != "" {
		headers.Set("Content-Length", length)
	}
	chunks := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(chunks)
		defer closeBody()
		for {
			buf := make([]byte, 64<<10)
			n, readErr := reader.Read(buf)
			if n > 0 {
				select {
				case chunks <- cliproxyexecutor.StreamChunk{Payload: buf[:n]}:
				case <-ctx.Done():
					reporter.PublishFailure(ctx, ctx.Err())
					return
				}
			}
			if readErr == io.EOF {
				reporter.EnsurePublished(ctx)
				return
			}
			if readErr != nil {
				failure := statusErr{code: 502, msg: "loomy: truncated video download", requestStop: true, streamTruncated: true}
				reporter.PublishFailure(ctx, failure)
				select {
				case chunks <- cliproxyexecutor.StreamChunk{Err: failure}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: chunks}, nil
}
