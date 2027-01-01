package pluginhost

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestStaticPluginRefreshPreservesProviderOverlay(t *testing.T) {
	catalog := &mutableStaticCatalog{}
	catalog.set("sample", "old")
	host := newHostWithRecords(capabilityRecord{
		id: "plugin", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			ModelRegistrar: catalog, Executor: &fakeExecutor{identifier: "sample"},
		}},
	})
	host.runtimeConfig = &config.Config{ProviderModels: map[string]config.ProviderModels{
		"sample": {Disabled: []string{"hidden"}, Custom: []config.ProviderModel{{ID: "custom"}}},
	}}
	manager, target := newFakeExecutorManager(), newFakeModelRegistry()
	host.RegisterModels(t.Context(), target)
	host.RegisterExecutors(manager, target)
	for _, ids := range [][]string{{"old", "hidden"}, {"next", "hidden"}, {"next"}} {
		catalog.set("sample", ids...)
		if _, err := host.RefreshPluginStaticModels(t.Context(), "plugin", manager, target, nil); err != nil {
			t.Fatal(err)
		}
		if providers := target.GetModelProviders("hidden"); len(providers) != 0 {
			t.Fatalf("disabled model was published after refresh %v: %v", ids, providers)
		}
		for _, id := range []string{ids[0], "custom"} {
			if providers := target.GetModelProviders(id); len(providers) != 1 || providers[0] != "sample" {
				t.Fatalf("model %s lost after refresh %v: %v", id, ids, providers)
			}
		}
	}
}

func TestProviderModelsSyntheticPluginRegistrations(t *testing.T) {
	host := New()
	host.runtimeConfig = &config.Config{ProviderModels: map[string]config.ProviderModels{"plugin-provider": {Disabled: []string{"old"}, Custom: []config.ProviderModel{{ID: "new"}}}}}
	target := newFakeModelRegistry()
	registration := modelClientRegistration{clientID: "plugin:sample", provider: "plugin-provider", models: []*registry.ModelInfo{{ID: "old"}}}
	for i := 0; i < 2; i++ {
		host.registerProviderModelClient(target, registration)
		models := target.clients[registration.clientID].models
		if len(models) != 1 || models[0].ID != "new" {
			t.Fatalf("plugin refresh bypassed overlay: %#v", models)
		}
	}
	host.runtimeConfig = &config.Config{}
	host.registerProviderModelClient(target, registration)
	if target.clients[registration.clientID].models[0].ID != "old" {
		t.Fatal("reset failed")
	}
	host.runtimeConfig = &config.Config{ProviderModels: map[string]config.ProviderModels{"plugin-provider": {Disabled: []string{"old"}}}}
	host.registerProviderModelClient(target, registration)
	if _, ok := target.clients[registration.clientID]; ok {
		t.Fatal("empty provider remained registered")
	}
}
