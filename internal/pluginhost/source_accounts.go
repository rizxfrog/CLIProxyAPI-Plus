package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// AccountProvider resolves one published source, never an alias, retired
// artifact or same-named native provider. Callers fence on its generation.
func (h *Host) AccountProvider(id string) (pluginapi.AuthProvider, uint64) {
	if h == nil {
		return nil, 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	record := h.sourced[id]
	if record.source == nil || record.plugin.Capabilities.AuthProvider == nil || h.isPluginFusedLocked(id) || !h.recordCurrentLocked(record) {
		return nil, 0
	}
	return record.plugin.Capabilities.AuthProvider, record.source.generation
}

func (s *pluginTokenStorage) CloneTokenStorage() baseauth.TokenStorage {
	if s == nil {
		return nil
	}
	return &pluginTokenStorage{provider: s.provider, rawJSON: bytes.Clone(s.rawJSON), meta: cloneAnyMap(s.meta)}
}

// AccountHTTPClient carries only the host's transport policy. The source
// is responsible for approving each URL, including any redirect destination.
func (h *Host) AccountHTTPClient(a *coreauth.Auth) pluginapi.HostHTTPClient {
	return h.newHTTPClient(a)
}

// CommitSourceAuth binds a runtime update to the same local client used for
// inference. The manager checks the selected credential and owner at commit.
func CommitSourceAuth(ctx context.Context, client pluginapi.HostHTTPClient, data pluginapi.AuthData) error {
	c, ok := client.(*hostHTTPClient)
	if !ok || c == nil || c.host == nil || c.auth == nil || c.auth.ID != data.ID || c.auth.Provider != data.Provider {
		return coreauth.ErrPluginAuthConflict
	}
	next := c.host.AuthDataToCoreAuth(data, "", data.ID)
	return coreauth.CommitPluginExecutionAuth(ctx, next)
}

// OpenSourceHTTP performs a single hop on the bound account transport. The
// source, not net/http, validates redirects. Control-plane traffic must not
// replace the observed model endpoint or start a second billing attempt.
func OpenSourceHTTP(ctx context.Context, client pluginapi.HostHTTPClient, req pluginapi.HTTPRequest, business bool) (*http.Response, error) {
	c, ok := client.(*hostHTTPClient)
	if !ok || c == nil || c.host == nil {
		return nil, errors.New("missing source transport")
	}
	r, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	r.Header = req.Headers.Clone()
	transport := helps.NewProxyAwareHTTPClient(c.proxyContext(ctx), c.host.currentRuntimeConfig(), c.auth, 0)
	if transport == nil {
		return nil, errors.New("missing source client")
	}
	single := *transport
	single.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if business {
		if c.upstream != nil {
			c.upstream.ObserveHTTP(r)
		}
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
	}
	return single.Do(r)
}

var ErrAccountResponseSize = errors.New("oversized account response")

// DoAccountHTTP performs one bounded, non-streaming control-plane exchange.
// Never follow a redirect or send authorization bodies to inference logs,
// usage observers or retry machinery. The caller supplies the cancellation.
func DoAccountHTTP(ctx context.Context, client pluginapi.HostHTTPClient, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	resp, err := OpenSourceHTTP(ctx, client, req, false)
	if err != nil {
		return pluginapi.HTTPResponse{}, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Warn("pluginhost: closing account response failed")
		}
	}()
	const limit = 700 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return pluginapi.HTTPResponse{}, err
	}
	if len(body) > limit {
		return pluginapi.HTTPResponse{}, ErrAccountResponseSize
	}
	return pluginapi.HTTPResponse{StatusCode: resp.StatusCode, Headers: resp.Header, Body: body}, nil
}
