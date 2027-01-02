package magpie

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

func localPackage(t *testing.T, root, id, group string) approval {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf(`export default async (input, options) => ({
  auth: {provider: %q},
  config(cfg) {
    if (process.env.CPA_PRIVATE || options.secret || options.model !== 'static') throw Error('invalid projection')
    cfg.provider[%q] = {models:{[options.model]:{}}}
  }
})`, id, id)
	for name, content := range map[string]string{"package.json": `{"version":"1.0.0","main":"index.mjs"}`, "index.mjs": source} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return approval{Package: id, Version: "1.0.0", SHA256: packageDigest(t, dir), Group: group, Providers: map[string]string{id: "magpie-" + id}, Options: map[string]any{"model": "static"}}
}

func runtimeFixture(t *testing.T, p *policy) (*bridge, *config.Config) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "policy.yml")
	writePolicy(t, file, p)
	c := &config.Config{}
	c.Plugins.Enabled = true
	c.Plugins.Dir = t.TempDir()
	c.Plugins.Runtimes.Bun.Enabled = true
	c.Plugins.Configs = map[string]config.PluginInstanceConfig{}
	for id, a := range p.Instances {
		data, err := yaml.Marshal(map[string]any{"enabled": true, "runtime": "bun", "version": a.Version, "trust-group": a.Group, "package": a.Package, "providers": a.Providers, "options": a.Options, "secret": "host-only"})
		if err != nil {
			t.Fatal(err)
		}
		var item config.PluginInstanceConfig
		if err := yaml.Unmarshal(data, &item); err != nil {
			t.Fatal(err)
		}
		c.Plugins.Configs[id] = item
	}
	return &bridge{deployment: deployment{mode: modeStrict, policyFile: file}}, c
}

func writePolicy(t *testing.T, file string, p *policy) {
	t.Helper()
	data, err := yaml.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func findGroup(t *testing.T, b *bridge, name string) *group {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for g := range b.groups {
		if g.plan.name == name && len(g.leases) > 0 && !g.failed {
			return g
		}
	}
	t.Fatalf("no group %s", name)
	return nil
}

func TestBridgeGroupLifecycle(t *testing.T) {
	t.Setenv("CPA_PRIVATE", "never-export")
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir(), Instances: map[string]approval{}}
	for id, group := range map[string]string{"one": "shared", "two": "shared", "three": "isolated"} {
		p.Instances[id] = localPackage(t, p.PackageRoot, id, group)
	}
	b, c := runtimeFixture(t, p)
	h := pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
	defer h.ShutdownAll()
	ctx := t.Context()
	mgr := auth.NewManager(nil, nil, nil)
	reg := registry.GetGlobalRegistry()
	h.ApplyConfig(ctx, c)
	h.RegisterModels(ctx, reg)
	h.RegisterExecutors(mgr, reg)
	if ids := h.EnabledPluginIDs(); !slices.Equal(ids, []string{"one", "three", "two"}) {
		t.Fatalf("unexpected registrations %v", ids)
	}
	for id := range p.Instances {
		provider := "magpie-" + id
		if models := h.ModelsForProvider(provider); len(models) != 1 || models[0].ID != "static" {
			t.Fatalf("missing %s static catalog", provider)
		}
		if _, ok := mgr.Executor(provider); ok {
			t.Fatal("catalog registered a routable executor")
		}
	}
	shared, isolated := findGroup(t, b, "shared"), findGroup(t, b, "isolated")
	b.mu.Lock()
	partitioned := len(shared.leases) == 2 && shared.proc != isolated.proc
	b.mu.Unlock()
	if !partitioned {
		t.Fatal("wrong trust group partition")
	}
	first := h.RegisteredPlugins()[0].RuntimeGeneration
	h.ApplyConfig(ctx, c.CloneForRuntime())
	if h.RegisteredPlugins()[0].RuntimeGeneration != first || findGroup(t, b, "shared") != shared {
		t.Fatal("unchanged apply restarted the worker")
	}
	// Failed addition retains an existing group only while all its grants hold.
	bad := localPackage(t, p.PackageRoot, "four", "shared")
	bad.SHA256 = strings.Repeat("0", 64)
	p.Instances["four"] = bad
	writePolicy(t, b.policyFile, p)
	_, withBad := runtimeFixture(t, p)
	h.ApplyConfig(ctx, withBad)
	if h.PluginLoaded("four") || !h.PluginLoaded("one") || findGroup(t, b, "shared") != shared {
		t.Fatal("failed staging lost prior authorized generation")
	}
	old := shared.leases["one"]
	delete(c.Plugins.Configs, "two")
	h.ApplyConfig(ctx, c)
	if h.PluginLoaded("two") || findGroup(t, b, "shared") == shared || findGroup(t, b, "isolated") != isolated {
		t.Fatal("revocation did not replace just the affected group")
	}
	if _, err := old.RegisterModels(ctx, pluginapi.ModelRegistrationRequest{}); !errors.Is(err, errProcessUnavailable) {
		t.Fatal("old lease still usable")
	}
	<-shared.cleaned
	if _, err := os.Stat(shared.work); !os.IsNotExist(err) {
		t.Fatal("retired snapshot leaked")
	}
	next := findGroup(t, b, "shared")
	c.Home.Enabled = true
	h.ApplyConfig(ctx, c)
	<-isolated.cleaned
	<-next.cleaned
	if len(h.EnabledPluginIDs()) != 0 || len(b.groups) != 0 {
		t.Fatal("Home mode retained Bun runtimes")
	}
}

