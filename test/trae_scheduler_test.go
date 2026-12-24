package test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	runtime "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// An in-band SOLO quota error arrives under HTTP 200. Exercise the real
// scheduler so an empty successful response cannot hide the cooldown.
func TestTraeInBandQuotaReachesScheduler(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: {\"code\":4011,\"message\":\"rate limit\"}\n\n")
	}))
	defer server.Close()
	m := auth.NewManager(nil, nil, nil)
	m.RegisterExecutor(executor.NewTraeExecutor(&config.Config{}))
	account := &auth.Auth{ID: t.Name(), Provider: "trae", Attributes: map[string]string{"api_key": "test", "base_url": server.URL}}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(account.ID, "trae", []*registry.ModelInfo{{ID: "glm-5.3"}, {ID: "kimi-k3"}})
	t.Cleanup(func() { reg.UnregisterClient(account.ID) })
	if _, err := m.Register(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	req := runtime.Request{Model: "glm-5.3", Payload: []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`)}
	_, err := m.Execute(t.Context(), []string{"trae"}, req, runtime.Options{SourceFormat: translator.FormatOpenAI})
	current, _ := m.GetByID(account.ID)
	state := current.ModelStates[req.Model]
	if err == nil || state == nil || !state.Quota.Exceeded || !state.Unavailable || state.NextRetryAfter.IsZero() {
		t.Fatalf("expected model cooldown, got %v, state %+v", err, state)
	}
	if sibling := current.ModelStates["kimi-k3"]; sibling != nil && sibling.Unavailable {
		t.Fatal("unrelated model blocked")
	}
}
