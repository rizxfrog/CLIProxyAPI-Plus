package magpie

import (
	"context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

func closeSourceBody(body io.Closer) {
	if err := body.Close(); err != nil {
		log.Debug("magpie: could not close upstream body")
	}
}

// The execution channel accepts only reviewed, unsigned JSON. A signed or
// encoded payload needs its own pre-signing barrier; never repair it here.
func prepareExecutionHeaders(h http.Header) bool {
	for key, values := range h {
		name := strings.ToLower(key)
		switch name {
		case "host", "connection", "proxy-authorization", "proxy-connection", "transfer-encoding", "upgrade", "trailer", "x-management-key", "content-length", "content-encoding", "digest", "content-digest", "content-md5", "signature", "signature-input", "x-sign", "x-api-sign":
			return false
		case "authorization":
			if len(values) != 1 || !strings.HasPrefix(strings.ToLower(values[0]), "bearer ") {
				return false
			}
		}
		if strings.Contains(name, "signature") || strings.HasPrefix(name, "x-amz-") {
			return false
		}
		if strings.HasPrefix(name, "x-magpie-") || strings.HasPrefix(name, "x-cpa-") || strings.HasPrefix(name, "x-forwarded-") || name == "forwarded" || name == "x-real-ip" {
			delete(h, key)
		}
	}
	// Let the Go transport negotiate/decode gzip, while retaining a provider's
	// explicit identity encoding (important for time-to-first-token).
	if !strings.EqualFold(h.Get("Accept-Encoding"), "identity") {
		h.Del("Accept-Encoding")
	}
	return true
}

func (a *executionAttempt) prepare(ctx context.Context, req *pluginapi.HTTPRequest) (bool, error) {
	policy := a.owner.execution
	if !prepareExecutionHeaders(req.Headers) {
		return false, errAccountUnsupported
	}
	if (req.Method == http.MethodGet || req.Method == http.MethodHead) && len(req.Body) == 0 && slices.Contains(policy.Controls, req.URL) {
		return false, nil
	}
	if req.Method != http.MethodPost || !slices.Contains(policy.Targets, req.URL) || !pluginhost.SourceExecutionContext(ctx) {
		return false, errAccountUnsupported
	}
	media, params, err := mime.ParseMediaType(req.Headers.Get("Content-Type"))
	if err != nil || media != "application/json" || params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") || !ojson.ValidBytes(req.Body) {
		return false, errAccountUnsupported
	}
	doc := ojson.NewDoc(req.Body)
	if model := doc.Get("model"); model.Type != ojson.String || model.Str != a.model || doc.Get("signature").Exists() || doc.Get("sign").Exists() {
		return false, errAccountUnsupported
	}
	if !a.sent.CompareAndSwap(false, true) {
		return false, errAccountUnsupported
	}
	// The JS loader has finished every business mutation. Nothing below this
	// point, including a redirect, is allowed to rebuild or repair this JSON.
	helps.FinalizePayloadDoc(ctx, doc)
	req.Body = doc.Bytes()
	if len(req.Body) > executionUploadLimit {
		return false, errAccountOversized
	}
	return true, nil
}

// Each fetch is subordinate to one attempt. Scope and grant validity are
// checked at the network boundary, not only when the loader is constructed.
func (a *executionAttempt) fetch(ctx context.Context, req pluginapi.HTTPRequest, redirect string) (*http.Response, error) {
	switch redirect {
	case "follow", "manual", "error":
	default:
		return nil, errAccountUnsupported
	}
	if !a.current(ctx) {
		return nil, errAccountSession
	}
	business, err := a.prepare(ctx, &req)
	if err != nil {
		a.proc.metrics.denied.Add(1)
		return nil, err
	}
	for hop := 0; hop <= 5; hop++ {
		if !a.current(ctx) {
			return nil, errAccountSession
		}
		resp, errHTTP := pluginhost.OpenSourceHTTP(ctx, a.client, req, business)
		if business && a.owner.js == "deveco" {
			a.attachQueueRelease(req, resp)
			// A queued task is not idempotent, even at another approved URL.
			if resp != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 && redirect != "manual" {
				closeSourceBody(resp.Body)
				return nil, errAccountNetwork
			}
		}
		if errHTTP != nil {
			return nil, errAccountNetwork
		}
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
		default:
			return resp, nil
		}
		location := resp.Header.Get("Location")
		if location == "" || redirect == "manual" {
			return resp, nil
		}
		closeSourceBody(resp.Body)
		if redirect == "error" {
			return nil, errAccountNetwork
		}
		prev := resp.Request.URL
		next, errURL := prev.Parse(location)
		if errURL != nil || next.User != nil || next.Opaque != "" || next.Scheme != prev.Scheme || next.Host != prev.Host || next.Fragment != "" {
			return nil, errAccountNetwork
		}
		if req.Method == http.MethodPost && (resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303) {
			req.Method, req.Body = http.MethodGet, nil
			req.Headers.Del("Content-Type")
			business = false
		}
		req.URL = next.String()
		approved := a.owner.execution.Controls
		if business {
			approved = a.owner.execution.Targets
		}
		if !slices.Contains(approved, req.URL) {
			return nil, errAccountNetwork
		}
	}
	return nil, errAccountNetwork
}

func (a *executionAttempt) current(ctx context.Context) bool {
	return ctx.Err() == nil && a.owner.currentProcess() == a.proc && coreauth.PluginExecutionCurrent(ctx)
}

// DevEco uses a separate queue-release POST after an answer, refusal or
// cancellation. Bind it to the original task on the same origin. The JS
// callback never receives a general post-cancel HTTP capability.
func (a *executionAttempt) attachQueueRelease(req pluginapi.HTTPRequest, resp *http.Response) {
	if req.Headers.Get("X-Deveco-Task") == "" {
		return
	}
	origin, err := url.Parse(req.URL)
	if err != nil {
		return
	}
	endpoint := origin.Scheme + "://" + origin.Host + "/sse/codeGenie/exitSessionQueue"
	if !slices.Contains(a.owner.execution.Controls, endpoint) {
		return
	}
	release := sync.OnceFunc(func() {
		headers := http.Header{"Content-Type": {"application/json"}}
		for _, key := range []string{"Session-Id", "X-Deveco-Session", "X-Deveco-Task", "Chat-Id", "Authorization"} {
			value := req.Headers.Get(key)
			if value == "" {
				return
			}
			headers.Set(key, value)
		}
		// The task can be released on normal request cancellation, but never
		// after the deployment grant has been revoked.
		cleanup := pluginapi.HTTPRequest{Method: http.MethodPost, URL: endpoint + "?modelId=" + url.QueryEscape(a.model), Headers: headers}
		ctx := a.owner.accounts.ctx
		if a.owner.streams != nil {
			ctx = a.owner.streams.ctx
		}
		r, errRelease := pluginhost.OpenSourceHTTP(ctx, a.client, cleanup, false)
		if errRelease != nil {
			log.Debug("magpie: queue release unavailable")
			return
		}
		closeSourceBody(r.Body)
	})
	if resp == nil {
		release()
		return
	}
	resp.Body = &leasedBody{ReadCloser: resp.Body, release: release}
}
