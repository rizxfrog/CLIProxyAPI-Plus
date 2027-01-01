package pluginhost

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func catalogCandidate(id string, catalog *mutableStaticCatalog, release func()) CapabilityCandidate {
	return CapabilityCandidate{
		ID:       id,
		Artifact: "local:catalog",
		SHA256:   fmt.Sprintf("%x", sha256.Sum256([]byte("catalog"))),
		Priority: 100,
		Plugin: pluginapi.Plugin{
			Metadata: pluginapi.Metadata{Name: id, Version: "1.0.0", Author: "test", GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI"},
			Capabilities: pluginapi.Capabilities{
				ModelRegistrar: catalog,
				Executor:       &fakeExecutor{identifier: id},
			},
		},
		Release: release,
	}
}

func TestCapabilitySourceNativeCoexistenceAndRefresh(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Plugins: config.PluginsConfig{Enabled: true, Dir: makePluginDir(t, "alpha"), Configs: enabledPluginConfigs("alpha")}}
	loader := newTestSymbolLoader()
	native := catalogCandidate("alpha", &mutableStaticCatalog{}, nil).Plugin
	native.Capabilities = pluginapi.Capabilities{RequestInterceptor: requestInterceptorFunc(func(context.Context, pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
		return pluginapi.RequestInterceptResponse{}, nil
	})}
	loader.lookups["alpha"] = newTestSymbolLookup(&testPlugin{registerResult: native, reconfigureResult: native})
	catalog := &mutableStaticCatalog{}
	catalog.set("beta", "before")
	var released, conflicts int
	retain := false
	h := NewWithCapabilitySource(func(context.Context, *config.Config) []CapabilityCandidate {
		if retain {
			return []CapabilityCandidate{{ID: "beta"}}
		}
		return []CapabilityCandidate{
			catalogCandidate("alpha", catalog, func() { conflicts++ }),
			catalogCandidate("beta", catalog, func() { released++ }),
		}
	}, nil)
	h.loader = loader
	t.Cleanup(h.ShutdownAll)
	h.ApplyConfig(ctx, cfg)
	if ids := h.EnabledPluginIDs(); !slices.Equal(ids, []string{"beta", "alpha"}) || conflicts != 1 || !h.PluginLoaded("beta") {
		t.Fatalf("merged IDs %v, rejected leases %d", ids, conflicts)
	}
	old := h.activeRecords()[0]
	if old.source == nil || old.source.generation == 0 || h.activeRecords()[1].loaded == nil {
		t.Fatal("expected a source lease and a native registration")
	}
	retain = true
	h.ApplyConfig(ctx, cfg)
	if !h.recordCurrent(old) || released != 0 {
		t.Fatal("approved previous generation lost on failed preparation")
	}
	retain = false
	h.ApplyConfig(ctx, cfg)
	if h.recordCurrent(old) || released != 1 || conflicts != 2 {
		t.Fatalf("reload did not retire only the old lease: released=%d conflicts=%d", released, conflicts)
	}
	h.fusePluginForGeneration("beta", old.source.generation, "Executor.Execute", "late panic")
	if h.IsPluginFused("beta") || released != 1 {
		t.Fatal("retired call fused the replacement lease")
	}
	info := h.RegisteredPlugins()[0]
	if info.RuntimeGeneration <= old.source.generation || info.ArtifactSHA256 != old.source.digest {
		t.Fatalf("invalid runtime metadata: %+v", info)
	}
	registry, manager := newFakeModelRegistry(), newFakeExecutorManager()
	h.RegisterModels(ctx, registry)
	h.RegisterExecutors(manager, registry)
	catalog.set("beta", "after")
	if _, err := h.RefreshPluginStaticModels(ctx, "beta", manager, registry, nil); err != nil {
		t.Fatal(err)
	}
	if providers := registry.GetModelProviders("after"); !slices.Equal(providers, []string{"beta"}) || len(registry.GetModelProviders("before")) != 0 {
		t.Fatalf("unexpected refreshed catalog: %v", providers)
	}
	if !h.UnloadPlugin("beta") || released != 2 || h.PluginBusy("beta") || !slices.Equal(h.EnabledPluginIDs(), []string{"alpha"}) {
		t.Fatal("targeted unload did not preserve native plugin")
	}
	if _, err := h.RefreshPluginStaticModels(ctx, "beta", manager, registry, nil); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("refresh after unload: %v", err)
	}
}

func TestCapabilitySourceRevocationAndShutdown(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Plugins: config.PluginsConfig{Enabled: true, Dir: t.TempDir()}}
	badDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(badDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var released int
	var h *Host
	h = NewWithCapabilitySource(func(context.Context, *config.Config) []CapabilityCandidate {
		return []CapabilityCandidate{catalogCandidate("beta", &mutableStaticCatalog{}, func() {
			h.PluginStatus("beta") // release must run outside Host.mu
			released++
		})}
	}, nil)
	t.Cleanup(h.ShutdownAll)
	h.ApplyConfig(ctx, cfg)
	cfg.Plugins.Dir = badDir
	cfg.Plugins.Configs = map[string]config.PluginInstanceConfig{"beta": {}}
	h.ApplyConfig(ctx, cfg)
	if registered, _ := h.PluginStatus("beta"); registered || released != 2 {
		t.Fatalf("scan failure skipped revocation: registered=%v released=%d", registered, released)
	}
	cfg.Plugins.Dir = t.TempDir()
	cfg.Plugins.Configs = nil
	h.ApplyConfig(ctx, cfg)
	h.fusePlugin("beta", "test", "panic")
	if !h.IsPluginFused("beta") || released != 3 {
		t.Fatal("fuse did not revoke the current lease")
	}
	cfg.Plugins.Enabled = false
	h.ApplyConfig(ctx, cfg)
	if h.PluginLoaded("beta") || released != 3 {
		t.Fatal("disable leaked or double released a fused lease")
	}
	cfg.Plugins.Enabled = true
	h.ApplyConfig(ctx, cfg)
	h.ShutdownAllContext(ctx)
	h.ShutdownAllContext(ctx)
	if released != 4 || h.PluginBusy("beta") {
		t.Fatalf("shutdown left active state or released twice: %d", released)
	}
}