func TestBridgeCrashRecovery(t *testing.T) {
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir()}
	p.Instances = map[string]approval{"one": localPackage(t, p.PackageRoot, "one", "reviewed")}
	b, c := runtimeFixture(t, p)
	h := pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
	defer h.ShutdownAll()
	h.ApplyConfig(t.Context(), c)
	g := findGroup(t, b, "reviewed")
	l := g.leases["one"]
	for attempt := range 4 {
		b.mu.Lock()
		old, changed := g.proc, g.changed
		b.mu.Unlock()
		if err := old.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			case <-changed:
			}
			b.mu.Lock()
			current, failed := g.proc, g.failed
			changed = g.changed
			b.mu.Unlock()
			if failed {
				if attempt != 3 {
					t.Fatal("early restart fuse")
				}
				if status := l.SourceStatus(); status.Ready || status.Reason != "failed" || status.Metrics["restarts"] != 3 {
					t.Fatalf("failed worker status: %+v", status)
				}
				break
			}
			if current != nil && current != old {
				if attempt == 3 {
					t.Fatal("unbounded restart loop")
				}
				result, err := l.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
				if err != nil || len(result.Models) != 1 || result.Models[0].ID != "static" {
					t.Fatalf("recovered catalog: %v", err)
				}
				if status := l.SourceStatus(); !status.Ready || status.Version == "" || status.Metrics["restarts"] != uint64(attempt+1) || status.Metrics["frames"] == 0 {
					t.Fatalf("recovered worker status: %+v", status)
				}
				break
			}
		}
	}
	if _, err := l.RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{}); !errors.Is(err, errProcessUnavailable) {
		t.Fatal("fused worker accepted a call")
	}
	h.ApplyConfig(t.Context(), c)
	if findGroup(t, b, "reviewed") == g {
		t.Fatal("explicit retry did not replace failed generation")
	}
	h.ShutdownAllContext(context.Background())
	if len(b.groups) != 0 {
		t.Fatal("groups leaked after shutdown")
	}
}

