//go:build !cpa_no_bun

package magpie

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func managedDeployment(t *testing.T, root string) *PluginStore {
	t.Helper()
	t.Setenv(policyEnv, "")
	t.Setenv("CLIPROXY_MAGPIE_MODE", modeManaged)
	t.Setenv("CLIPROXY_MAGPIE_ROOT", root)
	t.Setenv("CLIPROXY_MAGPIE_BUN", processBun(t))
	return NewPluginStore()
}

func TestMagpieManagedDeployment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	s := managedDeployment(t, root)
	t.Setenv("CLIPROXY_MAGPIE_BUN", filepath.Join(root, "missing"))
	if _, err := NewPluginStore().policy(); !errors.Is(err, errBunMissing) {
		t.Fatalf("missing executable: %v", err)
	}
	t.Setenv("CLIPROXY_MAGPIE_BUN", "relative")
	if _, err := NewPluginStore().policy(); !errors.Is(err, errDeployment) {
		t.Fatalf("relative executable: %v", err)
	}
	t.Setenv("CLIPROXY_MAGPIE_BUN", "")
	if _, err := NewPluginStore().policy(); err != nil {
		t.Fatalf("startup PATH: %v", err)
	}
	t.Setenv("CLIPROXY_MAGPIE_ROOT", "relative")
	if _, err := NewPluginStore().policy(); !errors.Is(err, errDeployment) {
		t.Fatalf("relative store: %v", err)
	}
	for _, mode := range []string{"", modeDisabled, "unknown"} {
		t.Setenv("CLIPROXY_MAGPIE_MODE", mode)
		if d := NewPluginStore(); d.mode != modeDisabled || d.SetRuntime(&config.PluginsConfig{}, true, true) == nil {
			t.Fatalf("mode %q allowed deployment", mode)
		}
	}
	cfg := config.PluginsConfig{MagpieSources: []config.MagpieSource{{ID: communityID, Disabled: true}}}
	catalog := s.Catalog(t.Context(), cfg, false)
	if !catalog.Supported || catalog.Mode != modeManaged || !catalog.Capabilities.ManagedInstall || catalog.Capabilities.AutoInstall || catalog.Capabilities.CustomSources || len(catalog.Grants) != 0 || len(catalog.Profiles) != 4 || len(catalog.Sources) != 1 || catalog.Sources[0].Enabled || !privateDir(root) {
		t.Fatalf("unexpected managed scope: %+v", catalog)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(root, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := s.policy(); !errors.Is(err, errStoreUnavailable) {
			t.Fatalf("insecure root: %v", err)
		}
		if err := os.Chmod(root, 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := &policy{PackageRoot: t.TempDir(), Executable: processBun(t), Store: &storePolicy{Root: root, Sources: []store.Source{{ID: communityID, Type: "community"}}}}
	file := filepath.Join(t.TempDir(), "policy.yml")
	t.Setenv(policyEnv, file)
	writePolicy(t, file, p)
	t.Setenv("CLIPROXY_MAGPIE_MODE", "")
	strict := NewPluginStore()
	if result := strict.Catalog(t.Context(), cfg, false); !result.Supported || result.Mode != modeStrict || len(result.Profiles) != 0 || strict.SetRuntime(&cfg, true, true) == nil {
		t.Fatal("legacy strict policy widened")
	}
	t.Setenv("CLIPROXY_MAGPIE_MODE", modeDisabled)
	if _, err := NewPluginStore().policy(); err == nil {
		t.Fatal("explicit disabled mode honored policy")
	}
	t.Setenv("CLIPROXY_MAGPIE_MODE", modeManaged)
	limited := NewPluginStore()
	allowed := []string{"loomy"}
	p.Store.ManagedProfiles = &allowed
	writePolicy(t, file, p)
	if cat := limited.Catalog(t.Context(), cfg, false); len(cat.Profiles) != 1 || cat.Profiles[0].Instance != "js-loomy" {
		t.Fatal("deployment filter ignored")
	}
	p.Store.Grants = []StoreGrant{loomyProfile().grant()}
	writePolicy(t, file, p)
	if cat := limited.Catalog(t.Context(), cfg, false); !cat.Supported || len(cat.Profiles) != 0 || len(cat.Grants) != 1 {
		t.Fatal("empty manual digest bypassed")
	}
	p.Store.Grants = nil
	allowed = []string{}
	writePolicy(t, file, p)
	if cat := limited.Catalog(t.Context(), cfg, false); !cat.Supported || len(cat.Profiles) != 0 {
		t.Fatal("explicit revocation ignored")
	}
}

// Serve only generated regular files, never fetch a package or invoke npm.
type managedRegistry map[string][]byte

func (r managedRegistry) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := r[req.URL.Path]
	if !ok {
		return nil, errors.New("offline")
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (r managedRegistry) add(t *testing.T, version, script string) reviewedTree {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	digest := sha256.New()
	for _, f := range []struct{ name, body string }{{"index.mjs", script}, {"package.json", fmt.Sprintf(`{"name":"@demo/proof","main":"index.mjs","version":%q}`, version)}} {
		if err := tw.WriteHeader(&tar.Header{Name: "package/" + f.name, Mode: 0644, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, f.body); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(digest, "%s\x00%x\n", f.name, sha256.Sum256([]byte(f.body)))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum512(buf.Bytes())
	archive := "/@demo/proof/-/proof-" + version + ".tgz"
	r[archive] = buf.Bytes()
	r["/@demo/proof/"+version] = []byte(fmt.Sprintf(`{"name":"@demo/proof","version":%q,"dist":{"tarball":"https://registry.npmjs.org%s","integrity":"sha512-%s"}}`, version, archive, base64.StdEncoding.EncodeToString(sum[:])))
	return reviewedTree{version, fmt.Sprintf("%x", digest.Sum(nil))}
}

func TestMagpieManagedLifecycle(t *testing.T) {
	f := newStoreFixture(t)
	f.target.Host.ShutdownAll()
	root := f.policy.Store.Root
	registry := managedRegistry{"/magpie-community/plugins/main/registry.json": []byte(`{"version":1,"plugins":[{"name":"Proof","package":"@demo/proof","providers":["proof"]}]}`)}
	first := registry.add(t, "1.0.0", storeDemo)
	second := registry.add(t, "1.1.0", storeDemo+"\n// second")
	bad := registry.add(t, "1.2.0", `throw Error('bad candidate')`)
	registry.add(t, "2.0.0", `throw Error('unreviewed')`)
	profile := managedProfile{ID: "proof", Package: "@demo/proof", Providers: map[string]string{"proof": "magpie-proof"}, Accounts: true, Operations: []string{"catalog", "accounts"}, Releases: []reviewedTree{second, first, bad}}
	start := func() {
		f.PluginStore = managedDeployment(t, root)
		f.managed.profiles = []managedProfile{profile}
		f.clientRoot, f.client = root, store.NewClient(filepath.Join(root, "cache"), registry)
		f.target.Host = f.PluginStore.NewHost()
	}
	start()
	ctx := t.Context()
	preview := func(action, version string) *StorePlan {
		t.Helper()
		r := StoreRequest{Action: action, Source: communityID, Package: profile.Package, Version: version}
		if action != "install" {
			r.Instance = profile.instance()
		}
		if action == "rollback" {
			r = StoreRequest{Action: action, Instance: profile.instance()}
		}
		plan, err := f.Preview(ctx, f.target, "admin", r)
		if err != nil {
			t.Fatalf("%s %s: %v", action, version, err)
		}
		return plan
	}
	denied := func(p *StorePlan, actor string, want error) {
		t.Helper()
		if _, err := f.Apply(ctx, f.target, actor, p.ID, p.Approval); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", p.Action, err, want)
		}
	}
	f.managed.profiles = nil
	unknown := preview("install", first.Version)
	if unknown.Approval != "" || unknown.Instance != "" || len(unknown.Next.Permissions) != 0 || !slices.Contains(unknown.Conflicts, "unverified_release") {
		t.Fatal("unknown package obtained authority")
	}
	f.managed.profiles = []managedProfile{profile}
	if plan := preview("install", "2.0.0"); plan.Approval != "" || len(plan.Next.Providers) != 0 || !slices.Contains(plan.Conflicts, "unverified_release") {
		t.Fatal("unverified version admitted")
	}
	registry.add(t, first.Version, storeDemo+"\n// changed")
	if _, err := f.Preview(ctx, f.target, "admin", StoreRequest{Action: "install", Source: communityID, Package: profile.Package, Version: first.Version}); !errors.Is(err, errStoreArtifact) {
		t.Fatalf("repacked content: %v", err)
	}
	registry.add(t, first.Version, storeDemo)
	p := preview("install", first.Version)
	denied(p, "another", errStoreDenied)
	expiry := p.ExpiresAt
	f.now = func() time.Time { return expiry }
	denied(p, "admin", errStoreExpired)
	p = preview("install", first.Version)
	f.managed.profiles[0].Operations = []string{"catalog"}
	denied(p, "admin", errStoreDenied)
	f.managed.profiles[0] = profile
	p = preview("install", first.Version)
	f.cfg.Plugins.Runtimes.Bun.Enabled = false
	denied(p, "admin", errStoreConflict)
	f.cfg.Plugins.Runtimes.Bun.Enabled = true
	f.target.Accounts = coreauth.NewManager(nil, nil, nil)
	if _, err := f.target.Accounts.Register(ctx, &coreauth.Auth{ID: "foreign", Provider: "magpie-proof", Metadata: map[string]any{"magpie_instance": "js-other"}}); err != nil {
		t.Fatal(err)
	}
	if blocked := preview("install", first.Version); blocked.Approval != "" || !slices.Contains(blocked.Conflicts, "account_in_use") {
		t.Fatal("foreign credential not blocked")
	}
	f.target.Accounts = nil
	p = preview("install", first.Version)
	if p.Instance != "js-proof" || p.Next.Authorization == nil || p.Next.Compatibility != "reviewed" || p.Next.Digest != first.Digest || p.Approval == "" {
		t.Fatalf("bad managed preview: %+v", p)
	}
	p.Next.Providers["proof"] = "other"
	p.Next.Authorization.Operations[0] = "execution"
	installed := f.apply(t, p)
	a := installed.Current.Authorization
	if installed.Enabled || installed.Ready || a == nil || a.Actor == "" || a.Actor == "admin" || a.ApprovedAt == "" || installed.Current.Providers["proof"] != "magpie-proof" || slices.Contains(a.Operations, "execution") {
		t.Fatal("managed approval not isolated")
	}
	if again := f.apply(t, p); again.Revision != installed.Revision {
		t.Fatal("duplicate apply advanced lock")
	}
	gen := f.enable(t)
	if unverified := preview("update", "2.0.0"); unverified.Approval != "" || !slices.Contains(unverified.Conflicts, "unverified_release") {
		t.Fatal("unverified update admitted")
	}
	denied(preview("update", bad.Version), "admin", errStoreCandidate)
	if f.live(t, first.Version) != gen {
		t.Fatal("failed candidate displaced current generation")
	}
	updated := f.apply(t, preview("update", second.Version))
	if !updated.Ready || updated.Previous == nil || updated.Previous.Authorization.ProfileDigest != a.ProfileDigest || f.live(t, second.Version) == gen {
		t.Fatal("update lost approved predecessor")
	}
	f.target.Host.ShutdownAll()
	clear(registry)
	start()
	f.target.Host.ApplyConfig(ctx, f.cfg.CloneForRuntime())
	f.live(t, second.Version)
	if !f.apply(t, preview("rollback", "")).Ready {
		t.Fatal("offline rollback failed")
	}
	f.live(t, first.Version)
	p = preview("rollback", "")
	f.managed.profiles = nil
	denied(p, "admin", errStoreDenied)
	f.target.Host.ApplyConfig(ctx, f.cfg.CloneForRuntime())
	if f.target.Host.PluginRegistered("js-proof") {
		t.Fatal("revocation kept live worker")
	}
	f.managed.profiles = []managedProfile{profile}
	policy, err := f.PluginStore.policy()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(policy.lockPath())
	if err != nil || bytes.Contains(raw, []byte(p.Approval)) || bytes.Contains(raw, []byte("admin")) {
		t.Fatal("invalid private installation record")
	}
	for _, field := range []string{"seal", "installations.js-proof.current.authorization.actor", "installations.js-proof.previous.version", "pins"} {
		doc := ojson.NewDoc(bytes.Clone(raw))
		if err := doc.Delete(field); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(policy.lockPath(), doc.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := policy.read(); !errors.Is(err, errStoreUnavailable) {
			t.Fatalf("tamper accepted: %s", field)
		}
	}
	if err := os.WriteFile(policy.lockPath(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, ".approval-key")); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.read(); !errors.Is(err, errStoreUnavailable) {
		t.Fatal("missing key allowed activation")
	}
}

func TestMagpieManagedSupervisor(t *testing.T) {
	ctx := t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer valid":
			_, _ = io.WriteString(w, `{"providers":[{"providerId":"minimax","config":{"models":{"live":{}}}}]}`)
		case "Bearer empty":
			_, _ = io.WriteString(w, `{"providers":[{"providerId":"minimax","config":{"models":{}}}]}`)
		case "Bearer expired":
			w.WriteHeader(401)
		default:
			t.Error("anonymous discovery reached upstream")
			w.WriteHeader(403)
		}
	}))
	defer server.Close()
	mm := processFixture(t, `{"version":"1"}`, `export default (_,opts)=>({
  auth:{provider:'a'},provider:{id:'a',async models(p,{auth}){
    try {
      const url=opts.origin+'/mavis/api/v1/models'
      const res=await fetch(url,{headers:{authorization:'Bearer '+auth.access}})
      if(!res.ok) await fetch(url)
    } catch {}
    return {live:{},static:{}}
  }}
})`)
	mm.Profile = "minimax"
	mm.Options = map[string]any{"origin": server.URL}
	studio := processFixture(t, `{"version":"1"}`, `export default ()=>({auth:{provider:'a',methods:[
    {type:'oauth',label:'Browser'}, {type:'api',label:'Paste',authorize:()=>({type:'success',key:'synthetic'})}
  ]}})`)
	studio.ID, studio.Profile = "studio", "deveco"
	proc, _, err := launch(ctx, processBun(t), t.TempDir(), []packageSpec{mm, studio})
	if err != nil {
		t.Fatal(err)
	}
	defer proc.stop()
	host := pluginhost.New()
	defer host.ShutdownAll()
	for _, token := range []string{"valid", "empty", "expired"} {
		read := context.WithValue(ctx, managedReadKey{}, managedRead{profile: mm.Profile, op: "models"})
		res, err := proc.account(read, mm.ID, accountRequest{Op: "models", Provider: "a", Auth: []byte(fmt.Sprintf(`{"type":"oauth","access":%q}`, token))}, host.AccountHTTPClient(nil), []string{server.URL})
		if err != nil || token == "expired" && !res.Fallback || token == "empty" && (res.Fallback || res.Models == nil || len(res.Models) != 0) || token == "valid" && (res.Fallback || !slices.Equal(res.Models, []string{"live"})) {
			t.Fatalf("invalid catalog for %s: %+v %v", token, res, err)
		}
	}
	methods, err := proc.account(ctx, studio.ID, accountRequest{Op: "methods", Provider: "a"}, nil, nil)
	if err != nil || len(methods.Methods) != 1 || methods.Methods[0].Label != "Paste" {
		t.Fatalf("studio methods: %+v %v", methods, err)
	}
	login, err := proc.account(ctx, studio.ID, accountRequest{Op: "start", Session: "session", Provider: "a", Method: 0}, nil, nil)
	if err != nil || login.Step != "complete" {
		t.Fatalf("wrong headless login: %s %v", login.Step, err)
	}
}

func TestMagpieManagedNetwork(t *testing.T) {
	for _, m := range builtInProfiles() {
		p := storePolicy{Root: t.TempDir(), Sources: []store.Source{{ID: communityID, Type: "community"}}, Grants: []StoreGrant{m.grant()}}
		if err := p.validate(&policy{}); err != nil {
			t.Fatalf("%s: %v", m.ID, err)
		}
		for js, rights := range m.Execution {
			if m.ProviderOrigins != nil && !rights.valid(m.ProviderOrigins[js]) {
				t.Fatalf("cross-region grant for %s", js)
			}
			if rights.Writeback {
				t.Fatal("unexpected credential writeback")
			}
		}
	}
	for _, c := range []struct {
		profile, op, method, endpoint string
		auth, allow                   bool
	}{
		{"minimax", "models", "GET", "/mavis/api/v1/models?region=cn", true, true},
		{"minimax", "models", "GET", "/mavis/api/v1/models", false, false},
		{"minimax", "usage", "POST", "/oauth2/token", true, false},
		{"minimax", "usage", "POST", "/matrix/api/v1/commerce/get_membership_info", true, true},
		{"minimax", "usage", "POST", "/backend/account/reset_card/use", true, false},
		{"deveco", "models", "GET", "/authrouter/auth/api/jwToken/check", true, false},
		{"deveco", "usage", "POST", "/codeGenie/credit/query", true, true},
		{"loomy", "usage", "GET", "/api/v2/points/records?pageNo=1", true, true},
		{"loomy", "usage", "POST", "/api/v1/chat/completions", true, false},
	} {
		u, err := url.Parse(c.endpoint)
		if err != nil {
			t.Fatal(err)
		}
		req := pluginapi.HTTPRequest{Method: c.method, Headers: http.Header{}}
		if c.auth {
			req.Headers.Set("Authorization", "Bearer synthetic")
		}
		read := managedRead{profile: c.profile, op: c.op}
		if read.allows(u, req) != c.allow {
			t.Errorf("%s %s %s", c.profile, c.op, path.Base(u.Path))
		}
	}
	mm := miniMaxProfile()
	if slices.Contains(mm.ProviderOrigins["minimax-code"], "https://agent.minimax.io") || slices.Contains(mm.ProviderOrigins["minimax-code-global"], "https://agent.minimax.cn") {
		t.Fatal("regional accounts shared origins")
	}
	for _, endpoint := range devEcoProfile().Reserved {
		u, _ := url.Parse(endpoint + "?bypass=1")
		if !reservedTarget(u, devEcoProfile().Reserved) || !strings.HasSuffix(u.Path, "/chat/completions") {
			t.Fatal("unreserved inference endpoint")
		}
	}
}
