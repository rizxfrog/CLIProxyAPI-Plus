//go:build !cpa_no_bun

package magpie

import (
	"path/filepath"
	"testing"
)

func TestBunDistribution(t *testing.T) {
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir()}
	p.Instances = map[string]approval{"one": localPackage(t, p.PackageRoot, "one", "approved")}
	b, cfg := runtimeFixture(t, p)
	t.Setenv(policyEnv, b.policyFile)
	h := NewHost()
	defer h.ShutdownAll()
	cfg.Plugins.Runtimes.Bun.Enabled = false
	h.ApplyConfig(t.Context(), cfg)
	if h.PluginLoaded("one") {
		t.Fatal("disabled runtime loaded a plugin")
	}
	cfg.Plugins.Runtimes.Bun.Enabled = true
	// Even with a working Bun on PATH, a missing approved executable must
	// not silently fall back to it. Reapplying a valid policy must recover.
	bun := p.Executable
	p.Executable = filepath.Join(t.TempDir(), "missing.exe")
	writePolicy(t, b.policyFile, p)
	h.ApplyConfig(t.Context(), cfg)
	if h.PluginLoaded("one") {
		t.Fatal("substituted another executable for the approved Bun")
	}
	p.Executable = bun
	writePolicy(t, b.policyFile, p)
	h.ApplyConfig(t.Context(), cfg)
	if !h.PluginRegistered("one") {
		t.Fatal("valid policy did not recover the default host")
	}
}

func TestBunVersionGate(t *testing.T) {
	for _, version := range []string{"1.3.99", "1.4", "1.4.0-canary", "2.0.0"} {
		if compatibleBun(version) {
			t.Errorf("accepted unsupported Bun %q", version)
		}
	}
	if !compatibleBun("1.4.0") {
		t.Fatal("rejected minimum supported Bun version")
	}
}
