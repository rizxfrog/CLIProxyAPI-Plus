// Package magpie binds explicitly approved local provider packages to the
// typed plugin host. Account operations are separate from inference.
package magpie

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const policyEnv = "CLIPROXY_BUN_POLICY"

// The wire projection intentionally contains no host config, secrets, policy
// path, native plugin subtree or membership information for other groups.
type packageSpec struct {
	ID        string            `json:"id"`
	Dir       string            `json:"dir"`
	Version   string            `json:"version"`
	Providers map[string]string `json:"providers"`
	Options   map[string]any    `json:"options"`
	Locked    bool              `json:"locked,omitempty"`
	Profile   string            `json:"profile,omitempty"`
}

type descriptor struct {
	ID           string                         `json:"id"`
	Providers    map[string][]string            `json:"providers"`
	Capabilities map[string]accountCapabilities `json:"capabilities,omitempty"`
}

type instance struct {
	id           string
	priority     int
	approved     approval
	storePackage string
}

func (i instance) logicalID(js string) string {
	if len(i.approved.Providers) == 1 {
		return i.id
	}
	return i.id + "." + js
}

type groupPlan struct {
	executable, root, name string
	members                []instance
}

// A changed local grant is a revocation, not a failed hot reload. Only fall
// back when every member of the old shared process is still authorized.
func (p groupPlan) permits(old groupPlan) bool {
	if p.name != old.name || p.root != old.root || p.executable != old.executable {
		return false
	}
	for _, prev := range old.members {
		if !slices.ContainsFunc(p.members, func(next instance) bool { return next.id == prev.id && reflect.DeepEqual(next.approved, prev.approved) }) {
			return false
		}
	}
	return true
}

type bridge struct {
	deployment
	mu     sync.Mutex // protects membership and leases, never held for I/O
	groups map[*group]struct{}
}

func (b *bridge) candidates(ctx context.Context, cfg *config.Config) []pluginhost.CapabilityCandidate {
	if cfg == nil || cfg.Home.Enabled || !cfg.Plugins.Enabled || !cfg.Plugins.Runtimes.Bun.Enabled {
		return nil
	}
	change, _ := ctx.Value(storeChangeKey{}).(*storeChange)
	plans, err := b.plans(cfg.Plugins, change)
	if err != nil {
		log.WithError(err).Warn("magpie: local runtime authorization rejected")
		return nil
	}
	var out []pluginhost.CapabilityCandidate
	for _, name := range slices.Sorted(maps.Keys(plans)) {
		if ctx.Err() != nil {
			break
		}
		plan := plans[name]
		if candidates, ok := b.reuse(plan, false); ok {
			out = append(out, candidates...)
			continue
		}
		g, errStart := prepareGroup(ctx, b, plan)
		if errStart != nil {
			log.WithField("group", name).WithError(errStart).Warn("magpie: group not ready")
			retained, _ := b.reuse(plan, true)
			out = append(out, retained...)
			continue
		}
		if change != nil && plan.name == "store:"+change.instance {
			g.drainDigest = change.drainDigest
		}
		b.mu.Lock()
		if b.groups == nil {
			b.groups = make(map[*group]struct{})
		}
		b.groups[g] = struct{}{}
		out = append(out, g.candidatesLocked()...)
		b.mu.Unlock()
		go g.supervise()
	}
	return out
}

