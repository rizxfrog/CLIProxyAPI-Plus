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

var ErrAccountResponseSize = errors.New("oversized account response")

// DoAccountHTTP performs one bounded, non-streaming control-plane exchange.
// Never follow a redirect or send authorization bodies to inference logs,
// usage observers or retry machinery. The caller supplies the cancellation.
func DoAccountHTTP(ctx context.Context, client pluginapi.HostHTTPClient, req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	c, ok := client.(*hostHTTPClient)
	if !ok || c == nil || c.host == nil {
		return pluginapi.HTTPResponse{}, errors.New("missing account transport")
	}
	r, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return pluginapi.HTTPResponse{}, err
	}
	r.Header = req.Headers.Clone()
	transport := helps.NewProxyAwareHTTPClient(c.proxyContext(ctx), c.host.currentRuntimeConfig(), c.auth, 0)
	if transport == nil {
		return pluginapi.HTTPResponse{}, errors.New("missing account client")
	}
	single := *transport
	single.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := single.Do(r)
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
