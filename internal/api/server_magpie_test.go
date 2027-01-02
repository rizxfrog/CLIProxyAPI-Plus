//go:build !cpa_no_bun

package api

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"gopkg.in/yaml.v3"
)

func TestMagpieManagementSessions(t *testing.T) {
	root := os.Getenv("MAGPIE_PACKAGES")
	if root == "" {
		t.Skip("set MAGPIE_PACKAGES for the pinned local packages")
	}
	exe, err := exec.LookPath("bun")
	if err != nil {
		t.Fatal(err)
	}
	var approved, instances strings.Builder
	for _, spec := range []struct{ name, version, provider, digest string }{
		{"zen-free", "0.1.42", "opencode-zen-free", "4cf94843fa3348051cd7edb03e72c0643e0f20ab6bb7cbf7e2af26f32fb01e8d"},
		{"deveco", "0.1.11", "deveco", "48f4c5cce43096ecc1feadfe714b9d2dc66eadcbf14c23d23b3a988f1807b6f4"},
	} {
		item := fmt.Sprintf("    js-%s:\n      package: %s\n      version: %q\n      trust-group: reviewed\n      providers: {%s: magpie-%s}\n", spec.name, spec.name, spec.version, spec.provider, spec.name)
		fmt.Fprintf(&approved, "%s      accounts: true\n      sha256: %s\n", item, spec.digest)
		instances.WriteString(item + "      runtime: bun\n      enabled: true\n")
	}
	policy := filepath.Join(t.TempDir(), "policy.yml")
	if err = os.WriteFile(policy, []byte(fmt.Sprintf("executable: %q\npackage-root: %q\ninstances:\n%s", exe, root, approved.String())), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLIPROXY_BUN_POLICY", policy)
	t.Setenv("MANAGEMENT_PASSWORD", "manager")
	var cfg config.Config
	if err = yaml.Unmarshal([]byte("plugins:\n  enabled: true\n  runtimes: {bun: {enabled: true}}\n  configs:\n"+instances.String()), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Plugins.Dir = t.TempDir()
	host := magpie.NewHost()
	defer host.ShutdownAll()
	server := newTestServerWithConfig(t, &cfg, WithPluginHost(host), WithLocalManagementPassword("other"))
	host.ApplyConfig(t.Context(), &cfg)
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(cfg.AuthDir)
	mgr := coreauth.NewManager(store, nil, nil)
	server.mgmt.SetAuthManager(mgr)
	request := func(method, path, body, key string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/v8/management/plugins/js-"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:34567"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Management-Key", key)
		w := httptest.NewRecorder()
		server.engine.ServeHTTP(w, req)
		if w.Code != want || strings.Contains(w.Body.String(), "secret-input") {
			t.Fatalf("%s %s: status=%d expected=%d", method, path, w.Code, want)
		}
		if want == 200 && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable management grant")
		}
		return w.Body.String()
	}
	request("GET", "deveco/login-methods", "", "", 401)
	methods := request("GET", "deveco/login-methods", "", "manager", 200)
	if ojson.Get(methods, "methods.1.prompts.0.key").String() != "jwt" {
		t.Fatal("missing headless option")
	}
	request("POST", "deveco/login-sessions", `{"method":1,"owner":"secret-input"}`, "manager", 400)
	login := request("POST", "deveco/login-sessions", `{"method":1}`, "manager", 200)
	path := "deveco/login-sessions/" + ojson.Get(login, "state").String()
	request("GET", path, "", "other", 404)
	request("GET", path, "", "manager", 200)
	request("POST", path+"/continue", `{"sequence":25,"inputs":{"jwt":"secret-input"}}`, "manager", 404)
	request("DELETE", path, "", "manager", 200)
	request("GET", path, "", "manager", 404)
	result := request("POST", "zen-free/login-sessions", `{"method":0}`, "manager", 200)
	if entry, ok := mgr.GetByID(ojson.Get(result, "auth_id").String()); !ok || entry.Provider != "magpie-zen-free" {
		t.Fatal("authorized grant not registered")
	}
	req := httptest.NewRequest("GET", "/v8/management/credentials", nil)
	req.RemoteAddr = "127.0.0.1:34567"
	req.Header.Set("X-Management-Key", "manager")
	w := httptest.NewRecorder()
	server.engine.ServeHTTP(w, req)
	if w.Code != 200 || ojson.Get(w.Body.String(), "files.0.magpie_instance").String() != "js-zen-free" {
		t.Fatal("missing owner for stored grant")
	}
	request("POST", "zen-free/login-sessions", `{}`, "manager", 409)
	request("POST", "zen-free/import", `{"texts":["secret-input"]}`, "manager", 400)
}
