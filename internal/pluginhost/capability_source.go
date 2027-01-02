package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// CapabilitySource transfers a fresh, owned slice of approved candidates to
// each ApplyConfig. Omission revokes authorization. Return just the ID when
// preparation fails but the previous lease is still authorized. The source
// runs under lifecycle serialization, never under the snapshot lock.
type CapabilitySource func(context.Context, *config.Config) []CapabilityCandidate

// CapabilityCandidate describes one independently leased logical plugin.
// Artifact identifies the real backing artifact, SHA256 its hex digest.
// Release must promptly reject new calls and arrange draining of existing
// calls without blocking or re-entering lifecycle methods. It is called once
// even if this candidate is rejected before publication.
type CapabilityCandidate struct {
	ID       string
	Artifact string
	SHA256   string
	Priority int
	Plugin   pluginapi.Plugin
	Release  func()
}

// NewWithCapabilitySource adds an opt-in source to normal native discovery.
// An optional drain waits for asynchronous releases during shutdown, outside
// the snapshot lock and after all published leases have stopped admission.
func NewWithCapabilitySource(source CapabilitySource, drain func(context.Context)) *Host {
	h := New()
	h.source = source
	h.drainSource = drain
	return h
}

// ApplySourceChange prepares against the current runtime configuration under
// the ordinary apply lock. The caller may commit its durable selection only
// after native discovery and source preparation succeed, before any detach.
// The callback must not re-enter lifecycle methods or retain candidates.
func (h *Host) ApplySourceChange(ctx context.Context, commit func(*config.Config, []CapabilityCandidate, map[string]struct{}) error) error {
	change := sourceChange{commit: commit, err: fmt.Errorf("source change not prepared")}
	h.applyConfig(ctx, nil, &change)
	return change.err
}

type sourceChange struct {
	commit func(*config.Config, []CapabilityCandidate, map[string]struct{}) error
	err    error
}

type sourceLease struct {
	generation uint64
	digest     string
	release    func()
}

func releaseSources(leases []*sourceLease) {
	for _, lease := range leases {
		lease.release()
	}
}

func (record capabilityRecord) runtimeGeneration() uint64 {
	if record.source != nil {
		return record.source.generation
	}
	if record.loaded != nil {
		return record.loaded.runtimeGeneration
	}
	return 0
}

func (h *Host) runtimeIdentityLocked(id string) (uint64, string) {
	if source := h.sourced[id].source; source != nil {
		return source.generation, source.digest
	}
	if lp := h.loaded[id]; lp != nil {
		return lp.runtimeGeneration, lp.artifactSHA256
	}
	return 0, ""
}

// A native scan error must not keep an unauthorized source running. Iterate
// the immutable snapshot so detach can take Host.mu and release outside it.
func (h *Host) revokeUnselectedSources(ctx context.Context, candidates []CapabilityCandidate, cfg *config.Config) {
	if h.source == nil {
		return
	}
	for _, record := range h.Snapshot().records {
		if record.source == nil {
			continue
		}
		id := record.id
		item, configured := cfg.Plugins.Configs[id]
		approved := false
		if !configured || (item.Enabled != nil && *item.Enabled) {
			for _, candidate := range candidates {
				// Only explicit retention authorizes this generation. A
				// replacement may carry an entirely different local grant.
				if candidate.ID == id && candidate.Release == nil {
					approved = true
					break
				}
			}
		}
		if !approved {
			h.detachPlugin(ctx, id)
		}
	}
}

// Native discovery owns its IDs. Never feed a source identity to the native
// loader, even as a fallback, or include it in native file cleanup.
func (h *Host) prepareSources(ctx context.Context, candidates []CapabilityCandidate, selected map[string]struct{}, items map[string]runtimeItemConfig) map[string]int {
	if h.source == nil {
		return nil
	}
	for _, record := range h.Snapshot().records {
		if _, native := selected[record.id]; native && record.source != nil {
			h.detachPlugin(ctx, record.id)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	prepared := make(map[string]int, len(candidates))
	for i, candidate := range candidates {
		id := candidate.ID
		if _, native := selected[id]; native || !ValidatePluginID(id) {
			log.Warnf("pluginhost: rejected invalid or conflicting capability source ID %q", id)
			continue
		}
		if item, ok := items[id]; ok && !item.Enabled {
			continue
		}
		if _, duplicate := prepared[id]; duplicate {
			log.Warnf("pluginhost: duplicate capability source ID %q", id)
			prepared[id] = -1
			continue
		}
		prepared[id] = i
	}
	for id, index := range prepared {
		if index < 0 {
			delete(prepared, id)
			continue
		}
		// A removed native artifact may have left an active native client.
		h.mu.Lock()
		native := h.loaded[id] != nil || len(h.retired[id]) > 0 || h.loading[id] != nil
		h.mu.Unlock()
		if native {
			h.detachPlugin(ctx, id)
		}
		selected[id] = struct{}{}
	}
	return prepared
}

func (h *Host) publishSourcesLocked(records []capabilityRecord, prepared map[string]int, candidates []CapabilityCandidate) ([]capabilityRecord, []*sourceLease) {
	var retired []*sourceLease
	for id, index := range prepared {
		candidate := &candidates[index]
		previous, exists := h.sourced[id]
		digest, err := hex.DecodeString(candidate.SHA256)
		if h.isPluginFusedLocked(id) || candidate.Release == nil || strings.TrimSpace(candidate.Artifact) == "" || err != nil || len(digest) != sha256.Size || !validPlugin(candidate.Plugin) {
			if exists {
				records = append(records, previous)
			}
			continue
		}
		if exists {
			h.removePluginRuntimeStateLocked(id)
			retired = append(retired, previous.source)
		}
		generation := nextPluginRuntimeGeneration()
		plugin := candidate.Plugin
		plugin.Metadata = clonePluginMetadata(plugin.Metadata)
		// Identity checks in existing adapters use path + version. Include
		// the lease generation even for a reload of the identical artifact.
		record := capabilityRecord{
			id:               id,
			path:             fmt.Sprintf("%s#%s@%d", candidate.Artifact, id, generation),
			version:          strings.TrimSpace(plugin.Metadata.Version),
			priority:         candidate.Priority,
			configGeneration: generation,
			meta:             plugin.Metadata,
			plugin:           plugin,
			source:           &sourceLease{generation: generation, digest: strings.ToLower(candidate.SHA256), release: sync.OnceFunc(candidate.Release)},
		}
		candidate.Release = nil // ownership transferred to the published lease
		if h.sourced == nil {
			h.sourced = make(map[string]capabilityRecord, len(prepared))
		}
		h.sourced[id] = record
		records = append(records, record)
	}
	return records, retired
}
