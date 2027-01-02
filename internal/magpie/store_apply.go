package magpie

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Only the bridge invoked by this serialized host apply sees the candidate.
// Other readers, including restart supervisors, see the committed lock.
type storeChangeKey struct{}
type storeChange struct {
	root, instance string
	next           Release
	drainDigest    string
}

// StoreTarget supplies current configuration, the ordinary disabled-instance
// switch writer and the existing model registration pass after a live change.
type StoreTarget struct {
	Host      *pluginhost.Host
	Accounts  *coreauth.Manager
	Config    func() config.PluginsConfig
	Configure func(instance string, install bool) error
	Refresh   func(context.Context)
}

// A disabled or previously uninstalled provider may still own credentials.
// Never move those accounts to a new package or a different logical child.
func (t StoreTarget) accountConflict(id string, r Release) bool {
	if t.Accounts == nil || r.Authorization == nil {
		return false
	}
	owner := instance{id: id, approved: approval{Providers: r.Providers}}
	for js, provider := range r.Providers {
		for _, key := range t.Accounts.IDsByProvider(provider) {
			a, ok := t.Accounts.GetByID(key)
			if !ok {
				continue
			}
			instanceID, pkg := a.Metadata["magpie_instance"], a.Metadata["magpie_package"]
			if raw, ok := a.Metadata["magpie"].(map[string]any); ok && instanceID == nil && pkg == nil {
				instanceID, pkg = raw["instance"], raw["package"]
			}
			if instanceID != owner.logicalID(js) || pkg != r.Package {
				return true
			}
		}
	}
	return false
}

func (p *storePolicy) promote(plan *pendingPlan, a approval) error {
	root := p.artifacts()
	dest := filepath.Join(root, a.SHA256)
	if plan.stage != "" {
		if verifyPackage(root, filepath.Base(plan.stage), "", a) != nil {
			return errStoreArtifact
		}
		if _, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
			if err = os.Rename(plan.stage, dest); err != nil {
				return errStoreUnavailable
			}
		} else {
			discardTree(plan.stage)
		}
		plan.stage = ""
	}
	if verifyPackage(root, a.SHA256, "", a) != nil {
		return errStoreArtifact
	}
	return nil
}

// Runtime workers use private copies. Never remove a tree still pinned by
// another instance or rollback slot, and never traverse paths from a manifest.
func (p *storePolicy) collect(state *storeState, digest string) {
	if !policyDigest.MatchString(digest) {
		return
	}
	for _, item := range state.Installations {
		if item.Current.Digest == digest || item.Previous != nil && item.Previous.Digest == digest {
			return
		}
	}
	discardTree(filepath.Join(p.artifacts(), digest))
}

