package management

import (
	"fmt"
	"net/http"
	"sort"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

type pluginRuntime struct {
	Runtime    string `json:"runtime"`
	Supported  bool   `json:"supported"`
	Enabled    bool   `json:"enabled"`
	Ready      bool   `json:"ready"`
	Version    string `json:"version"`
	Generation uint64 `json:"generation"`
	Reason     string `json:"reason"`
}

type bunInstance struct {
	ID           string            `json:"id"`
	Parent       string            `json:"parent"`
	Package      string            `json:"package"`
	Version      string            `json:"version"`
	Provider     string            `json:"provider"`
	JSProvider   string            `json:"js_provider"`
	Generation   uint64            `json:"generation"`
	Digest       string            `json:"digest"`
	Enabled      bool              `json:"enabled"`
	Ready        bool              `json:"ready"`
	Reason       string            `json:"reason"`
	Capabilities []string          `json:"capabilities"`
	Limitations  []string          `json:"limitations"`
	Metrics      map[string]uint64 `json:"process_metrics,omitempty"`
}

// Report requested switches separately from published capabilities. Never
// run package code, resolve policy paths or initiate discovery on a read.
func (h *Handler) ListPluginRuntimes(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	h.mu.Lock()
	if h.cfg == nil || h.cfg.Home.Enabled {
		h.mu.Unlock()
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	host := h.pluginHost
	cfg := h.cfg.Plugins
	configs := make(map[string]config.PluginInstanceConfig)
	for id, item := range cfg.Configs {
		if item.ExternalRuntime() {
			configs[id] = item
		}
	}
	h.mu.Unlock()
	native := pluginRuntime{Runtime: "native", Supported: pluginhost.SupportPluginHeaderValue() == "1", Enabled: cfg.Enabled, Version: fmt.Sprint(pluginabi.ABIVersion)}
	bun := pluginRuntime{Runtime: "bun", Supported: magpie.RuntimeSupported, Enabled: cfg.Enabled && cfg.Runtimes.Bun.Enabled}
	rows := make([]bunInstance, 0, len(configs))
	seen := make(map[string]bool)
	for _, r := range host.RuntimeRegistrations() {
		s := r.Source
		if s.Runtime != "bun" {
			native.Generation = max(native.Generation, r.Generation)
			native.Ready = native.Ready || (native.Enabled && native.Supported && !r.Fused)
			continue
		}
		item, configured := configs[s.Parent]
		if !configured {
			continue
		}
		seen[s.Parent] = true
		enabled := pluginInstanceEnabled(item)
		ready := enabled && bun.Enabled && bun.Supported && s.Ready && !r.Fused
		reason := s.Reason
		if !enabled || !bun.Enabled {
			reason = "disabled"
		} else if r.Fused {
			reason = "fused"
		}
		rows = append(rows, bunInstance{ID: r.ID, Parent: s.Parent, Package: s.Package, Version: r.Version, Provider: s.Provider, JSProvider: s.JSProvider, Generation: r.Generation, Digest: r.Digest, Enabled: enabled, Ready: ready, Reason: reason, Capabilities: s.Capabilities, Limitations: s.Limitations, Metrics: s.Metrics})
		bun.Ready = bun.Ready || ready
		bun.Generation = max(bun.Generation, r.Generation)
		if s.Version != "" {
			bun.Version = s.Version
		}
	}
	for id, item := range configs {
		if seen[id] {
			continue
		}
		enabled := pluginInstanceEnabled(item)
		reason := "not_registered"
		if !bun.Supported {
			reason = "unsupported"
		} else if !enabled || !bun.Enabled {
			reason = "disabled"
		}
		name, version := magpie.ConfiguredPackage(item)
		rows = append(rows, bunInstance{ID: id, Parent: id, Package: name, Version: version, Enabled: enabled, Reason: reason, Capabilities: []string{}, Limitations: []string{}})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	for _, rt := range []*pluginRuntime{&native, &bun} {
		switch {
		case !rt.Supported:
			rt.Reason = "unsupported"
		case !rt.Enabled:
			rt.Reason = "disabled"
		case host == nil:
			rt.Reason = "unavailable"
		case !rt.Ready:
			rt.Reason = "idle"
		}
	}
	if bun.Supported && bun.Enabled && !bun.Ready {
		for _, row := range rows {
			if row.Enabled {
				bun.Reason = row.Reason
				break
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"runtimes": []pluginRuntime{native, bun}, "instances": rows})
}
