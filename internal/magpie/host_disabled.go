//go:build cpa_no_bun

package magpie

import "github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"

const RuntimeSupported = false

// NewHost keeps no-plugin distribution builds independent of the environment.
func NewHost() *pluginhost.Host { return pluginhost.New() }

func newHost(deployment) *pluginhost.Host { return pluginhost.New() }