func (s *PluginStore) Apply(ctx context.Context, t StoreTarget, actor, id, approvalID string) (result Installation, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	plan := s.plans[id]
	if plan == nil {
		return result, errStoreExpired
	}
	if actor == "" || actor != plan.owner || approvalID != plan.Approval {
		return result, errStoreDenied
	}
	defer func() {
		outcome := "applied"
		if err != nil {
			outcome = err.Error()
			s.discard(id, plan)
		}
		auditStore(actor, plan.Action, outcome, plan.Instance, plan.Next, plan.Changes)
	}()
	p, err := s.policy()
	if err != nil || p.Root != plan.root {
		return result, errStoreDenied
	}
	state, err := p.read()
	if err != nil {
		return result, err
	}
	cfg := t.Config()
	instance := plan.Instance
	current := state.Installations[instance]
	if plan.applied != 0 && current.Revision == plan.applied {
		return installationStatus(current, cfg, t.Host.RuntimeRegistrations()), nil
	}
	if current.Revision != plan.Revision || plan.Revision == 0 && state.Revision != plan.baseRevision || plan.enabled != enabledStoreItem(cfg, instance) || !maps.Equal(plan.generation, storeGenerations(t.Host, instance)) || len(storeConflicts(cfg, t.Host, state, instance, plan.Next)) != 0 {
		return result, errStoreConflict
	}
	if s.managed != nil && plan.switches != runtimeSwitches(cfg) || t.accountConflict(instance, plan.Next) {
		return result, errStoreConflict
	}
	src, _ := p.source(plan.Next.Source)
	m, ok := p.authorize(instance, plan.Next)
	if !ok || plan.Action != "rollback" && !sourceEnabled(cfg, src) {
		return result, errStoreDenied
	}
	if err = p.promote(plan, m.approved); err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			p.collect(state, plan.Next.Digest)
		}
	}()
	next := Installation{Instance: instance, Revision: state.Revision + 1, Current: plan.Next, Previous: plan.Current}
	if next.Current.Authorization != nil {
		a := *next.Current.Authorization
		a.Actor, a.ApprovedAt = storeActor(actor), s.now().UTC().Format(time.RFC3339Nano)
		next.Current.Authorization = &a
	}
	if current.Current.Digest == next.Current.Digest {
		next.Previous = current.Previous
	}
	commit := func() error {
		// The deployment file may have changed during candidate preparation.
		latest, e := s.policy()
		if e != nil || latest.Root != p.Root {
			return errStoreDenied
		}
		if _, allowed := latest.authorize(instance, plan.Next); !allowed {
			return errStoreDenied
		}
		active := t.Config()
		if !IsStoreInstance(active.Configs[instance]) || enabledStoreItem(active, instance) != plan.enabled || active.Enabled != cfg.Enabled || active.Runtimes.Bun != cfg.Runtimes.Bun || t.accountConflict(instance, plan.Next) {
			return errStoreConflict
		}
		if plan.Action != "rollback" && !sourceEnabled(active, src) {
			return errStoreDenied
		}
		if err := ctx.Err(); err != nil {
			return errStoreConflict
		}
		if !s.now().Before(plan.ExpiresAt) {
			return errStoreExpired
		}
		fresh, e := p.read()
		if e != nil || fresh.Revision != state.Revision {
			return errStoreConflict
		}
		fresh.Revision = next.Revision
		fresh.Pins[next.Current.pinKey()] = next.Current.pin()
		fresh.Installations[instance] = next
		if e = p.save(fresh); e != nil {
			return e
		}
		state = fresh
		return nil
	}
	live := cfg.Enabled && cfg.Runtimes.Bun.Enabled && plan.enabled
	if live {
		change := &storeChange{instance: instance, root: p.Root, next: next.Current}
		if _, allowed := p.authorize(instance, current.Current); allowed && current.Current.SourceIdentity == next.Current.SourceIdentity {
			change.drainDigest = current.Current.Digest
		}
		err = t.Host.ApplySourceChange(context.WithValue(ctx, storeChangeKey{}, change), func(active *config.Config, candidates []pluginhost.CapabilityCandidate, native map[string]struct{}) error {
			if active.Home.Enabled || !active.Plugins.Runtimes.Bun.Enabled || !enabledStoreItem(active.Plugins, instance) || !maps.Equal(plan.generation, storeGenerations(t.Host, instance)) {
				return errStoreConflict
			}
			for js := range next.Current.Providers {
				child := m.logicalID(js)
				if _, collision := native[child]; collision || t.Host.IsPluginFused(child) {
					return errStoreConflict
				}
				ready := false
				for _, candidate := range candidates {
					if candidate.ID != child {
						continue
					}
					if candidate.Release == nil {
						ready = current.Current.Digest == next.Current.Digest && plan.generation[child] != 0
						continue
					}
					l, valid := candidate.Plugin.Capabilities.ModelRegistrar.(*lease)
					ready = valid && l.instance == instance && l.SourceStatus().Ready && candidate.SHA256 == next.Current.Digest
				}
				if !ready {
					return errStoreCandidate
				}
			}
			return commit()
		})
		if err != nil {
			switch err {
			case errStoreConflict, errStoreExpired, errStoreDenied, errStoreUnavailable:
				return result, err
			}
			return result, errStoreCandidate
		}
		if t.Refresh != nil {
			t.Refresh(context.WithoutCancel(ctx))
		}
	} else {
		if len(plan.generation) > 0 {
			return result, errStoreConflict
		}
		_, configured := cfg.Configs[instance]
		if !configured && t.Configure(instance, true) != nil {
			return result, errStoreUnavailable
		}
		if err = commit(); err != nil {
			if !configured {
				_ = t.Configure(instance, false)
			}
			return result, err
		}
	}
	plan.applied = next.Revision
	if current.Previous != nil {
		p.collect(state, current.Previous.Digest)
	}
	next.Current = next.Current.clone()
	return installationStatus(next, t.Config(), t.Host.RuntimeRegistrations()), nil
}

func (s *PluginStore) Uninstall(t StoreTarget, actor, id string, revision uint64) (err error) {
	if actor == "" || !policyID.MatchString(id) || revision == 0 {
		return errStoreInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.policy()
	if err != nil {
		return err
	}
	state, err := p.read()
	if err != nil {
		return err
	}
	item, ok := state.Installations[id]
	if !ok || revision != item.Revision {
		return errStoreConflict
	}
	defer func() {
		result := "removed"
		if err != nil {
			result = err.Error()
		}
		auditStore(actor, "uninstall", result, id, item.Current, permissionChanges(item.Current.Permissions, nil))
	}()
	// Remove admission first. A failed lock write leaves a disabled, recoverable
	// installation; retrying never touches credentials or the external source.
	if cfg, exists := t.Config().Configs[id]; exists && IsStoreInstance(cfg) {
		if t.Configure(id, false) != nil {
			return errStoreUnavailable
		}
	}
	if len(storeGenerations(t.Host, id)) != 0 {
		return errStoreConflict
	}
	delete(state.Installations, id)
	state.Revision++
	if err = p.save(state); err != nil {
		return err
	}
	p.collect(state, item.Current.Digest)
	if item.Previous != nil {
		p.collect(state, item.Previous.Digest)
	}
	return nil
}
