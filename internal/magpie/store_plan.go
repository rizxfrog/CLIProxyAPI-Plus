package magpie

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	log "github.com/sirupsen/logrus"
)

type StoreRequest struct {
	Action   string `json:"action"`
	Instance string `json:"instance"`
	Source   string `json:"source"`
	Package  string `json:"package"`
	Version  string `json:"version"`
}

type StorePlan struct {
	ID        string    `json:"id"`
	Approval  string    `json:"approval"`
	Action    string    `json:"action"`
	Instance  string    `json:"instance"`
	Revision  uint64    `json:"revision"`
	ExpiresAt time.Time `json:"expires_at"`
	Next      Release   `json:"next"`
	Current   *Release  `json:"current,omitempty"`
	Changes   []string  `json:"changes"`
	Conflicts []string  `json:"conflicts"`
}

type pendingPlan struct {
	StorePlan
	owner, root, stage string
	generation         map[string]uint64
	enabled            bool
	switches           storeSwitches
	applied            uint64
	baseRevision       uint64
}

func (s *PluginStore) discard(id string, plan *pendingPlan) {
	delete(s.plans, id)
	if plan.stage != "" {
		discardTree(plan.stage)
	}
}

func discardTree(dir string) {
	if err := removeWork(dir); err != nil {
		log.Warn("magpie: cannot reclaim store workspace")
	}
}

func (s *PluginStore) expire() {
	now := s.now()
	for id, plan := range s.plans {
		if !now.Before(plan.ExpiresAt) {
			s.discard(id, plan)
		}
	}
}

// Use the same rooted traversal and byte order for approval and runtime copies.
// The input directory is never passed to Bun or used as the committed snapshot.
func (s *PluginStore) stage(ctx context.Context, p *storePolicy, src store.Source, request StoreRequest, g StoreGrant) (Release, string, error) {
	client := s.clientFor(p)
	d, err := client.Resolve(ctx, src, request.Package, request.Version)
	if err != nil {
		return Release{}, "", errStoreArtifact
	}
	work, err := os.MkdirTemp(filepath.Join(p.Root, "staging"), "preview-")
	if err != nil {
		return Release{}, "", errStoreUnavailable
	}
	defer discardTree(work)
	input := filepath.Join(work, "input")
	if os.Mkdir(input, 0700) != nil {
		return Release{}, "", errStoreUnavailable
	}
	fetch := client.Dependency
	if src.Type == "local" {
		fetch = nil
	}
	if d.Directory != "" {
		var raw packageScan
		if src.Type != "local" || src.Path != d.Directory || raw.tree(filepath.Dir(d.Directory), filepath.Base(d.Directory), input) != nil {
			return Release{}, "", errStoreArtifact
		}
		d.Directory = input
	}
	artifact, err := store.Materialize(ctx, d, request.Package, request.Version, input, fetch)
	if err != nil || ctx.Err() != nil {
		return Release{}, "", errStoreArtifact
	}
	// A read-only directory cannot change parents on all supported systems.
	// Freeze next to the final digest so promotion never requires chmod.
	staged, err := os.MkdirTemp(p.artifacts(), ".pending-")
	if err != nil {
		return Release{}, "", errStoreUnavailable
	}
	var scan packageScan
	if scan.tree(work, "input", staged) != nil {
		discardTree(staged)
		return Release{}, "", errStoreArtifact
	}
	r := Release{Source: src.ID, SourceIdentity: storeIdentity(src), Package: request.Package, Version: request.Version, Origin: d.Origin, Commit: d.Commit, Subdir: d.Subdir, Integrity: d.Integrity, Digest: fmt.Sprintf("%x", scan.digest.Sum(nil)), Entry: artifact.Entry, License: artifact.License, Providers: g.Providers, Permissions: g.permissions(), Dependencies: artifact.Dependencies, Platform: storePlatform, CredentialFormat: 1, Compatibility: "unverified"}
	return r, staged, nil
}

func storeGenerations(host *pluginhost.Host, id string) map[string]uint64 {
	out := make(map[string]uint64)
	for _, r := range host.RuntimeRegistrations() {
		if r.Source.Parent == id {
			out[r.ID] = r.Generation
		}
	}
	return out
}

