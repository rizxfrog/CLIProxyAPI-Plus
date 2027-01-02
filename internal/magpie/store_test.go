//go:build !cpa_no_bun

package magpie

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const storeDemo = `export default () => ({auth:{provider:'proof',methods:[{type:'api',label:'Demo'}]},config(c){c.provider.proof={models:{local:{}}}}})`

type storeFixture struct {
	*PluginStore
	target StoreTarget
	policy *policy
	cfg    *config.Config
	dir    string
}

func newStoreFixture(t *testing.T) *storeFixture {
	t.Helper()
	dir := t.TempDir()
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir(), Store: &storePolicy{Root: t.TempDir(), Sources: []store.Source{{ID: "offline", Type: "local", Path: dir, Package: "@demo/proof", Providers: []string{"proof"}}}, Grants: []StoreGrant{{Instance: "js-proof", Source: "offline", Package: "@demo/proof", Providers: map[string]string{"proof": "magpie-proof"}, Accounts: true}}}}
	if err := os.Chmod(p.Store.Root, 0700); err != nil {
		t.Fatal(err)
	}
	b, cfg := runtimeFixture(t, p)
	t.Setenv(policyEnv, b.policyFile)
	f := &storeFixture{PluginStore: NewPluginStore(), policy: p, cfg: cfg, dir: dir}
	f.target = StoreTarget{Host: NewHost(), Config: func() config.PluginsConfig { return cfg.Plugins }, Configure: func(id string, install bool) error {
		if install {
			var item config.PluginInstanceConfig
			if err := yaml.Unmarshal([]byte("runtime: bun\nmagpie-store: true\nenabled: false\n"), &item); err != nil {
				return err
			}
			cfg.Plugins.Configs[id] = item
		} else {
			delete(cfg.Plugins.Configs, id)
		}
		f.target.Host.ApplyConfig(t.Context(), cfg.CloneForRuntime())
		return nil
	}}
	t.Cleanup(func() { f.target.Host.ShutdownAll(); discardTree(p.Store.Root) })
	return f
}

func (f *storeFixture) version(t *testing.T, version, source string) string {
	t.Helper()
	for name, body := range map[string]string{"index.mjs": source, "package.json": fmt.Sprintf(`{"name":"@demo/proof","main":"index.mjs","version":%q}`, version)} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	digest := packageDigest(t, f.dir)
	g := &f.policy.Store.Grants[0]
	g.Digests = append(g.Digests, digest)
	writePolicy(t, f.policyFile, f.policy)
	return digest
}

func (f *storeFixture) preview(t *testing.T, action, version string) *StorePlan {
	t.Helper()
	r := StoreRequest{Action: action, Instance: "js-proof", Source: "offline", Package: "@demo/proof", Version: version}
	p, err := f.Preview(t.Context(), f.cfg.Plugins, f.target.Host, "admin", r)
	if err != nil {
		t.Fatalf("%s preview: %v", action, err)
	}
	return p
}

func (f *storeFixture) apply(t *testing.T, p *StorePlan) Installation {
	t.Helper()
	i, err := f.Apply(t.Context(), f.target, "admin", p.ID, p.Approval)
	if err != nil || i.Current.Digest != p.Next.Digest {
		t.Fatalf("%s apply: %v, conflicts: %v", p.Action, err, p.Conflicts)
	}
	return i
}

func (f *storeFixture) enable(t *testing.T) uint64 {
	t.Helper()
	item := f.cfg.Plugins.Configs["js-proof"]
	*item.Enabled = true
	f.target.Host.ApplyConfig(t.Context(), f.cfg.CloneForRuntime())
	return f.live(t, "1.0.0")
}

func (f *storeFixture) live(t *testing.T, version string) uint64 {
	t.Helper()
	rows := f.target.Host.RuntimeRegistrations()
	if len(rows) != 1 || !rows[0].Source.Ready || rows[0].Version != version || rows[0].Source.Package != "@demo/proof" {
		t.Fatalf("expected one live %s: %+v", version, rows)
	}
	return rows[0].Generation
}