func TestBridgeRejectsConfigEscalation(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &policy{Executable: exe, PackageRoot: t.TempDir()}
	p.Instances = map[string]approval{"one": localPackage(t, p.PackageRoot, "one", "g")}
	b, c := runtimeFixture(t, p)
	for _, change := range []func(*config.Config){
		func(cfg *config.Config) { cfg.Plugins.Runtimes.Bun.Executable = "/other" },
		func(cfg *config.Config) { cfg.Plugins.Runtimes.Bun.PackageRoot = "/other" },
		func(cfg *config.Config) { cfg.Plugins.Runtimes.Bun.Network = "direct" },
		func(cfg *config.Config) { cfg.Plugins.Runtimes.Bun.Isolation = "global" },
	} {
		cfg := c.CloneForRuntime()
		change(cfg)
		if plans, err := b.plans(cfg.Plugins, nil); err == nil || len(plans) != 0 {
			t.Fatal("accepted config outside deployment authority")
		}
	}
	for _, field := range []string{"package", "version", "trust-group", "providers", "options"} {
		cfg := c.CloneForRuntime()
		item := cfg.Plugins.Configs["one"]
		for i := 0; i < len(item.Raw.Content); i += 2 {
			if item.Raw.Content[i].Value == field {
				item.Raw.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Value: "changed"}
			}
		}
		if plans, _ := b.plans(cfg.Plugins, nil); len(plans) != 0 {
			t.Errorf("accepted changed %s", field)
		}
	}
}

func TestBridgePolicyAndScanFailure(t *testing.T) {
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir()}
	a := localPackage(t, p.PackageRoot, "one", "g")
	p.Instances = map[string]approval{"one": a}
	b, c := runtimeFixture(t, p)
	h := pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
	defer h.ShutdownAll()
	h.ApplyConfig(t.Context(), c)
	g := findGroup(t, b, "g")
	// A failed native scan cannot keep a superseded grant active. Conversely
	// an unchanged, still approved runtime does not depend on this scan.
	c.Plugins.Dir = b.policyFile
	h.ApplyConfig(t.Context(), c)
	if !h.PluginRegistered("one") {
		t.Fatal("lost retained generation")
	}
	a.Group = "moved"
	p.Instances["one"] = a
	writePolicy(t, b.policyFile, p)
	_, changed := runtimeFixture(t, p)
	changed.Plugins.Dir = b.policyFile
	h.ApplyConfig(t.Context(), changed)
	if h.PluginLoaded("one") {
		t.Fatal("retained previous group after revocation")
	}
	<-g.cleaned
}

func TestBridgeRevocationBeforeRestart(t *testing.T) {
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir()}
	p.Instances = map[string]approval{"one": localPackage(t, p.PackageRoot, "one", "g")}
	b, c := runtimeFixture(t, p)
	h := pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
	defer h.ShutdownAll()
	h.ApplyConfig(t.Context(), c)
	g := findGroup(t, b, "g")
	if err := os.Remove(b.policyFile); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	worker := g.proc
	b.mu.Unlock()
	if err := worker.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-g.cleaned
	if !g.failed || g.proc != nil {
		t.Fatal("restarted without a deployment grant")
	}
}

func TestBridgeOriginalMultiProvider(t *testing.T) {
	root := packagePath(t, "")
	dir := filepath.Join(root, "minimax")
	a := approval{Package: "minimax", Version: "0.2.30", Group: "reviewed", SHA256: packageDigest(t, dir), Providers: map[string]string{"minimax-code": "magpie-cn", "minimax-code-global": "magpie-global"}}
	p := &policy{Executable: processBun(t), PackageRoot: root, Instances: map[string]approval{"js-mm": a}}
	b, c := runtimeFixture(t, p)
	h := pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
	defer h.ShutdownAll()
	h.ApplyConfig(t.Context(), c)
	if got := h.EnabledPluginIDs(); !slices.Equal(got, []string{"js-mm.minimax-code", "js-mm.minimax-code-global"}) {
		t.Fatalf("provider registrations: %v", got)
	}
	g := findGroup(t, b, "reviewed")
	if !h.UnloadPlugin("js-mm.minimax-code") || len(g.leases) != 1 {
		t.Fatal("unload crossed sibling boundary")
	}
	result, err := g.leases["js-mm.minimax-code-global"].RegisterModels(t.Context(), pluginapi.ModelRegistrationRequest{})
	if err != nil || result.Provider != "magpie-global" {
		t.Fatalf("sibling lost mapping: %v", err)
	}
	h.ShutdownAll()
	if _, err := os.Stat(g.work); !os.IsNotExist(err) {
		t.Fatal("snapshot not removed")
	}
}
