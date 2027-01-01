package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestLoomyImageGenerationRoutesAndPayload(t *testing.T) {
	const model = "loomy-image-test"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/images/generations" || r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("token") != "fixture" || r.Header.Get("Accept") != "application/json" || r.Header.Get("X-Loomy-Request-Purpose") != "image_generate" {
			t.Error("unexpected image endpoint or session headers")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || ojson.GetBytes(body, "model").String() != "configured" || ojson.GetBytes(body, "size").Exists() || ojson.GetBytes(body, "prompt").String() != "clouds" || ojson.GetBytes(body, "messages").Exists() {
			t.Errorf("unexpected outgoing image request: %s (%v)", body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":123,"data":[{"url":"https://example.invalid/image.png"}],"points_consumed":110}`)
	}))
	defer server.Close()
	cfg := &config.Config{}
	rules := []config.PayloadModelRule{{Name: model}}
	cfg.Payload.Override = []config.PayloadRule{{Models: rules, Params: map[string]any{"model": "configured"}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: rules, Params: []string{"size"}}}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(runtimeexecutor.NewLoomyExecutor(cfg))
	auth := &coreauth.Auth{ID: t.Name(), Provider: "loomy", Status: coreauth.StatusActive, Attributes: map[string]string{"base_url": server.URL + "/api/v1"}, Metadata: map[string]any{"access_token": "fixture"}}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{
		{ID: model, Type: registry.OpenAIImageModelType, SupportedOutputModalities: []string{"image"}},
		{ID: "loomy-video-guard", Type: "loomy", SupportedOutputModalities: []string{"video"}},
	})
	defer reg.UnregisterClient(auth.ID)
	manager.RefreshSchedulerEntry(auth.ID)
	h := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	const payload = `{"model":"loomy-image-test","prompt":"clouds","size":"1024x1024"}`
	start := helps.PayloadConfigEvaluationCount()
	result := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", strings.NewReader(payload), h.ImagesGenerations)
	if result.Code != 200 || ojson.GetBytes(result.Body.Bytes(), "points_consumed").Int() != 110 || ojson.GetBytes(result.Body.Bytes(), "data.0.url").String() != "https://example.invalid/image.png" {
		t.Fatalf("unexpected response %d: %s", result.Code, result.Body.String())
	}
	if count := helps.PayloadConfigEvaluationCount() - start; count != 1 {
		t.Fatalf("payload rules evaluated %d times", count)
	}
	for _, tc := range []struct {
		path, payload string
		handler       gin.HandlerFunc
	}{
		{imagesGenerationsPath, `{"model":"loomy-image-test","prompt":"clouds","stream":true}`, h.ImagesGenerations},
		{imagesEditsPath, payload, h.ImagesEdits},
		{"/v1/chat/completions", `{"model":"loomy-image-test","messages":[{"role":"user","content":"hi"}]}`, h.ChatCompletions},
		{"/v1/chat/completions", `{"model":"loomy-video-guard","stream":true,"messages":[{"role":"user","content":"hi"}]}`, h.ChatCompletions},
	} {
		resp := performImagesEndpointRequest(t, tc.path, "application/json", strings.NewReader(tc.payload), tc.handler)
		if resp.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", tc.path, resp.Code, resp.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Errorf("unexpected upstream calls: %d", calls.Load())
	}
}
