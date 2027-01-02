package cliproxy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const magpieTestInstance = "js-catalog.child"

func newMagpieCatalogService(t *testing.T) (*Service, *dynamicRefreshTestPlugin) {
	t.Helper()
	plugin := &dynamicRefreshTestPlugin{provider: "magpie-test-catalog"}
	plugin.setModels([]pluginapi.ModelInfo{{ID: "static-model"}}, []pluginapi.ModelInfo{{ID: "account-model"}})
	host := pluginhost.NewWithCapabilitySource(func(context.Context, *config.Config) []pluginhost.CapabilityCandidate {
		return []pluginhost.CapabilityCandidate{{
			ID: magpieTestInstance, Artifact: "local:account-catalog", SHA256: strings.Repeat("a", 64), Release: func() {},
			Plugin: pluginapi.Plugin{
				Metadata:     pluginapi.Metadata{Name: magpieTestInstance, Version: "1.0.0", Author: "test", GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI"},
				Capabilities: pluginapi.Capabilities{ModelProvider: plugin, AuthProvider: plugin},
			},
		}}
	}, nil)
	t.Cleanup(host.ShutdownAll)
	cfg := &config.Config{Plugins: config.PluginsConfig{Enabled: true, Dir: t.TempDir()}}
	host.ApplyConfig(t.Context(), cfg)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	return &Service{cfg: cfg, coreManager: manager, pluginHost: host}, plugin
}

func registerMagpieCatalogAccount(t *testing.T, s *Service, id, provider, instance string) *coreauth.Auth {
	t.Helper()
	data := pluginapi.AuthData{
		ID: id, Provider: provider, StorageJSON: []byte(`{"magpie":{"version":1},"magpie_revision":"rev-1"}`),
		Attributes: map[string]string{"base_url": "https://invalid.example"},
		Metadata:   map[string]any{"magpie_revision": "rev-1", "magpie_instance": instance, "magpie_refresh": true},
	}
	a, err := s.coreManager.Register(t.Context(), s.pluginHost.AuthDataToCoreAuth(data, "", id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(id) })
	return a
}

func TestMagpieCatalogRefreshPreservesOnlyAuthoritativeAccountResults(t *testing.T) {
	s, p := newMagpieCatalogService(t)
	ctx := t.Context()
	a := registerMagpieCatalogAccount(t, s, t.Name()+"-a", p.provider, magpieTestInstance)
	b := registerMagpieCatalogAccount(t, s, t.Name()+"-b", p.provider, magpieTestInstance)
	wrongOwner := registerMagpieCatalogAccount(t, s, t.Name()+"-owner", p.provider, "other-source")
	wrongProvider := registerMagpieCatalogAccount(t, s, t.Name()+"-provider", "magpie-other", magpieTestInstance)
	s.syncPluginModelRuntime(ctx)
	if static := s.pluginHost.ModelsForProvider(p.provider); len(static) != 1 || static[0].ID != "static-model" {
		t.Fatalf("static catalog lost: %v", static)
	}
	models, ok := s.MagpieAccountModels(a.ID)
	if !ok || len(models) != 1 || models[0].ID != "account-model" || p.authCalls.Load() != 2 {
		t.Fatalf("unexpected per-account discovery: %v, calls=%d", models, p.authCalls.Load())
	}
	models[0].ID = "mutated-by-consumer"
	for _, id := range []string{wrongOwner.ID, wrongProvider.ID} {
		if _, found := s.MagpieAccountModels(id); found {
			t.Fatal("account was disclosed to the wrong provider or instance")
		}
	}
	p.onForAuthRespHook = func(_ context.Context, req pluginapi.AuthModelRequest, resp *pluginapi.ModelResponse) error {
		if req.AuthID == a.ID {
			return errors.New("non-authoritative fallback")
		}
		resp.Models = nil
		return nil
	}
	res, err := s.RefreshPluginModels(ctx, magpieTestInstance)
	if err == nil || res.RefreshedAuths != 1 || res.RegisteredModels != 0 || p.authCalls.Load() != 4 {
		t.Fatalf("expected one successful non-routing refresh: %+v, %v, calls=%d", res, err, p.authCalls.Load())
	}
	if models, ok = s.MagpieAccountModels(a.ID); !ok || len(models) != 1 || models[0].ID != "account-model" {
		t.Fatalf("failed discovery discarded or exposed the last good snapshot: %v", models)
	}
	if models, ok = s.MagpieAccountModels(b.ID); !ok || len(models) != 0 {
		t.Fatalf("authoritative empty did not clear account B: %v, %v", models, ok)
	}
	if _, found := s.coreManager.Executor(p.provider); found || len(GlobalModelRegistry().GetModelsForClient(a.ID)) != 0 || len(GlobalModelRegistry().GetModelsForClient(b.ID)) != 0 {
		t.Fatal("account discovery advertised inference routes")
	}
	if !s.pluginHost.UnloadPlugin(magpieTestInstance) {
		t.Fatal("catalog source was not unloaded")
	}
	a.Attributes["compat_name"] = p.provider
	s.ensureExecutorsForAuthWithMode(a, true)
	if _, found := s.coreManager.Executor(p.provider); found {
		t.Fatal("revoked account fell through to compatibility execution")
	}
	if _, found := s.MagpieAccountModels(a.ID); found {
		t.Fatal("unloaded source retained a visible account catalog")
	}
}

func TestMagpieCatalogWithoutParserDoesNotInheritCompatibilityRoutes(t *testing.T) {
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	a, err := s.coreManager.Register(t.Context(), &coreauth.Auth{
		ID: t.Name(), Provider: "magpie-detached", Status: coreauth.StatusActive,
		Metadata:   map[string]any{"magpie": map[string]any{"version": 1}},
		Attributes: map[string]string{"compat_name": "magpie-detached", "base_url": "https://invalid.example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := GlobalModelRegistry()
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	reg.RegisterClient(a.ID, a.Provider, []*ModelInfo{{ID: "orphaned-route"}})
	s.ensureExecutorsForAuth(a)
	s.completeModelRegistrationForAuth(t.Context(), a)
	if _, found := s.coreManager.Executor(a.Provider); found || reg.ClientSupportsModel(a.ID, "orphaned-route") {
		t.Fatal("detached plugin credential became a compatibility account")
	}
}

func TestMagpieCatalogRejectsStaleRevisionAndSourceGeneration(t *testing.T) {
	s, p := newMagpieCatalogService(t)
	ctx := t.Context()
	a := registerMagpieCatalogAccount(t, s, t.Name(), p.provider, magpieTestInstance)
	p.onForAuthHook = func(context.Context, pluginapi.AuthModelRequest) error {
		updated := a.Clone()
		updated.Metadata["magpie_revision"] = "rev-2"
		_, err := s.coreManager.Update(ctx, updated)
		return err
	}
	if s.registerModelsForAuth(ctx, a) {
		t.Fatal("a stale revision passed the publication fence")
	}
	if _, ok := s.MagpieAccountModels(a.ID); ok {
		t.Fatal("credential rotation adopted a stale catalog")
	}
	p.onForAuthHook = func(context.Context, pluginapi.AuthModelRequest) error {
		s.pluginHost.ApplyConfig(ctx, s.cfg)
		return nil
	}
	current, _ := s.coreManager.GetByID(a.ID)
	s.registerModelsForAuth(ctx, current)
	if _, ok := s.MagpieAccountModels(a.ID); ok {
		t.Fatal("same-ID replacement inherited a retired lease's result")
	}
	p.onForAuthHook = nil
	s.completeModelRegistrationForAuth(ctx, current)
	if _, ok := s.MagpieAccountModels(a.ID); !ok {
		t.Fatal("replacement could not publish a fresh catalog")
	}
	s.applyCoreAuthRemoval(ctx, a.ID)
	registerMagpieCatalogAccount(t, s, a.ID, p.provider, magpieTestInstance)
	if _, ok := s.MagpieAccountModels(a.ID); ok {
		t.Fatal("re-registration inherited a removed account's catalog")
	}
}

func TestMagpieCatalogNeverDelegatesToNativeOwner(t *testing.T) {
	s, p := newMagpieCatalogService(t)
	a := registerMagpieCatalogAccount(t, s, t.Name(), p.provider, magpieTestInstance)
	ctx := t.Context()
	s.completeModelRegistrationForAuth(ctx, a)
	native := &dynamicRefreshTestPlugin{provider: p.provider}
	s.pluginHost.RegisterPluginWithPriorityForTest("native-shadow", 100, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{AuthProvider: native, ModelProvider: native},
	})
	if _, ok := s.MagpieAccountModels(a.ID); ok {
		t.Fatal("catalog remained visible after ownership changed")
	}
	if result := s.pluginHost.ModelsForAuth(ctx, a); result.Handled || native.authCalls.Load() != 0 {
		t.Fatal("higher-priority native plugin received external storage")
	}
	if result, err := s.RefreshPluginModels(ctx, magpieTestInstance); err != nil || result.RefreshedAuths != 0 || p.authCalls.Load() != 1 {
		t.Fatalf("shadowed source ignored model ownership: %+v, %v", result, err)
	}
}

type magpieCatalogStore struct{ saved *coreauth.Auth }

func (s *magpieCatalogStore) List(context.Context) ([]*coreauth.Auth, error) {
	if s.saved == nil {
		return nil, nil
	}
	return []*coreauth.Auth{s.saved.Clone()}, nil
}

func (s *magpieCatalogStore) Save(_ context.Context, a *coreauth.Auth) (string, error) {
	s.saved = a.Clone()
	return a.ID, nil
}

func (s *magpieCatalogStore) Delete(_ context.Context, id string) error {
	if s.saved != nil && s.saved.ID == id {
		s.saved = nil
	}
	return nil
}

func TestMagpieCatalogObservesCommittedRenewal(t *testing.T) {
	s, p := newMagpieCatalogService(t)
	store := &magpieCatalogStore{}
	s.coreManager = coreauth.NewManager(store, nil, nil)
	s.coreManager.SetConfig(s.cfg)
	synctest.Test(t, func(t *testing.T) {
		stop := s.startMagpieCatalogRefresh(t.Context())
		defer stop()
		a := registerMagpieCatalogAccount(t, s, "magpie-catalog-renewal.json", p.provider, magpieTestInstance)
		synctest.Wait()
		s.completeModelRegistrationForAuth(t.Context(), a)
		if models, ok := s.MagpieAccountModels(a.ID); !ok || len(models) != 1 || p.authCalls.Load() != 1 {
			t.Fatalf("registration and watcher did not share discovery: %v, %d calls", models, p.authCalls.Load())
		}
		p.setModels(nil, []pluginapi.ModelInfo{{ID: "renewed"}})
		fresh := a.Clone()
		fresh.Metadata["magpie_revision"] = "rev-2"
		if _, err := s.coreManager.UpdateRefreshedAuth(t.Context(), a, fresh); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if store.saved == nil || store.saved.Metadata["magpie_revision"] != "rev-2" {
			t.Fatal("renewal did not commit")
		}
		if models, ok := s.MagpieAccountModels(a.ID); !ok || len(models) != 1 || models[0].ID != "renewed" || p.authCalls.Load() != 2 {
			t.Fatalf("committed renewal not reflected: %v, %d calls", models, p.authCalls.Load())
		}
	})
}
