//go:build cpa_no_bun

package magpie

import "testing"

func TestNoBunDistribution(t *testing.T) {
	p := &policy{Executable: processBun(t), PackageRoot: t.TempDir()}
	p.Instances = map[string]approval{"one": localPackage(t, p.PackageRoot, "one", "approved")}
	b, c := runtimeFixture(t, p)
	t.Setenv(policyEnv, b.policyFile)
	h := NewHost()
	defer h.ShutdownAll()
	h.ApplyConfig(t.Context(), c)
	if h.PluginLoaded("one") {
		t.Fatal("no-plugin build honored Bun policy")
	}
	t.Setenv("CLIPROXY_MAGPIE_MODE", modeManaged)
	s := NewPluginStore()
	if cat := s.Catalog(t.Context(), c.Plugins, false); cat.Mode != modeDisabled || cat.Supported || s.SetRuntime(&c.Plugins, true, true) == nil {
		t.Fatal("managed mode enabled in a no-Bun build")
	}
}
