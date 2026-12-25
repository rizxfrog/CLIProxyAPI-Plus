package test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	runtime "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestTraeAccessRejectionStopsRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{"http", false},
		{"stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				const denial = `{"code":4011,"message":"access_rejected [U002]"}`
				if tc.stream {
					_, _ = io.WriteString(w, "event: error\ndata: "+denial+"\n\n")
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, denial)
			}))
			defer server.Close()
			m := auth.NewManager(nil, nil, nil)
			m.RegisterExecutor(executor.NewTraeExecutor(&config.Config{}))
			reg := registry.GetGlobalRegistry()
			const model = "glm-5.3"
			ids := []string{t.Name() + "-a", t.Name() + "-b"}
			for _, id := range ids {
				account := &auth.Auth{ID: id, Provider: "trae", Attributes: map[string]string{"api_key": "test", "base_url": server.URL}}
				reg.RegisterClient(id, "trae", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				if _, err := m.Register(t.Context(), account); err != nil {
					t.Fatal(err)
				}
			}
			req := runtime.Request{Model: model, Payload: []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`)}
			opts := runtime.Options{SourceFormat: translator.FormatOpenAI, Stream: tc.stream}
			var err error
			if tc.stream {
				var result *runtime.StreamResult
				result, err = m.ExecuteStream(t.Context(), []string{"trae"}, req, opts)
				if err == nil {
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
				}
			} else {
				_, err = m.Execute(t.Context(), []string{"trae"}, req, opts)
			}
			var status interface{ StatusCode() int }
			if !errors.As(err, &status) || status.StatusCode() != http.StatusForbidden || calls.Load() != 1 {
				t.Fatalf("expected one attempt and 403, got %d attempts, %v", calls.Load(), err)
			}
			for _, id := range ids {
				current, _ := m.GetByID(id)
				if state := current.ModelStates[model]; current.Unavailable || (state != nil && (state.Unavailable || state.Quota.Exceeded)) {
					t.Fatalf("access rejection changed availability of %s: %+v", id, state)
				}
			}
		})
	}
}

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
