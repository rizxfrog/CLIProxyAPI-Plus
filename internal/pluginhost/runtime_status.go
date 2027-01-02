package pluginhost

// SourceStatus is opt-in, host-owned metadata. It must never contain package
// options, filesystem locations, credential identifiers or plugin diagnostics.
type SourceStatus struct {
	Runtime, Version, Parent, Package, Provider, JSProvider string
	Ready                                                   bool
	Reason                                                  string
	Capabilities, Limitations                               []string
	Metrics                                                 map[string]uint64
}

type RuntimeRegistration struct {
	ID, Version, Digest string
	Generation          uint64
	Fused               bool
	Source              SourceStatus
}

// RuntimeRegistrations reads the publication identity without invoking native
// metadata callbacks or discovering files. Only in-process capability sources
// may contribute health, and never while the snapshot lock is held.
func (h *Host) RuntimeRegistrations() []RuntimeRegistration {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	records := h.activeRecordsFromSnapshotLocked(h.Snapshot())
	out := make([]RuntimeRegistration, len(records))
	for i, r := range records {
		out[i] = RuntimeRegistration{ID: r.id, Version: r.version, Generation: r.runtimeGeneration(), Fused: h.isPluginFusedLocked(r.id)}
		if r.source != nil {
			out[i].Digest = r.source.digest
		}
	}
	h.mu.Unlock()
	for i, r := range records {
		out[i].Source = r.sourceStatus()
	}
	return out
}

func (r capabilityRecord) sourceStatus() SourceStatus {
	if r.source != nil {
		if reporter, ok := r.plugin.Capabilities.ModelRegistrar.(interface{ SourceStatus() SourceStatus }); ok {
			return reporter.SourceStatus()
		}
	}
	return SourceStatus{}
}
