//go:build !cpa_no_bun

package cliproxy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"gopkg.in/yaml.v3"
)

func TestBuilderMagpieCatalogAndRevocation(t *testing.T) {
	root := os.Getenv("MAGPIE_PACKAGES")
	if root == "" {
		t.Skip("set MAGPIE_PACKAGES to run the SDK with the pinned local Loomy package")
	}
	exe, err := exec.LookPath("bun")
	if err != nil {
		t.Fatal(err)
	}
	const instance = `    js-loomy:
      package: loomy
      version: "0.1.27"
      trust-group: reviewed
      providers: {loomy: magpie-loomy}
`
	policyFile := filepath.Join(t.TempDir(), "policy.yaml")
	policy := fmt.Sprintf("executable: %q\npackage-root: %q\ninstances:\n%s      sha256: 1944f1a7706159452d531ef02dafc1d3a27447638ca268341a9d58f66c252566\n", exe, root, instance)
	if err := os.WriteFile(policyFile, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLIPROXY_BUN_POLICY", policyFile)
	var cfg config.Config
	if err := yaml.Unmarshal([]byte("plugins:\n  enabled: true\n  runtimes: {bun: {enabled: true}}\n  configs:\n"+instance+"      runtime: bun\n      enabled: true\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Plugins.Dir = t.TempDir()
	cfg.AuthDir = t.TempDir()
	s, err := NewBuilder().WithConfig(&cfg).WithConfigPath(filepath.Join(t.TempDir(), "config.yaml")).Build()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if !s.pluginHost.PluginRegistered("js-loomy") {
		t.Fatal("SDK did not publish the configured provider")
	}
	s.syncPluginModelRuntime(t.Context())
	if len(s.pluginHost.ModelsForProvider("magpie-loomy")) == 0 {
		t.Fatal("SDK discarded the original package's catalog")
	}
	if _, ok := s.coreManager.Executor("magpie-loomy"); ok {
		t.Fatal("catalog-only provider became routable")
	}
	if err := os.Remove(policyFile); err != nil {
		t.Fatal(err)
	}
	if !s.syncPluginRuntimeConfig(t.Context()) {
		t.Fatal("config reload failed")
	}
	s.syncPluginModelRuntime(t.Context())
	if s.pluginHost.PluginRegistered("js-loomy") || len(s.pluginHost.ModelsForProvider("magpie-loomy")) != 0 {
		t.Fatal("revoked package still registered")
	}
}