// Apply and shutdown are serialized by Host. A canceled shutdown may return
// before Wait; the supervisors still own and reclaim their workspaces.
func (b *bridge) drain(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		b.mu.Lock()
		var done <-chan struct{}
		for g := range b.groups {
			done = g.cleaned
			break
		}
		b.mu.Unlock()
		if done == nil {
			return
		}
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

func (b *bridge) reuse(plan groupPlan, fallback bool) ([]pluginhost.CapabilityCandidate, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for g := range b.groups {
		if g.plan.name != plan.name || g.failed || len(g.leases) == 0 {
			continue
		}
		if reflect.DeepEqual(g.plan, plan) || (fallback && plan.permits(g.plan)) {
			return g.candidatesLocked(), true
		}
	}
	return nil, false
}

func (b *bridge) plans(c config.PluginsConfig, change *storeChange) (map[string]groupPlan, error) {
	var ids []string
	for id, item := range c.Configs {
		if item.Enabled != nil && *item.Enabled && item.ExternalRuntime() {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	p, err := b.load()
	if err != nil {
		return nil, err
	}
	r := c.Runtimes.Bun
	if r.Isolation != "" && r.Isolation != "trust-group" || r.Network != "" && r.Network != "host-http" || r.PackageRoot != "" && r.PackageRoot != p.PackageRoot {
		return nil, errors.New("unsupported runtime or package root not approved")
	}
	if r.Executable != "" && r.Executable != p.requestedExecutable && r.Executable != p.Executable {
		return nil, errors.New("executable not approved")
	}
	slices.Sort(ids)
	plans := make(map[string]groupPlan)
	claimed := make(map[string]string)
	rejected := make(map[string]bool)
	var locks *storeState
	for _, id := range ids {
		item := c.Configs[id]
		m := instance{id: id, priority: item.Priority}
		root := p.PackageRoot
		if IsStoreInstance(item) {
			if p.Store == nil {
				continue
			}
			if locks == nil {
				locks, err = p.Store.read()
				if err != nil {
					log.Warn("magpie: installation lock unavailable")
					continue
				}
			}
			release := locks.Installations[id].Current
			if change != nil && change.instance == id && change.root == p.Store.Root {
				release = change.next
			}
			var ok bool
			m, ok = p.Store.authorize(id, release)
			if !ok {
				continue
			}
			m.priority = item.Priority
			root = p.Store.artifacts()
		} else {
			var requested struct {
				Package   string            `yaml:"package"`
				Version   string            `yaml:"version"`
				Group     string            `yaml:"trust-group"`
				Providers map[string]string `yaml:"providers"`
				Options   map[string]any    `yaml:"options"`
			}
			a, ok := p.Instances[id]
			if !ok || item.Raw.Decode(&requested) != nil || a.Package != requested.Package || a.Version != requested.Version || a.Group != requested.Group || !maps.Equal(a.Providers, requested.Providers) || !sameOptions(a.Options, requested.Options) {
				log.WithField("instance", id).Warn("magpie: instance does not match local approval")
				continue
			}
			m.approved = a
		}
		a := m.approved
		for js, target := range a.Providers {
			child := m.logicalID(js)
			_, configured := c.Configs[child]
			if !strings.HasPrefix(target, "magpie-") || !pluginhost.ValidatePluginID(child) || (child != id && configured) {
				rejected[a.Group] = true
			}
			if prev, exists := claimed[target]; exists {
				rejected[prev] = true
				rejected[a.Group] = true
			}
			claimed[target] = a.Group
		}
		plan := plans[a.Group]
		plan.name, plan.executable, plan.root = a.Group, p.Executable, root
		plan.members = append(plan.members, m)
		plans[a.Group] = plan
	}
	for group := range rejected {
		delete(plans, group)
		log.WithField("group", group).Warn("magpie: provider mapping or logical ID conflict")
	}
	return plans, nil
}

func sameOptions(a, b map[string]any) bool {
	return len(a) == 0 && len(b) == 0 || reflect.DeepEqual(a, b)
}

// A lease pins exactly one authorized provider. A re-application with the
// same plan returns the ID-only retention contract rather than replacing it.
type lease struct {
	group                                   *group
	id, instance, js, provider, packageName string
	caps                                    accountCapabilities
	origins                                 []string
	reserved                                []string
	profile                                 string
	accounts                                *accountState
	execution                               *executionApproval
	streams                                 *streamAuthority
}

func (g *group) candidatesLocked() []pluginhost.CapabilityCandidate {
	var candidates []pluginhost.CapabilityCandidate
	for i, m := range g.plan.members {
		for _, js := range slices.Sorted(maps.Keys(m.approved.Providers)) {
			id := m.logicalID(js)
			if g.leases[id] != nil {
				candidates = append(candidates, pluginhost.CapabilityCandidate{ID: id})
				continue
			}
			l := &lease{group: g, id: id, instance: m.id, js: js, provider: m.approved.Providers[js], packageName: m.approved.Package}
			if m.storePackage != "" {
				l.packageName = m.storePackage
			}
			caps := pluginapi.Capabilities{ModelRegistrar: l}
			if a := m.approved; a.Accounts {
				l.caps = g.capabilities[m.id][js]
				if a.operations != nil {
					l.caps.Usage = l.caps.Usage && slices.Contains(a.operations, "quota")
					l.caps.Models = l.caps.Models && slices.Contains(a.operations, "models")
				}
				if l.caps.Auth {
					l.origins = a.Origins
					l.profile, l.reserved = a.profile, a.reserved
					if a.providerOrigins != nil {
						l.origins = a.providerOrigins[js]
					}
					l.accounts = newAccountState(g.ctx)
					caps.AuthProvider = l
					if l.caps.Usage {
						caps.QuotaProvider = l
					}
					if l.caps.Models {
						caps.ModelProvider = l
						if policy, approved := a.Execution[js]; approved && l.caps.Loader {
							l.execution = &policy
							l.streams = g.streamAuthorityLocked(id)
							caps.Executor = l
							caps.ExecutorModelScope = pluginapi.ExecutorModelScopeOAuth
							caps.ExecutorInputFormats = policy.formats()
							caps.ExecutorOutputFormats = caps.ExecutorInputFormats
						}
					}
				}
			}
			g.leases[id] = l
			candidates = append(candidates, pluginhost.CapabilityCandidate{
				ID: id, Artifact: g.specs[i].Dir, SHA256: m.approved.SHA256, Priority: m.priority, Release: l.release,
				Plugin: pluginapi.Plugin{Metadata: pluginapi.Metadata{Name: id, Version: m.approved.Version, Author: g.metadata[i].author, GitHubRepository: g.metadata[i].repository}, Capabilities: caps},
			})
		}
	}
	return candidates
}

func (l *lease) RegisterModels(ctx context.Context, _ pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	var result pluginapi.ModelRegistrationResponse
	g := l.group
	g.bridge.mu.Lock()
	if g.leases[l.id] != l || g.proc == nil {
		g.bridge.mu.Unlock()
		return result, errProcessUnavailable
	}
	p := g.proc
	g.inflight++
	g.bridge.mu.Unlock()
	defer g.finishCall()
	d, err := p.describe(ctx, l.instance)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, errProcessUnavailable) {
			return result, err
		}
		return result, fmt.Errorf("%w: %w", errProcessUnavailable, err)
	}
	ids, ok := d.Providers[l.js]
	if !ok || d.ID != l.instance {
		return result, errProcessUnavailable
	}
	result.Provider = l.provider
	for _, id := range ids {
		result.Models = append(result.Models, pluginapi.ModelInfo{ID: id})
	}
	return result, nil
}