func TestMagpieStoreUpgradeRollbackAndOfflineRestart(t *testing.T) {
	f := newStoreFixture(t)
	const streaming = `export default () => ({auth:{provider:'proof',loader:async()=>({})},provider:{id:'proof',models(){return {local:{}}}},config(c){c.provider.proof={models:{local:{}}}}})`
	grant := &f.policy.Store.Grants[0]
	grant.Origins = []string{"https://example.invalid"}
	grant.Execution = map[string]executionApproval{"proof": {Models: map[string]string{"local": "openai"}, Targets: []string{"https://example.invalid/chat"}}}
	first := f.version(t, "1.0.0", streaming)
	p := f.preview(t, "install", "1.0.0")
	if p.Next.Digest != first || p.Next.Origin != "local" || len(p.Conflicts) > 0 {
		t.Fatalf("bad preview %+v", p)
	}
	// The mutable origin may vanish between preview and confirmation.
	if err := os.Remove(filepath.Join(f.dir, "index.mjs")); err != nil {
		t.Fatal(err)
	}
	if i := f.apply(t, p); i.Enabled || i.Ready || len(f.target.Host.RuntimeRegistrations()) != 0 {
		t.Fatal("install executed a disabled plugin")
	}
	generation := f.enable(t)
	firstProvider, _ := f.target.Host.AccountProvider("js-proof")
	oldLease := firstProvider.(*lease)
	if oldLease.streams == nil {
		t.Fatal("missing execution grant")
	}
	broken := f.version(t, "1.0.1", `throw Error('not ready')`)
	bad := f.preview(t, "update", "1.0.1")
	if _, err := f.Apply(t.Context(), f.target, "admin", bad.ID, bad.Approval); !errors.Is(err, errStoreCandidate) {
		t.Fatalf("candidate result: %v", err)
	}
	if f.live(t, "1.0.0") != generation {
		t.Fatal("failed update replaced active generation")
	}
	if _, err := os.Stat(filepath.Join(f.policy.Store.artifacts(), broken)); !os.IsNotExist(err) {
		t.Fatal("unreferenced failed candidate survived")
	}
	second := f.version(t, "1.1.0", streaming+"\n// v2")
	update := f.preview(t, "update", "1.1.0")
	if update.Revision != 1 || update.Current.Digest != first {
		t.Fatal("failed candidate changed durable selection")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			i, err := f.Apply(t.Context(), f.target, "admin", update.ID, update.Approval)
			if err != nil || !i.Ready || i.Revision != 2 || i.Current.Digest != second || i.Previous == nil || i.Previous.Digest != first {
				t.Errorf("non-idempotent hot apply: %+v %v", i, err)
			}
		})
	}
	wg.Wait()
	if f.live(t, "1.1.0") == generation {
		t.Fatal("no hot replacement")
	}
	if oldLease.currentProcess() != nil || oldLease.streams.ctx.Err() != nil {
		t.Fatal("old lease still admits work or interrupted an approved in-flight response")
	}
	const latest = `{"type":"magpie-proof","magpie_revision":"rotated","magpie":{"version":1,"instance":"js-proof","package":"@demo/proof","provider":"proof","auth":{"type":"oauth","access":"latest-access","refresh":"latest-refresh"}}}`
	credential := filepath.Join(t.TempDir(), "proof.json")
	if err := os.WriteFile(credential, []byte(latest), 0600); err != nil {
		t.Fatal(err)
	}
	f.cfg.AuthDir = filepath.Dir(credential)
	f.target.Host.ShutdownAll()
	if oldLease.streams.ctx.Err() == nil {
		t.Fatal("revocation retained previous stream authority")
	}
	if err := os.Rename(f.dir, f.dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(f.dir+"-offline", f.dir); err != nil {
			t.Error(err)
		}
	}()
	f.PluginStore = NewPluginStore()
	f.target.Host = NewHost()
	f.target.Host.ApplyConfig(t.Context(), f.cfg.CloneForRuntime())
	f.live(t, "1.1.0")
	rollback := f.preview(t, "rollback", "")
	if i := f.apply(t, rollback); i.Current.Digest != first || !i.Ready || i.Previous.Digest != second {
		t.Fatal("rollback unavailable offline")
	}
	f.live(t, "1.0.0")
	// A grant rotated while the new version was running must be consumed by
	// the rolled-back lease without restoring any previous credential bytes.
	provider, _ := f.target.Host.AccountProvider("js-proof")
	if provider == nil {
		t.Fatal("missing account capability after rollback")
	}
	raw, err := os.ReadFile(credential)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := provider.ParseAuth(t.Context(), pluginapi.AuthParseRequest{FileName: "proof.json", Provider: "magpie-proof", RawJSON: raw})
	if err != nil || !parsed.Handled || parsed.Auth.Metadata["magpie_revision"] != "rotated" || !strings.Contains(string(parsed.Auth.StorageJSON), "latest-refresh") {
		t.Fatal("rollback rejected the current credential")
	}
	if err := f.Uninstall(f.target, "admin", "js-proof", 2); !errors.Is(err, errStoreConflict) {
		t.Fatal("stale removal succeeded")
	}
	if err := f.Uninstall(f.target, "admin", "js-proof", 3); err != nil {
		t.Fatal(err)
	}
	if got, errRead := os.ReadFile(credential); errRead != nil || string(got) != latest {
		t.Fatal("uninstall changed a rotated credential")
	}
	files, err := os.ReadDir(f.policy.Store.artifacts())
	if err != nil || len(files) != 0 || f.target.Host.PluginRegistered("js-proof") {
		t.Fatal("uninstall left artifacts or routing")
	}
}

