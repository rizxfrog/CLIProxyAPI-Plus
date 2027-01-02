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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"
	"gopkg.in/yaml.v3"
)

func TestMagpieRuntimeVisibility(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "local-test")
	root := t.TempDir()
	dir := filepath.Join(root, "pair")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	for _, file := range []struct{ name, data string }{
		{"index.mjs", `function build(id){return {auth:{provider:id,methods:[{type:'api',label:'Test'}]},config(c){c.provider[id]={models:{local:{}}}}}}
export const a=()=>build('first');export const b=()=>build('second')`},
		{"package.json", `{"main":"index.mjs","version":"1.0.0"}`},
	} {
		if err := os.WriteFile(filepath.Join(dir, file.name), []byte(file.data), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(digest, "%s\x00%x\n", file.name, sha256.Sum256([]byte(file.data)))
	}
	const item = `package: pair, version: "1.0.0", trust-group: local, providers: {first: magpie-one, second: magpie-two}, options: {value: private-option}`
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(`plugins:
  enabled: true
  runtimes: {bun: {enabled: true}}
  configs:
    pair: {runtime: bun, enabled: true, `+item+`}
    inactive: {runtime: bun, enabled: false, package: /private-path, version: "1"}
`), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Plugins.Dir = t.TempDir()
	policy := filepath.Join(t.TempDir(), "approval.yml")
	t.Setenv("CLIPROXY_BUN_POLICY", policy)
	host := magpie.NewHost()
	defer host.ShutdownAll()
	s := newTestServerWithConfig(t, &cfg, WithPluginHost(host))
	get := func(path string, want int) ojson.Result {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		if want != 401 {
			req.Header.Set("Authorization", "Bearer local-test")
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("GET %s: %d, want %d", path, rec.Code, want)
		}
		if want == 200 && strings.HasSuffix(path, "/plugin-runtimes") {
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("runtime details are cacheable")
			}
			for _, secret := range []string{root, policy, "private-option", "private-path", "local-test"} {
				if strings.Contains(rec.Body.String(), secret) {
					t.Fatal("private runtime data exposed")
				}
			}
		}
		return ojson.Parse(rec.Body.String())
	}
	const path = "/v8/management/plugin-runtimes"
	get(path, 401)
	get("/v0/management/plugin-runtimes", 404)
	host.ApplyConfig(t.Context(), &cfg)
	report := get(path, 200)
	if report.Get("runtimes.0.runtime").String() != "native" || report.Get("runtimes.1.runtime").String() != "bun" || report.Get("runtimes.1.ready").Bool() || report.Get("runtimes.1.supported").Bool() != magpie.RuntimeSupported || report.Get("instances.0.enabled").Bool() || report.Get("instances.1.package").String() != "pair" || report.Get("instances.1.generation").Int() != 0 || len(report.Get("instances.1.capabilities").Array()) != 0 {
		t.Fatal("configuration granted a runtime or leaked capabilities")
	}
	if !magpie.RuntimeSupported {
		if report.Get("runtimes.1.reason").String() != "unsupported" {
			t.Fatal("unsupported build reported available")
		}
		return
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("requires Bun for live projection")
	}
	approved := fmt.Sprintf("executable: %q\npackage-root: %q\ninstances:\n  pair: {%s, accounts: true, sha256: %x}\n", bun, root, item, digest.Sum(nil))
	if err = os.WriteFile(policy, []byte(approved), 0600); err != nil {
		t.Fatal(err)
	}
	host.ApplyConfig(t.Context(), &cfg)
	report = get(path, 200)
	if !report.Get("runtimes.1.ready").Bool() || report.Get("runtimes.1.version").String() == "" || report.Get("instances.#").Int() != 3 {
		t.Fatalf("missing Bun registration: %s", report.Raw)
	}
	plugins := get("/v8/management/plugins", 200)
	for _, id := range []string{"pair.first", "pair.second"} {
		row := report.Get(`instances.#(id=="` + id + `")`)
		info := plugins.Get(`plugins.#(id=="` + id + `")`)
		if row.Get("parent").String() != "pair" || row.Get("digest").String() != fmt.Sprintf("%x", digest.Sum(nil)) || !row.Get("ready").Bool() || row.Get("process_metrics.frames").Int() == 0 || !row.Get(`capabilities.#(=="accounts")`).Exists() || row.Get(`capabilities.#(=="execution")`).Exists() {
			t.Fatalf("bad source status: %s", row.Raw)
		}
		if info.Get("runtime_parent").String() != "pair" || !info.Get("effective_enabled").Bool() || info.Get("supports_oauth").Bool() || info.Get("runtime_generation").Int() != row.Get("generation").Int() {
			t.Fatalf("child lost its parent or entered native OAuth: %s", info.Raw)
		}
	}
	if get("/v0/management/plugins", 200).Get(`plugins.#(id=="pair.first").runtime`).Exists() {
		t.Fatal("legacy shape changed")
	}
}
