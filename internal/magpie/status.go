package magpie

import (
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

// ConfiguredPackage projects only syntactically valid labels. An inactive
// configuration is not evidence for a digest, provider or capability.
func ConfiguredPackage(item config.PluginInstanceConfig) (string, string) {
	var spec struct {
		Package string `yaml:"package"`
		Version string `yaml:"version"`
	}
	if item.Raw.Decode(&spec) != nil || !policyID.MatchString(spec.Package) || len(spec.Version) > 128 || !policyVersion.MatchString(spec.Version) {
		return "", ""
	}
	return spec.Package, spec.Version
}

// Counters belong to one process, never one credential or request. A restart
// starts a new window; consumers identify it by generation and restart count.
type processMetrics struct {
	frames, bytes, creditNanos                            atomic.Uint64
	queuePeak, rejected, canceled, denied, rejectedWrites atomic.Uint64
	callbacks                                             atomic.Int64
}

func (l *lease) SourceStatus() pluginhost.SourceStatus {
	g := l.group
	s := pluginhost.SourceStatus{Runtime: "bun", Parent: l.instance, Package: l.packageName, Provider: l.provider, JSProvider: l.js, Capabilities: []string{"catalog"}, Limitations: []string{"trusted_code"}}
	if l.accounts != nil {
		s.Capabilities = append(s.Capabilities, "accounts")
		if l.caps.Import {
			s.Capabilities = append(s.Capabilities, "import")
		}
		if l.caps.Refresh {
			s.Capabilities = append(s.Capabilities, "refresh")
		}
		if l.caps.Models {
			s.Capabilities = append(s.Capabilities, "models")
		}
		if l.caps.Usage {
			s.Capabilities = append(s.Capabilities, "quota")
		}
	} else {
		s.Limitations = append(s.Limitations, "no_accounts")
	}
	if l.execution != nil {
		s.Capabilities = append(s.Capabilities, "execution")
		s.Limitations = append(s.Limitations, "unsigned_json")
	} else {
		s.Limitations = append(s.Limitations, "no_execution")
	}
	g.bridge.mu.Lock()
	p, failed, current, restarts := g.proc, g.failed, g.leases[l.id] == l, g.restarts
	g.bridge.mu.Unlock()
	s.Metrics = map[string]uint64{"restarts": restarts}
	switch {
	case !current:
		s.Reason = "retired"
	case failed:
		s.Reason = "failed"
	case p == nil:
		s.Reason = "restarting"
	default:
		select {
		case <-p.done:
			s.Reason = "restarting"
			return s
		default:
		}
		s.Ready = true
		s.Version = p.version
		m := &p.metrics
		s.Metrics["active_rpc"] = uint64(len(p.local) + len(p.accounts) + len(p.cleanup) + len(p.streams.slots))
		s.Metrics["active_streams"] = uint64(len(p.streams.slots))
		s.Metrics["callbacks"] = uint64(m.callbacks.Load())
		s.Metrics["queue_peak"] = m.queuePeak.Load()
		s.Metrics["frames"] = m.frames.Load()
		s.Metrics["bytes"] = m.bytes.Load()
		s.Metrics["credit_wait_ns"] = m.creditNanos.Load()
		s.Metrics["frame_rejections"] = m.rejected.Load()
		s.Metrics["cancellations"] = m.canceled.Load()
		s.Metrics["write_rejections"] = m.rejectedWrites.Load()
		s.Metrics["denials"] = m.denied.Load()
	}
	return s
}
