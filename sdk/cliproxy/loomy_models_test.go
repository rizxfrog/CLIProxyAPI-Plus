package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestLoomyCatalogPublicationAndRevocation(t *testing.T) {
	var reply atomic.Value
	reply.Store(`{"data":[
		{"id":"mimo-v2.5","type":"chat","input_modalities":["text"],"max_output_tokens":4096},
		{"id":"loomy-fixture-image","type":"image","output_modalities":["text"],"input_modalities":["text","image"]},
		{"id":"loomy-fixture-video","type":"chat","capabilities":{"output_modalities":[" VIDEO "],"input_modalities":["text","image"]}},
		{"id":"loomy-fixture-vision","type":"image","modalities":{"output":["text"]},"capabilities":{"vision":true,"function_calling":true},"limit":{"context":9000,"output":1024}},
		{"id":"loomy-fixture-excluded","type":"chat"}
	]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, reply.Load().(string))
	}))
	defer server.Close()
	ctx := context.Background()
	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"loomy": {{Name: "loomy-fixture-image", Alias: "draw"}}}}
	cfg.ForceModelPrefix = true
	s := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	a, err := s.coreManager.Register(ctx, &coreauth.Auth{ID: t.Name(), Provider: "loomy", Prefix: "loomy-fixture", Attributes: map[string]string{"base_url": server.URL, "excluded_models": "loomy-fixture-excluded"}, Metadata: map[string]any{"access_token": "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	defer reg.UnregisterClient(a.ID)
	key := loomyCatalogueKey(a)
	defer func() { loomyCatalogueMu.Lock(); delete(loomyCatalogue, key); loomyCatalogueMu.Unlock() }()
	s.executeLoomyCatalogueProbe(ctx, a, key)
	lookup := func(id string) *registry.ModelInfo {
		t.Helper()
		info := reg.GetModelInfo("loomy-fixture/"+id, "loomy")
		if info == nil {
			t.Fatalf("model %q not registered: %+v", id, reg.GetModelsForClient(a.ID))
		}
		return info
	}
	if m := lookup("mimo-v2.5"); m.MaxCompletionTokens != 4096 || !slices.Contains(m.SupportedInputModalities, "image") {
		t.Errorf("flat input lost curated vision: %+v", m)
	}
	if m := lookup("draw"); m.Type != registry.OpenAIImageModelType || !slices.Equal(m.SupportedOutputModalities, []string{"image"}) {
		t.Errorf("wrong image alias: %+v", m)
	}
	if m := lookup("loomy-fixture-video"); !slices.Equal(m.SupportedOutputModalities, []string{"video"}) {
		t.Errorf("wrong video: %+v", m)
	}
	if m := lookup("loomy-fixture-vision"); m.Type != "loomy" || !slices.Contains(m.SupportedInputModalities, "image") || !slices.Contains(m.SupportedParameters, "tools") || m.MaxCompletionTokens != 1024 || m.ContextLength != 9000 {
		t.Errorf("wrong chat capabilities: %+v", m)
	}
	if reg.ClientSupportsModel(a.ID, "loomy-fixture/loomy-fixture-excluded") || reg.ClientSupportsModel(a.ID, "draw") {
		t.Error("lost exclusions or prefix")
	}
	reply.Store(`{"data":{}}`)
	s.executeLoomyCatalogueProbe(ctx, a, key)
	s.completeModelRegistrationForAuth(ctx, a)
	lookup("draw")
	reply.Store(`{"data":[]}`)
	s.executeLoomyCatalogueProbe(ctx, a, key)
	s.completeModelRegistrationForAuth(ctx, a)
	if got := reg.GetModelsForClient(a.ID); len(got) != 0 {
		t.Errorf("revoked routes restored: %+v", got)
	}
}
