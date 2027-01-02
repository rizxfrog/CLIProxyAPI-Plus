package magpie

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The loader receives the native model and translated request only. It never
// sees the frontend request, client key, request headers or proxy settings.
type executionRequest struct {
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	Format   string          `json:"format"`
	Stream   bool            `json:"stream"`
	Session  string          `json:"session"`
	Auth     json.RawMessage `json:"auth"`
	Account  string          `json:"account"`
	Revision string          `json:"revision"`
	Body     []byte          `json:"-"`
}

func (l *lease) Execute(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	resp, err := l.openExecution(ctx, req, false)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	return executionResponse(ctx, req.Format, resp)
}

func (l *lease) ExecuteStream(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	resp, err := l.openExecution(ctx, req, true)
	if err != nil {
		return pluginapi.ExecutorStreamResponse{}, err
	}
	return executionStream(ctx, req.Format, resp)
}

func (*lease) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, coreauth.NewRequestScopedError("magpie: provider token counting is not supported", http.StatusNotImplemented)
}
func (*lease) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, coreauth.NewRequestScopedError("magpie: arbitrary HTTP operations are not supported", http.StatusForbidden)
}

// An attempt and its outbound callbacks share one grant, one business POST
// and one optional access-token update. Never replay an uncertain exchange.
type executionAttempt struct {
	owner   *lease
	proc    *process
	client  pluginapi.HostHTTPClient
	model   string
	sent    atomic.Bool
	updated atomic.Bool
}

func (l *lease) openExecution(ctx context.Context, req pluginapi.ExecutorRequest, stream bool) (*http.Response, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !pluginhost.SourceExecutionContext(ctx) || !coreauth.PluginExecutionCurrent(ctx) || l.execution == nil || l.accounts == nil || req.AuthID == "" || req.AuthMetadata["magpie_execution"] != true || req.AuthMetadata["magpie_instance"] != l.id || req.AuthProvider != l.provider {
		return nil, coreauth.NewRequestScopedError("magpie: execution is not authorized", http.StatusForbidden)
	}
	format, ok := l.execution.Models[req.Model]
	if !ok || format != req.Format || req.Alt != "" {
		return nil, coreauth.NewRequestScopedError("magpie: unsupported model or operation", http.StatusBadRequest)
	}
	e, rev, err := l.unpack(req.AuthProvider, req.StorageJSON)
	if err != nil || req.AuthMetadata["magpie_revision"] != rev || req.AuthMetadata["magpie_refresh_pending"] == rev {
		return nil, coreauth.NewRequestScopedError("magpie: stale credential", http.StatusConflict)
	}
	if len(req.Payload) > executionUploadLimit {
		return nil, coreauth.NewRequestScopedError("magpie: request is too large", http.StatusRequestEntityTooLarge)
	}
	if !ojson.ValidBytes(req.Payload) || !ojson.ParseBytes(req.Payload).IsObject() {
		return nil, coreauth.NewRequestScopedError("magpie: expected a JSON object", http.StatusBadRequest)
	}
	session := helps.ProviderSessionUUID(l.id+"\x00"+req.AuthID, req.Metadata)
	if session == "" {
		session = rand.Text()
	}
	call := executionRequest{Provider: l.js, Model: req.Model, Format: format, Stream: stream, Session: session, Auth: e.Auth, Account: req.AuthID, Revision: rev, Body: req.Payload}
	g := l.group
	g.bridge.mu.Lock()
	if g.leases[l.id] != l || g.proc == nil {
		g.bridge.mu.Unlock()
		return nil, coreauth.NewRequestScopedError("magpie: runtime unavailable", http.StatusServiceUnavailable)
	}
	a := &executionAttempt{owner: l, proc: g.proc, client: req.HTTPClient, model: req.Model}
	g.inflight++
	g.bridge.mu.Unlock()
	// Release only once the outer consumer closes the body, not when the
	// supervisor returns HTTP headers. Revocation cancels blocked child I/O.
	child, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.streams.ctx, cancel)
	release := sync.OnceFunc(func() { stop(); cancel(); g.finishCall() })
	update := func(callCtx context.Context, grant json.RawMessage) error {
		errUpdate := a.update(callCtx, req.AuthID, req.AuthMetadata, e.Auth, grant)
		if errUpdate != nil {
			a.proc.metrics.rejectedWrites.Add(1)
		}
		return errUpdate
	}
	resp, err := a.proc.execute(child, l.instance, call, a.fetch, update)
	if err != nil {
		release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if a.sent.Load() {
			return nil, invalidResult("upstream outcome unknown")
		}
		if errors.Is(err, errAccountOversized) {
			return nil, coreauth.NewRequestScopedError("magpie: execution data too large", http.StatusRequestEntityTooLarge)
		}
		return nil, coreauth.NewRequestScopedError("magpie: execution unavailable", http.StatusServiceUnavailable)
	}
	if child.Err() != nil || l.streams.ctx.Err() != nil || !a.sent.Load() && resp.StatusCode < 400 {
		closeSourceBody(resp.Body)
		release()
		return nil, invalidResult("invalid or retired execution")
	}
	resp.Body = &leasedBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

type leasedBody struct {
	io.ReadCloser
	release func()
}

func (b *leasedBody) Close() error { defer b.release(); return b.ReadCloser.Close() }

// Only a fresh access token and expiry may change during inference. Account
// identity, provider-private fields and one-use refresh grants are immutable.
func (a *executionAttempt) update(ctx context.Context, id string, metadata map[string]any, stored, proposed json.RawMessage) error {
	l := a.owner
	if !l.execution.Writeback || l.caps.Rotating || l.currentProcess() != a.proc || !coreauth.PluginExecutionCurrent(ctx) {
		return errAccountUnsupported
	}
	prev, err := decodeGrant(stored)
	if err != nil || prev.Type != "oauth" {
		return errCredential
	}
	next, err := decodeGrant(proposed)
	if err != nil || next.Type != "oauth" || next.Access == "" || next.Refresh != prev.Refresh || next.Expires > 0 && next.Expires <= time.Now().UnixMilli() {
		return errCredential
	}
	var before, after map[string]any
	if json.Unmarshal(stored, &before) != nil || json.Unmarshal(proposed, &after) != nil {
		return errCredential
	}
	for _, field := range []string{"access", "expires"} {
		delete(before, field)
		delete(after, field)
	}
	if !reflect.DeepEqual(before, after) {
		return errCredential
	}
	if next.Access == prev.Access && next.Expires == prev.Expires {
		return nil
	}
	if !a.updated.CompareAndSwap(false, true) {
		return coreauth.ErrPluginAuthConflict
	}
	// Apply approved fields to the private host copy, not to the submitted
	// object, so normalization by JS cannot replace any other opaque value.
	doc := ojson.NewDoc(stored)
	if err = doc.Set("access", next.Access); err != nil {
		return errCredential
	}
	if next.Expires != prev.Expires {
		if next.Expires == 0 {
			return errCredential
		}
		if err = doc.Set("expires", next.Expires); err != nil {
			return errCredential
		}
	}
	data, err := l.project(doc.Bytes(), rand.Text(), metadata)
	if err != nil {
		return err
	}
	data.ID, data.FileName = id, id
	return pluginhost.CommitSourceAuth(ctx, a.client, data)
}
