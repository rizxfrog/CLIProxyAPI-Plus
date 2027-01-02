package api

import (
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"
)

func TestMagpieManagedManagement(t *testing.T) {
	if !magpie.RuntimeSupported {
		t.Skip("no Bun support")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("requires Bun executable")
	}
	root := t.TempDir()
	t.Setenv("CLIPROXY_BUN_POLICY", "")
	t.Setenv("CLIPROXY_MAGPIE_MODE", "managed")
	t.Setenv("CLIPROXY_MAGPIE_BUN", bun)
	t.Setenv("CLIPROXY_MAGPIE_ROOT", filepath.Join(root, "store"))
	installed := magpie.NewPluginStore()
	t.Setenv("CLIPROXY_MAGPIE_MODE", "disabled")
	file := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(file, []byte(fmt.Sprintf("port: 8317\nplugins:\n  dir: %q\n  magpie-sources: [{id: magpie-community, disabled: true}]\n", root)), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	host := installed.NewHost()
	defer host.ShutdownAll()
	t.Setenv("MANAGEMENT_PASSWORD", "test-admin")
	h := management.NewHandler(cfg, file, nil)
	h.SetPluginHost(host)
	h.SetMagpieStore(installed)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	request := func(method, suffix, body string, want int) ojson.Result {
		t.Helper()
		r := httptest.NewRequest(method, "/v8/management/magpie-store/"+suffix, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:2345"
		if want != 401 {
			r.Header.Set("Authorization", "Bearer test-admin")
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, r)
		if w.Code != want || want == 200 && w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), root) {
			t.Fatalf("%s: %d %s", suffix, w.Code, w.Body.String())
		}
		return ojson.Parse(w.Body.String())
	}
	const both = `{"plugins":true,"bun":true}`
	request("PUT", "runtime", both, 401)
	request("PUT", "updates", `{"check":true}`, 401)
	for _, bad := range []string{`{"plugins":true}`, `{"plugins":null,"bun":true}`, `{"plugins":true,"bun":true,"mode":"managed"}`, both + both} {
		request("PUT", "runtime", bad, 400)
	}
	request("PUT", "runtime?mode=managed", both, 400)
	request("PUT", "updates", `{"check":true,"auto-install":true}`, 400)
	request("POST", "plans", `{"action":"install","providers":{},"digest":"forged"}`, 400)
	catalog := request("GET", "catalog", "", 200)
	if catalog.Get("mode").String() != "managed" || !catalog.Get("capabilities.automatic_digest").Bool() || catalog.Get("switches.plugins").Bool() || catalog.Get("sources.0.enabled").Bool() {
		t.Fatal("unexpected managed capabilities")
	}
	request("PUT", "runtime", both, 200)
	request("PUT", "updates", `{"check":true}`, 200)
	persisted, err := config.LoadConfig(file)
	if err != nil || !persisted.Plugins.Enabled || !persisted.Plugins.Runtimes.Bun.Enabled || !persisted.Plugins.MagpieUpdates.Check || persisted.Plugins.MagpieUpdates.AutoInstall || len(persisted.Plugins.Configs) != 0 {
		t.Fatalf("switches or installation state not persisted: %v", err)
	}
	request("PUT", "runtime", `{"plugins":false,"bun":false}`, 200)
	if request("GET", "catalog", "", 200).Get("switches.bun").Bool() {
		t.Fatal("Bun switch stayed on")
	}
}

