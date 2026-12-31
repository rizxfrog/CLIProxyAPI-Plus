package cliproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type devEcoStudio func(*http.Request) (*http.Response, error)

func (f devEcoStudio) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func (f devEcoStudio) RoundTripperFor(*coreauth.Auth) http.RoundTripper  { return f }

func devEcoCredential(id string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, FileName: id, Provider: "deveco", Status: coreauth.StatusActive, Metadata: map[string]any{
		"type": "deveco", "access_token": id, "refresh_token": "synthetic.payload.grant", "expired": time.Now().Add(30 * time.Minute).Format(time.RFC3339),
		"deveco_models": map[string]any{"studio-alpha": map[string]any{"thinking": true, "levels": []any{"low", "high"}, "tools": true, "context": "65536", "inputs": []any{"TEXT", "IMAGE"}}, "studio-private": map[string]any{}},
	}}
}

func TestDevEcoPublicationAfterReloadAndRefresh(t *testing.T) {
	ctx := t.Context()
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	a := devEcoCredential("deveco-test.json")
	if _, err := store.Save(ctx, a); err != nil {
		t.Fatal(err)
	}
	list, err := store.List(ctx)
	if err != nil || len(list) != 1 || list[0].AuthKind() != coreauth.AuthKindOAuth || list[0].Metadata["refresh_token"] != a.Metadata["refresh_token"] {
		t.Fatalf("credential did not reload: %v", err)
	}
	cfg := &config.Config{OAuthExcludedModels: map[string][]string{"deveco": {"studio-private"}}, OAuthModelAlias: map[string][]config.OAuthModelAlias{"deveco": {{Name: "studio-alpha", Alias: "studio-public"}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	s := &Service{cfg: cfg, coreManager: manager}
	t.Cleanup(manager.AddHook(devEcoCatalogHook{service: s}))
	base, err := manager.Register(ctx, list[0])
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(base.ID) })
	s.completeModelRegistrationForAuth(ctx, base)
	models := reg.GetModelsForClient(base.ID)
	if len(models) != 1 || models[0].ID != "studio-public" || models[0].ContextLength != 65536 || models[0].Thinking == nil || !slices.Equal(models[0].Thinking.Levels, []string{"low", "high"}) || !slices.Contains(models[0].SupportedParameters, "tools") || !slices.Contains(models[0].SupportedInputModalities, "IMAGE") {
		t.Fatalf("catalog not restored: %+v", models)
	}
	for _, id := range []string{"studio-new", "", "studio-back"} {
		fresh := base.Clone()
		rows := map[string]any{}
		if id != "" {
			rows[id] = map[string]any{}
		}
		fresh.Metadata["deveco_models"] = rows
		fresh.Metadata["access_token"] = "new-" + id
		base, err = manager.UpdateRefreshedAuth(ctx, base, fresh)
		if err != nil {
			t.Fatal(err)
		}
		models = reg.GetModelsForClient(base.ID)
		if id == "" && len(models) != 0 || id != "" && (len(models) != 1 || models[0].ID != id) {
			t.Fatalf("expected %q after refresh; got %+v", id, models)
		}
	}
	base.Disabled = true
	base.Status = coreauth.StatusDisabled
	if _, err = manager.Update(ctx, base); err != nil || len(reg.GetModelsForClient(base.ID)) != 0 {
		t.Fatalf("disabled credential still published: %v", err)
	}
}

func TestDevEcoPublicEndpointsAndFailover(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 2)
	var refused, completed atomic.Int32
	manager.SetRoundTripperProvider(devEcoStudio(func(r *http.Request) (*http.Response, error) {
		respond := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if r.URL.Path == "/sse/codeGenie/exitSessionQueue" {
			return respond(200, `{}`)
		}
		if r.URL.Path != "/sse/codeGenie/maas/v2/no-stream/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			return respond(500, `{}`)
		}
		body, _ := io.ReadAll(r.Body)
		if ojson.GetBytesNoCopy(body, "model").String() != "studio-alpha" || !strings.Contains(string(body), "question") {
			t.Errorf("unexpected translation: %s", body)
		}
		switch r.Header.Get("Authorization") {
		case "Bearer a-suspended":
			refused.Add(1)
			return respond(200, `{"error":{"message":"Account has been temporarily suspended","code":403}}`)
		case "Bearer b-available":
			completed.Add(1)
		default:
			t.Error("unexpected bearer")
		}
		return respond(200, `{"id":"chatcmpl-example","created":1700000000,"object":"chat.completion","model":"studio-alpha","choices":[{"index":0,"message":{"role":"assistant","content":"studio-answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
	}))
	s := &Service{cfg: cfg, coreManager: manager}
	for _, id := range []string{"a-suspended", "b-available"} {
		a, err := manager.Register(t.Context(), devEcoCredential(id))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if !s.refreshModelRegistrationForAuth(a) {
			t.Fatal("could not register credential")
		}
	}
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	chat := openai.NewOpenAIAPIHandler(base)
	router := gin.New()
	router.GET("/v1/models", chat.OpenAIModels)
	router.POST("/v1/chat/completions", chat.ChatCompletions)
	router.POST("/v1/responses", openai.NewOpenAIResponsesAPIHandler(base).Responses)
	router.POST("/v1/messages", claude.NewClaudeCodeAPIHandler(base).ClaudeMessages)
	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest("GET", "/v1/models", nil))
	if !strings.Contains(list.Body.String(), "studio-alpha") {
		t.Fatal("published model missing")
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"studio-alpha","messages":[{"role":"user","content":"question"}]}`},
		{"/v1/responses", `{"model":"studio-alpha","input":"question"}`},
		{"/v1/messages", `{"model":"studio-alpha","max_tokens":32,"messages":[{"role":"user","content":"question"}]}`},
	} {
		r := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "studio-answer") {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
	a, _ := manager.GetByID("a-suspended")
	// Keep the grant valid across both observations. Token expiry is a
	// separate scheduler gate from the 24-hour service suspension.
	renewed := a.Clone()
	renewed.Metadata["access_token"] = "rotated"
	renewed.Metadata["expired"] = time.Now().Add(26 * time.Hour).Format(time.RFC3339)
	a, err := manager.UpdateRefreshedAuth(t.Context(), a, renewed)
	if err != nil {
		t.Fatal(err)
	}
	if refused.Load() != 1 || completed.Load() != 3 || coreauth.IsAuthAvailableForModel(a, "studio-private", time.Now().Add(23*time.Hour)) || !coreauth.IsAuthAvailableForModel(a, "studio-private", time.Now().Add(25*time.Hour)) {
		t.Fatalf("failed to isolate suspension: refused=%d served=%d retry=%v", refused.Load(), completed.Load(), a.NextRetryAfter)
	}
}
