//go:build !cpa_no_bun

package magpie

import "github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"

const RuntimeSupported = bunPlatformSupported

// NewHost captures the deployment policy location once. Reloads may narrow
// this grant but configuration and plugin options cannot redirect it.
func NewHost() *pluginhost.Host {
	return newHost(captureDeployment())
}

func newHost(d deployment) *pluginhost.Host {
	b := &bridge{deployment: d}
	return pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
}