func storeConflicts(cfg config.PluginsConfig, host *pluginhost.Host, state *storeState, id string, next Release) []string {
	conflicts := []string{}
	item, configured := cfg.Configs[id]
	_, installed := state.Installations[id]
	if configured && (!IsStoreInstance(item) || !installed && enabledStoreItem(cfg, id)) {
		conflicts = append(conflicts, "instance_in_use")
	}
	if pin, ok := state.Pins[next.pinKey()]; ok && pin != next.pin() {
		conflicts = append(conflicts, "version_changed")
	}
	ids := map[string]bool{id: true}
	claims := make(map[string]bool)
	for js, target := range next.Providers {
		claims[target] = true
		if len(next.Providers) > 1 {
			child := id + "." + js
			ids[child] = true
			if _, ok := cfg.Configs[child]; ok {
				conflicts = append(conflicts, "child_in_use:"+child)
			}
		}
	}
	for other, inst := range state.Installations {
		if other == id {
			continue
		}
		for _, target := range inst.Current.Providers {
			if claims[target] {
				conflicts = append(conflicts, "provider_in_use:"+target)
			}
		}
	}
	for _, r := range host.RuntimeRegistrations() {
		if r.Source.Parent == id && installed && IsStoreInstance(item) && !r.Fused {
			continue
		}
		if ids[r.ID] || claims[r.Source.Provider] {
			conflicts = append(conflicts, "runtime_in_use:"+r.ID)
		}
	}
	dir, err := config.ResolvePluginsDir(cfg.Dir)
	if err != nil {
		return append(conflicts, "native_discovery_failed")
	}
	files, err := pluginhost.DiscoverPluginFiles(dir)
	if err != nil {
		conflicts = append(conflicts, "native_discovery_failed")
	}
	for _, file := range files {
		if ids[file.ID] {
			conflicts = append(conflicts, "native_in_use:"+file.ID)
		}
	}
	slices.Sort(conflicts)
	return slices.Compact(conflicts)
}

func permissionChanges(old, next []string) []string {
	var diff []string
	for _, x := range old {
		if !slices.Contains(next, x) {
			diff = append(diff, "-"+x)
		}
	}
	for _, x := range next {
		if !slices.Contains(old, x) {
			diff = append(diff, "+"+x)
		}
	}
	return diff
}

// Neither a returned preview nor an applied installation may alias the
// immutable profile maps or a pending approval retained by the store.
func (r Release) clone() Release {
	r.Providers = maps.Clone(r.Providers)
	r.Permissions = slices.Clone(r.Permissions)
	r.Dependencies = slices.Clone(r.Dependencies)
	if r.Authorization != nil {
		a := *r.Authorization
		a.Operations = slices.Clone(a.Operations)
		r.Authorization = &a
	}
	return r
}

