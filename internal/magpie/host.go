//go:build !cpa_no_bun

package magpie

import (
	"os"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

const RuntimeSupported = bunPlatformSupported

// NewHost captures the deployment policy location once. Reloads may narrow
// this grant but configuration and plugin options cannot redirect it.
func NewHost() *pluginhost.Host {
	b := &bridge{policyFile: os.Getenv(policyEnv)}
	return pluginhost.NewWithCapabilitySource(b.candidates, b.drain)
}