func TestMagpieStoreGuards(t *testing.T) {
	f := newStoreFixture(t)
	first := f.version(t, "1.0.0", storeDemo)
	grant := &f.policy.Store.Grants[0]
	grant.Digests = nil
	writePolicy(t, f.policyFile, f.policy)
	unapproved := f.preview(t, "install", "1.0.0")
	if unapproved.Approval != "" || unapproved.Next.Digest != first || !slices.Contains(unapproved.Conflicts, "local_approval_required") {
		t.Fatal("missing local approval was not surfaced")
	}
	grant.Digests = []string{first}
	writePolicy(t, f.policyFile, f.policy)
	p := f.preview(t, "install", "1.0.0")
	if _, err := f.Apply(t.Context(), f.target, "other", p.ID, p.Approval); !errors.Is(err, errStoreDenied) {
		t.Fatal("foreign approval succeeded")
	}
	f.now = func() time.Time { return p.ExpiresAt }
	if _, err := f.Apply(t.Context(), f.target, "admin", p.ID, p.Approval); !errors.Is(err, errStoreExpired) {
		t.Fatal("expired plan succeeded")
	}
	changed := f.preview(t, "install", "1.0.0")
	grant.Origins = []string{"https://example.invalid"}
	writePolicy(t, f.policyFile, f.policy)
	if _, err := f.Apply(t.Context(), f.target, "admin", changed.ID, changed.Approval); !errors.Is(err, errStoreDenied) {
		t.Fatal("old approval authorized a widened permission")
	}
	tampered := f.preview(t, "install", "1.0.0")
	file := filepath.Join(f.plans[tampered.ID].stage, "index.mjs")
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Apply(t.Context(), f.target, "admin", tampered.ID, tampered.Approval); !errors.Is(err, errStoreArtifact) {
		t.Fatal("mutated plan executed")
	}
	f.apply(t, f.preview(t, "install", "1.0.0"))
	f.version(t, "1.0.0", storeDemo+"\n// rewritten")
	alt := f.policy.Store.Sources[0]
	alt.ID = "alternate"
	other := *grant
	other.Source = alt.ID
	f.policy.Store.Sources = append(f.policy.Store.Sources, alt)
	f.policy.Store.Grants = append(f.policy.Store.Grants, other)
	grant = &f.policy.Store.Grants[0]
	writePolicy(t, f.policyFile, f.policy)
	cross, err := f.Preview(t.Context(), f.cfg.Plugins, f.target.Host, "admin", StoreRequest{Action: "pin", Instance: other.Instance, Source: alt.ID, Package: other.Package, Version: "1.0.0"})
	if err != nil || cross.Approval != "" || !slices.Contains(cross.Changes, "source_changed") || !slices.Contains(cross.Conflicts, "version_changed") {
		t.Fatalf("cross-source rewrite not blocked: %+v %v", cross, err)
	}
	if q := f.preview(t, "pin", "1.0.0"); !slices.Contains(q.Conflicts, "version_changed") || q.Approval != "" {
		t.Fatal("accepted a rewritten version")
	}
	f.enable(t)
	f.version(t, "2.0.0", storeDemo)
	next := f.preview(t, "update", "2.0.0")
	item := f.cfg.Plugins.Configs["js-proof"]
	item.Priority++
	f.cfg.Plugins.Configs["js-proof"] = item
	f.target.Host.ApplyConfig(t.Context(), f.cfg.CloneForRuntime())
	if _, err := f.Apply(t.Context(), f.target, "admin", next.ID, next.Approval); !errors.Is(err, errStoreConflict) {
		t.Fatal("approved an obsolete generation")
	}
	grant.Digests = nil
	writePolicy(t, f.policyFile, f.policy)
	f.target.Host.ApplyConfig(t.Context(), f.cfg.CloneForRuntime())
	if f.target.Host.PluginRegistered("js-proof") {
		t.Fatal("revoked tree still registered")
	}
}

func TestMagpieStoreLockedModuleBoundary(t *testing.T) {
	bun := processBun(t)
	spec := processFixture(t, `{"main":"index.mjs","version":"1"}`, `import value from 'fixed-module'; export default ()=>({auth:{provider:'a'},config(c){c.provider.a={models:{[value]:{}}}}})`)
	dir := filepath.Join(spec.Dir, "node_modules", "fixed-module")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"index.js": "export default 'fixed'", "package.json": `{"name":"fixed-module","main":"index.js","version":"1.0.0"}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if p, _, err := launch(t.Context(), bun, t.TempDir(), []packageSpec{spec}); err == nil {
		p.stop()
		t.Fatal("bare import accepted in ordinary local mode")
	}
	spec.Locked = true
	p, desc, err := launch(t.Context(), bun, t.TempDir(), []packageSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	defer p.stop()
	if len(desc) != 1 || !slices.Contains(desc[0].Providers["a"], "fixed") {
		t.Fatal("verified dependency was not used")
	}
}
