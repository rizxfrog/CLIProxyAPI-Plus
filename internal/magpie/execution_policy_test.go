package magpie

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestExecutionPolicyRestrictsTargets(t *testing.T) {
	const origin = "https://api.example.org"
	approved := []string{origin}
	policy := executionApproval{Models: map[string]string{"tenant/m": "openai"}, Targets: []string{origin + "/v1/messages"}, Controls: []string{origin + "/get?a=b"}}
	if !policy.valid(approved) {
		t.Fatal("valid exact URL denied")
	}
	for _, target := range []string{origin + "/get?a=c", origin + "/v1/../model", origin + "/v1/%2e%2e/model", origin + "/*", origin + "/x#f", origin + ".evil/v1", "https://user@api.example.org/v1", "http://api.example.org/v1"} {
		policy.Targets[0] = target
		if policy.valid(approved) {
			t.Errorf("implicitly trusted %s", target)
		}
	}
	policy.Targets[0] = origin + "/v1/messages"
	policy.Models["tenant/m"] = "unknown"
	if policy.valid(approved) {
		t.Fatal("accepted unsupported protocol")
	}
}

func TestExecutionAccountRedirectCannotReachInference(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", "/v1/messages?other=1")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	host := pluginhost.New()
	defer host.ShutdownAll()
	ctx := context.WithValue(t.Context(), reservedTargetsKey{}, []string{server.URL + "/v1/messages"})
	_, err := fetchAccount(ctx, host.AccountHTTPClient(nil), []string{server.URL}, pluginapi.HTTPRequest{URL: server.URL + "/token", Method: "POST", Headers: make(http.Header), Body: []byte(`{"opaque":"login"}`)})
	if err != errAccountNetwork || hits.Load() != 1 {
		t.Fatalf("control POST reached model endpoint: hits=%d err=%v", hits.Load(), err)
	}
}

func TestExecutionQueueReleaseOnCancellation(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/sse/codeGenie/exitSessionQueue" || r.URL.Query().Get("modelId") != "tenant/m" || r.Method != "POST" || r.Header.Get("X-Deveco-Task") != "msg" || r.Header.Get("Authorization") != "Bearer bound" || r.Header.Get("Cookie") != "" || r.ContentLength != 0 {
			t.Error("cleanup request escaped task binding")
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	host := pluginhost.New()
	defer host.ShutdownAll()
	state := newAccountState(t.Context())
	defer state.cancel()
	l := &lease{js: "deveco", accounts: state, execution: &executionApproval{Controls: []string{server.URL + "/sse/codeGenie/exitSessionQueue"}}}
	a := executionAttempt{owner: l, client: host.AccountHTTPClient(nil), model: "tenant/m"}
	req := pluginapi.HTTPRequest{URL: server.URL + "/v1/chat/completions", Headers: http.Header{"X-Deveco-Task": {"msg"}, "X-Deveco-Session": {"s"}, "Session-Id": {"s"}, "Chat-Id": {"chat"}, "Authorization": {"Bearer bound"}, "Cookie": {"discard"}}}
	resp := &http.Response{Body: io.NopCloser(strings.NewReader("aborted"))}
	a.attachQueueRelease(req, resp)
	closeSourceBody(resp.Body)
	closeSourceBody(resp.Body)
	if hits.Load() != 1 {
		t.Fatalf("release count=%d", hits.Load())
	}
	state.cancel()
	a.attachQueueRelease(req, nil)
	if hits.Load() != 1 {
		t.Fatal("revoked lease released a new task")
	}
}