func (s *PluginStore) Preview(ctx context.Context, t StoreTarget, actor string, request StoreRequest) (*StorePlan, error) {
	if actor == "" || !policyID.MatchString(request.Instance) && !(s.managed != nil && request.Action == "install" && request.Instance == "") {
		return nil, errStoreInvalid
	}
	select {
	case s.previews <- struct{}{}:
		defer func() { <-s.previews }()
	default:
		return nil, errStoreConflict
	}
	p, err := s.policy()
	if err != nil {
		return nil, err
	}
	g, profile, err := s.selection(p, &request)
	if err != nil {
		return nil, err
	}
	state, err := p.read()
	if err != nil {
		return nil, err
	}
	cfg, host := t.Config(), t.Host
	id := request.Instance
	current, installed := state.Installations[id]
	plan := &pendingPlan{owner: actor, root: p.Root, generation: storeGenerations(host, id), enabled: enabledStoreItem(cfg, id)}
	plan.Action, plan.Instance, plan.Revision = request.Action, id, current.Revision
	plan.baseRevision = state.Revision
	plan.switches = runtimeSwitches(cfg)
	if installed {
		plan.Current = &current.Current
	}
	switch request.Action {
	case "install", "pin", "update":
		if (request.Action == "install") == installed {
			return nil, errStoreConflict
		}
		src, ok := p.source(request.Source)
		if !ok || !sourceEnabled(cfg, src) {
			return nil, errStoreDenied
		}
		plan.Next, plan.stage, err = s.stage(ctx, p, src, request, g)
		if err != nil {
			return nil, err
		}
		if profile != nil {
			plan.Next.Authorization = profile.authorization(plan.Next)
			if plan.Next.Authorization != nil {
				plan.Next.Compatibility = "reviewed"
			} else if slices.ContainsFunc(profile.Releases, func(t reviewedTree) bool { return t.Version == request.Version }) {
				discardTree(plan.stage)
				return nil, errStoreArtifact
			}
		}
		if id == "" || profile != nil && plan.Next.Authorization == nil {
			// Inspection does not reserve a plan, create an instance or trust
			// the package's own declarations as a source of permissions.
			plan.Next.Permissions = []string{}
			plan.Next.Providers = map[string]string{}
			plan.Conflicts = []string{"unverified_release"}
		}
	case "rollback":
		prev := current.Previous
		if prev == nil || request.Source != "" && request.Source != prev.Source || request.Package != "" && request.Package != prev.Package || request.Version != "" && request.Version != prev.Version {
			return nil, errStoreConflict
		}
		plan.Next = *prev
	default:
		return nil, errStoreInvalid
	}
	next := plan.Next
	if len(plan.Conflicts) == 0 {
		plan.Conflicts = storeConflicts(cfg, host, state, id, next)
		if t.accountConflict(id, next) {
			plan.Conflicts = append(plan.Conflicts, "account_in_use")
		}
		if m, ok := p.authorize(id, next); !ok {
			plan.Conflicts = append(plan.Conflicts, "local_approval_required")
		} else if request.Action == "rollback" && verifyPackage(p.artifacts(), next.Digest, "", m.approved) != nil {
			return nil, errStoreArtifact
		}
	}
	old := current.Current
	plan.Changes = permissionChanges(old.Permissions, next.Permissions)
	if installed {
		if old.Source != next.Source || old.Origin != next.Origin || old.SourceIdentity != next.SourceIdentity {
			plan.Changes = append(plan.Changes, "source_changed")
		}
		if a, b := old.Authorization, next.Authorization; a != nil && b != nil {
			plan.Changes = append(plan.Changes, permissionChanges(a.Operations, b.Operations)...)
		} else if a != b && len(plan.Conflicts) == 0 {
			plan.Conflicts = append(plan.Conflicts, "authority_changed")
		}
		if !maps.Equal(old.Providers, next.Providers) {
			plan.Changes = append(plan.Changes, "providers_changed")
		}
		if old.Package != next.Package || old.CredentialFormat != next.CredentialFormat {
			plan.Conflicts = append(plan.Conflicts, "credential_format_changed")
		}
		if old.Source != next.Source && old.Version == next.Version && old.Digest != next.Digest {
			plan.Conflicts = append(plan.Conflicts, "version_changed")
		}
	}
	plan.ID, plan.Approval = rand.Text(), rand.Text()
	plan.ExpiresAt = s.now().Add(10 * time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if len(plan.Conflicts) > 0 || ctx.Err() != nil || len(s.plans) >= 32 {
		s.discard(plan.ID, plan)
		if len(plan.Conflicts) == 0 {
			return nil, errStoreConflict
		}
		plan.Approval = ""
		auditStore(actor, "preview", "blocked", id, plan.Next, plan.Changes)
		return &plan.StorePlan, nil
	}
	s.plans[plan.ID] = plan
	out := plan.StorePlan
	out.Next = plan.Next.clone()
	if plan.Current != nil {
		prev := plan.Current.clone()
		out.Current = &prev
	}
	out.Changes = slices.Clone(plan.Changes)
	return &out, nil
}

// Never log the deterministic fingerprint of a management key and IP.
var auditSalt = rand.Text()

func storeActor(actor string) string {
	tag := sha256.Sum256([]byte(auditSalt + actor))
	return fmt.Sprintf("%x", tag[:12])
}

func auditStore(actor, action, outcome, instance string, r Release, changes []string) {
	log.WithFields(log.Fields{"actor": storeActor(actor), "action": action, "result": outcome, "instance": instance, "source": r.Source, "package": r.Package, "origin": r.Origin, "version": r.Version, "digest": r.Digest, "changes": strings.Join(changes, ",")}).Info("magpie: store transaction")
}
