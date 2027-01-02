package cliproxy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type magpieRoutePlugin struct {
	dynamicRefreshTestPlugin
	lastAccount, lastModel string
}

func (*magpieRoutePlugin) ExecutionModels() map[string]string {
	return map[string]string{"team/Model": "openai", "renewed": "openai", "static-only": "openai", "disabled": "openai"}
}

func (p *magpieRoutePlugin) ExecutionFormat(id string) (string, bool) {
	format, ok := p.ExecutionModels()[id]
	return format, ok
}

func (p *magpieRoutePlugin) Execute(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	if !coreauth.PluginExecutionCurrent(ctx) {
		return pluginapi.ExecutorResponse{}, errors.New("unbound plugin execution")
	}
	p.lastAccount, p.lastModel = req.AuthID, req.Model
	return pluginapi.ExecutorResponse{Payload: []byte(`{"id":"call","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)}, nil
}

func newMagpieRouteService(t *testing.T) (*Service, *magpieRoutePlugin) {
	t.Helper()
	p := &magpieRoutePlugin{}
	p.provider = "magpie-test-route"
	p.setModels(nil, []pluginapi.ModelInfo{{ID: "team/Model"}, {ID: "unapproved"}})
	host := pluginhost.NewWithCapabilitySource(func(context.Context, *config.Config) []pluginhost.CapabilityCandidate {
		return []pluginhost.CapabilityCandidate{{
			ID: magpieTestInstance, Artifact: "local:routing", SHA256: strings.Repeat("b", 64), Release: func() {},
			Plugin: pluginapi.Plugin{
				Metadata: pluginapi.Metadata{Name: magpieTestInstance, Version: "1.0.0", Author: "test", GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI"},
				Capabilities: pluginapi.Capabilities{
					AuthProvider: p, ModelProvider: p, Executor: p, ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
					ExecutorAuthProviders: []string{p.provider}, ExecutorInputFormats: []string{"openai"}, ExecutorOutputFormats: []string{"openai"},
				},
			},
		}}
	}, nil)
	t.Cleanup(host.ShutdownAll)
	cfg := &config.Config{Plugins: config.PluginsConfig{Enabled: true, Dir: t.TempDir()}}
	host.ApplyConfig(t.Context(), cfg)
	mgr := coreauth.NewManager(magpieCatalogStore{}, nil, nil)
	mgr.SetConfig(cfg)
	return &Service{cfg: cfg, coreManager: mgr, pluginHost: host}, p
}

func (p *magpieRoutePlugin) register(t *testing.T, s *Service, suffix, kind, prefix string) *coreauth.Auth {
	t.Helper()
	id := t.Name() + suffix + ".json"
	data := pluginapi.AuthData{ID: id, Provider: p.provider, Prefix: prefix,
		StorageJSON: []byte(`{"magpie":{"version":1},"magpie_revision":"rev-1"}`),
		Metadata:    map[string]any{"magpie_revision": "rev-1", "magpie_instance": magpieTestInstance, "magpie_refresh": kind == coreauth.AuthKindOAuth, "magpie_execution": true, coreauth.AttributeAuthKind: kind},
	}
	a, err := s.coreManager.Register(t.Context(), s.pluginHost.AuthDataToCoreAuth(data, "", id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(id) })
	return a
}

func (p *magpieRoutePlugin) assertDispatch(t *testing.T, s *Service, route, account, upstream string) {
	t.Helper()
	p.lastAccount, p.lastModel = "", ""
	doc := ojson.NewDocString(`{"messages":[{"role":"user","content":"hi"}]}`)
	if err := doc.Set("model", route); err != nil {
		t.Fatal(err)
	}
	_, err := s.coreManager.Execute(t.Context(), []string{p.provider}, coreexecutor.Request{Model: route, Payload: doc.Bytes()}, coreexecutor.Options{SourceFormat: translator.FormatOpenAI})
	if (err != nil) != (account == "") || p.lastAccount != account || p.lastModel != upstream {
		t.Fatalf("%q dispatched to %q model %q, err=%v; want %q model %q", route, p.lastAccount, p.lastModel, err, account, upstream)
	}
}

func TestMagpieExecutionRoutesFollowAccountRenewalAndRemoval(t *testing.T) {
	s, p := newMagpieRouteService(t)
	ctx := t.Context()
	a := p.register(t, s, "-a", coreauth.AuthKindOAuth, "first")
	b := p.register(t, s, "-b", coreauth.AuthKindAPIKey, "")
	s.syncPluginModelRuntime(ctx)
	old, next := p.provider+"/team/Model", p.provider+"/renewed"
	if got := GlobalModelRegistry().GetModelsForClient(b.ID); len(got) != 1 || got[0].ID != old || got[0].SourceModelID != "team/Model" {
		t.Fatalf("incorrect approved routes: %+v", got)
	}
	if !GlobalModelRegistry().ClientSupportsModel(a.ID, old) {
		t.Fatal("optional prefix hid the shared provider route")
	}
	p.assertDispatch(t, s, "team/Model", "", "")
	p.assertDispatch(t, s, p.provider+"/unapproved", "", "")
	fresh, _ := s.coreManager.GetByID(a.ID)
	updated := fresh.Clone()
	updated.Metadata["magpie_revision"] = "rev-2"
	committed, err := s.coreManager.UpdateRefreshedAuth(ctx, fresh, updated)
	if err != nil {
		t.Fatal(err)
	}
	p.assertDispatch(t, s, "first/"+old, a.ID, "team/Model")
	p.onForAuthRespHook = func(_ context.Context, req pluginapi.AuthModelRequest, resp *pluginapi.ModelResponse) error {
		if req.AuthID == a.ID {
			resp.Models = []pluginapi.ModelInfo{{ID: "renewed"}}
		}
		return nil
	}
	s.completeModelRegistrationForAuth(ctx, committed)
	if GlobalModelRegistry().ClientSupportsModel(a.ID, old) {
		t.Fatal("renewed account retained revoked model")
	}
	p.assertDispatch(t, s, old, b.ID, "team/Model")
	p.assertDispatch(t, s, next, a.ID, "renewed")
	p.onForAuthRespHook = func(_ context.Context, req pluginapi.AuthModelRequest, resp *pluginapi.ModelResponse) error {
		if req.AuthID == a.ID {
			return errors.New("non-authoritative fallback")
		}
		resp.Models = nil
		return nil
	}
	res, err := s.RefreshPluginModels(ctx, magpieTestInstance)
	if err == nil || res.RefreshedAuths != 1 {
		t.Fatalf("failed and empty discovery conflated: %+v, %v", res, err)
	}
	p.assertDispatch(t, s, old, "", "")
	p.assertDispatch(t, s, next, a.ID, "renewed")
	s.applyCoreAuthRemoval(ctx, a.ID)
	p.assertDispatch(t, s, next, "", "")
	replacement := p.register(t, s, "-a", coreauth.AuthKindOAuth, "")
	s.completeModelRegistrationForAuth(ctx, replacement)
	p.assertDispatch(t, s, next, "", "")
}

func TestMagpieExecutionRoutesRejectReplacedOrDisabledGrant(t *testing.T) {
	s, p := newMagpieRouteService(t)
	ctx := t.Context()
	a := p.register(t, s, "-a", coreauth.AuthKindOAuth, "")
	s.syncPluginModelRuntime(ctx)
	route := p.provider + "/team/Model"
	p.assertDispatch(t, s, route, a.ID, "team/Model")
	replace := func(edit func(*coreauth.Auth)) *coreauth.Auth {
		t.Helper()
		current, _ := s.coreManager.GetByID(a.ID)
		edit(current)
		updated, err := s.coreManager.Update(ctx, current)
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	changed := replace(func(auth *coreauth.Auth) { auth.Metadata["magpie_revision"] = "external-replacement" })
	p.assertDispatch(t, s, route, "", "")
	p.onForAuthHook = func(context.Context, pluginapi.AuthModelRequest) error { return errors.New("unavailable") }
	s.completeModelRegistrationForAuth(ctx, changed)
	if GlobalModelRegistry().ClientSupportsModel(a.ID, route) {
		t.Fatal("replaced grant inherited old routes")
	}
	p.onForAuthHook = nil
	s.completeModelRegistrationForAuth(ctx, changed)
	p.assertDispatch(t, s, route, a.ID, "team/Model")
	disabled := replace(func(auth *coreauth.Auth) { auth.Disabled = true })
	s.completeModelRegistrationForAuth(ctx, disabled)
	p.assertDispatch(t, s, route, "", "")
	if GlobalModelRegistry().ClientSupportsModel(a.ID, route) {
		t.Fatal("disabled grant remained listed")
	}
	catalogOnly := replace(func(auth *coreauth.Auth) {
		auth.Disabled = false
		auth.Status = coreauth.StatusActive
		delete(auth.Metadata, "magpie_execution")
	})
	s.completeModelRegistrationForAuth(ctx, catalogOnly)
	if _, ok := s.MagpieAccountModels(a.ID); !ok || len(GlobalModelRegistry().GetModelsForClient(a.ID)) != 0 {
		t.Fatal("catalog-only grant confused with execution approval")
	}
	p.assertDispatch(t, s, route, "", "")
}

func TestMagpieExecutionNeverJoinsNativeAliasPool(t *testing.T) {
	s, p := newMagpieRouteService(t)
	route := p.provider + "/team/Model"
	reg := GlobalModelRegistry()
	reg.RegisterClient(t.Name(), "native", []*ModelInfo{{ID: route}})
	t.Cleanup(func() { reg.UnregisterClient(t.Name()) })
	a := p.register(t, s, "-a", coreauth.AuthKindOAuth, "tenant")
	s.syncPluginModelRuntime(t.Context())
	if reg.ClientSupportsModel(a.ID, route) || !reg.ClientSupportsModel(t.Name(), route) {
		t.Fatal("a conflicting alias joined or displaced the native pool")
	}
	p.assertDispatch(t, s, "tenant/"+route, a.ID, "team/Model")
}

func TestMagpieExecutionRoutesRespectAliasesExclusionsAndLease(t *testing.T) {
	s, p := newMagpieRouteService(t)
	ctx := t.Context()
	p.setModels([]pluginapi.ModelInfo{{ID: "static-only"}}, []pluginapi.ModelInfo{{ID: "team/Model"}, {ID: "renewed"}, {ID: "disabled"}, {ID: "unapproved"}})
	s.cfg.ForceModelPrefix = true
	s.cfg.ProviderModels = map[string]config.ProviderModels{p.provider: {Disabled: []string{"disabled"}, Custom: []config.ProviderModel{{ID: "static-only"}}}}
	s.cfg.OAuthExcludedModels = map[string][]string{p.provider: {"renew*"}}
	s.cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{p.provider: {{Name: "team/Model", Alias: "friendly"}, {Name: "unapproved", Alias: "leak"}}}
	s.coreManager.SetOAuthModelAlias(s.cfg.OAuthModelAlias)
	a := p.register(t, s, "-a", coreauth.AuthKindOAuth, "tenant")
	s.syncPluginModelRuntime(ctx)
	route := "tenant/" + p.provider + "/friendly"
	if models := GlobalModelRegistry().GetModelsForClient(a.ID); len(models) != 1 || models[0].ID != route {
		t.Fatalf("unexpected alias publication: %+v", models)
	}
	if models, ok := s.MagpieAccountModels(a.ID); !ok || len(models) != 4 || models[0].ID != "team/Model" {
		t.Fatal("routing mutated provider-native discovery")
	}
	p.assertDispatch(t, s, route, a.ID, "team/Model")
	p.assertDispatch(t, s, p.provider+"/friendly", "", "")
	p.assertDispatch(t, s, p.provider+"/static-only", "", "")
	current, _ := s.coreManager.GetByID(a.ID)
	current.Prefix = "other"
	current.Attributes["excluded_models"] = "friendly"
	changed, err := s.coreManager.Update(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	s.completeModelRegistrationForAuth(ctx, changed)
	if p.authCalls.Load() != 1 {
		t.Fatal("a routing-only update repeated discovery")
	}
	p.assertDispatch(t, s, route, "", "")
	other := "other/" + p.provider + "/renewed"
	p.assertDispatch(t, s, other, a.ID, "renewed")
	p.onForAuthHook = func(context.Context, pluginapi.AuthModelRequest) error { return errors.New("lookup unavailable") }
	s.pluginHost.ApplyConfig(ctx, s.cfg)
	s.syncPluginModelRuntime(ctx)
	if len(GlobalModelRegistry().GetModelsForClient(a.ID)) != 0 {
		t.Fatal("replacement inherited old lease's entitlement")
	}
	p.assertDispatch(t, s, other, "", "")
	p.onForAuthHook = nil
	if _, err := s.RefreshPluginModels(ctx, magpieTestInstance); err != nil {
		t.Fatal(err)
	}
	p.assertDispatch(t, s, other, a.ID, "renewed")
	if !s.pluginHost.UnloadPlugin(magpieTestInstance) {
		t.Fatal("failed to revoke source")
	}
	s.syncPluginModelRuntime(ctx)
	if _, ok := s.coreManager.Executor(p.provider); ok || len(GlobalModelRegistry().GetModelsForClient(a.ID)) != 0 {
		t.Fatal("revocation retained executor or account routes")
	}
	p.assertDispatch(t, s, other, "", "")
}