func TestMagpieStoreManagement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root, origin, cache := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Chmod(cache, 0700); err != nil {
		t.Fatal(err)
	}
	bun, err := exec.LookPath("bun")
	if err != nil && magpie.RuntimeSupported {
		t.Skip("requires Bun executable")
	}
	manifest := `{"name":"proof","version":"1.0.0","main":"index.mjs","license":"MIT"}`
	script := `throw Error('must not execute during preview or install')`
	digest := sha256.New()
	for _, file := range []struct{ name, content string }{{"index.mjs", script}, {"package.json", manifest}} {
		if err = os.WriteFile(filepath.Join(origin, file.name), []byte(file.content), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(digest, "%s\x00%x\n", file.name, sha256.Sum256([]byte(file.content)))
	}
	policy := filepath.Join(root, "policy.yml")
	cfgPath := filepath.Join(root, "config.yaml")
	policyText := fmt.Sprintf(`executable: %q
package-root: %q
store:
  root: %q
  sources:
    - {id: local, type: local, package: proof, providers: [proof], path: %q}
    - {id: other, type: local, package: proof, providers: [proof], path: %q}
  grants:
    - {instance: js-proof, source: local, package: proof, providers: {proof: magpie-proof}, digests: ["%x"]}
`, bun, root, cache, origin, origin, digest.Sum(nil))
	if err = os.WriteFile(policy, []byte(policyText), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLIPROXY_BUN_POLICY", policy)
	t.Setenv("MANAGEMENT_PASSWORD", "second-admin")
	if err = os.WriteFile(cfgPath, []byte(fmt.Sprintf("port: 8317\nplugins:\n  enabled: true\n  dir: %q\n  runtimes: {bun: {enabled: true}}\n", t.TempDir())), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	host := magpie.NewHost()
	defer host.ShutdownAll()
	h := management.NewHandler(cfg, cfgPath, nil)
	h.SetLocalPassword("first-admin")
	h.SetPluginHost(host)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	const prefix = "/v8/management/magpie-store"
	request := func(method, path, body, actor string, want int) ojson.Result {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:10000"
		req.Header.Set("Content-Type", "application/json")
		if actor != "" {
			req.Header.Set("X-Management-Key", actor)
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		if want == 200 && rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("private operation cacheable")
		}
		for _, secret := range []string{origin, cache, root, "first-admin", "second-admin", "CLIPROXY_BUN_POLICY"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("leaked local deployment metadata")
			}
		}
		return ojson.Parse(rec.Body.String())
	}
	const user = "first-admin"
	request("PUT", prefix+"/runtime", `{"plugins":true,"bun":true}`, user, 403)
	request("PUT", prefix+"/updates", `{"check":true}`, user, 403)
	request("GET", prefix+"/catalog", "", "", 401)
	request("GET", "/v0/management/magpie-store/catalog", "", user, 404)
	catalog := request("GET", prefix+"/catalog", "", user, 200)
	if !magpie.RuntimeSupported {
		if catalog.Get("supported").Bool() || catalog.Get("sources.#").Int() != 0 {
			t.Fatal("unsupported build offered remote source")
		}
		return
	}
	if !catalog.Get("supported").Bool() || catalog.Get("sources.#").Int() != 2 || catalog.Get("sources.0.entries.0.latest").String() != "1.0.0" {
		t.Fatalf("unexpected discovery: %s", catalog.Raw)
	}
	const input = `{"instance":"js-proof","action":"install","source":"local","package":"proof","version":"1.0.0"}`
	request("POST", prefix+"/plans", strings.Replace(input, "local", "other", 1), user, 403)
	request("POST", prefix+"/plans", `{"url":"file:///outside"}`, user, 400)
	request("PUT", prefix+"/sources/local", `{"enabled":false}`, user, 200)
	request("POST", prefix+"/plans", input, user, 403)
	cfg, err = config.LoadConfig(cfgPath)
	if err != nil || len(cfg.Plugins.MagpieSources) != 2 || !cfg.Plugins.MagpieSources[0].Disabled || cfg.Plugins.MagpieSources[1].Disabled {
		t.Fatalf("source selection did not persist independently: %v", err)
	}
	request("PUT", prefix+"/sources/local", `{"enabled":true}`, user, 200)
	p := request("POST", prefix+"/plans", input, user, 200)
	if p.Get("next.digest").String() != fmt.Sprintf("%x", digest.Sum(nil)) || p.Get("approval").String() == "" {
		t.Fatalf("bad plan: %s", p.Raw)
	}
	apply := prefix + "/plans/" + p.Get("id").String() + "/apply"
	approval := fmt.Sprintf(`{"approval":%q}`, p.Get("approval").String())
	request("POST", apply, approval, "second-admin", 403)
	request("POST", apply, `{"approval":"wrong"}`, user, 403)
	for range 2 {
		row := request("POST", apply, approval, user, 200)
		if row.Get("enabled").Bool() || row.Get("revision").Int() != 1 || row.Get("current.package").String() != "proof" {
			t.Fatalf("not an idempotent disabled install: %s", row.Raw)
		}
	}
	cfg, err = config.LoadConfig(cfgPath)
	if err != nil || !magpie.IsStoreInstance(cfg.Plugins.Configs["js-proof"]) || *cfg.Plugins.Configs["js-proof"].Enabled {
		t.Fatalf("missing disabled switch: %v", err)
	}
	request("DELETE", prefix+"/installations/js-proof?revision=2", "", user, 409)
	request("DELETE", prefix+"/installations/js-proof?revision=1", "", user, 200)
	if got := request("GET", prefix+"/installations", "", user, 200); got.Get("installations.#").Int() != 0 {
		t.Fatal("uninstalled record retained")
	}
	if data, errRead := os.ReadFile(filepath.Join(origin, "index.mjs")); errRead != nil || string(data) != script {
		t.Fatal("removed external source")
	}
}
