package auth

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Only a live adapter for the account's own source may receive its opaque grant.
// Provider names and persisted metadata are not execution authority.
type pluginAccountExecutor interface {
	ProviderExecutor
	AllowsPluginAccount(*Auth) bool
}

// PluginGrantLineage identifies the initial opaque grant for a registration.
// Manager renewals and approved inference writes retain its catalog while the
// new revision is discovered. Reauthorization starts a new lineage.
func PluginGrantLineage(a *Auth) string {
	if a != nil && a.pluginGrantLineage != "" {
		return a.pluginGrantLineage
	}
	return magpieRevision(a)
}

func pluginExecutionEnabled(a *Auth) bool {
	return !isAuthDisabled(a) && !a.RequiresSignIn && a.Metadata["magpie_execution"] == true &&
		strings.EqualFold(a.Attributes[AttributePluginOwned], "true") && !IsPluginVirtualAuth(a) && validMagpieGrant(a)
}

func samePluginOwner(a, b *Auth) bool {
	return a.ID == b.ID && a.Provider == b.Provider &&
		authMetadataString(a, "magpie_instance") == authMetadataString(b, "magpie_instance") &&
		authMetadataString(a, "magpie_package") == authMetadataString(b, "magpie_package") &&
		authMetadataString(a, "account_id") == authMetadataString(b, "account_id")
}

func pluginExecutionDenied() error {
	return NewRequestScopedError("plugin account execution unavailable", http.StatusForbidden)
}

// Snapshot the registration at dispatch and check it again before every
// callback. Never call into a host adapter while holding the manager lock.
func (m *Manager) pluginExecutionRevision(executor ProviderExecutor, a *Auth) uint64 {
	owner, ok := executor.(pluginAccountExecutor)
	if !ok || !m.localExecutionAllowed() || !pluginExecutionEnabled(a) || !owner.AllowsPluginAccount(a) {
		return 0
	}
	key := strings.ToLower(a.Provider)
	m.mu.RLock()
	defer m.mu.RUnlock()
	live := m.auths[a.ID]
	if !sameExecutor(m.executors[key], executor) || !pluginExecutionEnabled(live) ||
		!samePluginGrant(live, a) || !samePluginOwner(live, a) {
		return 0
	}
	return m.executorRevisions[key]
}

type pluginExecutionKey struct{}

type pluginExecution struct {
	attempt      context.Context
	manager      *Manager
	executor     ProviderExecutor
	revision     uint64
	active       *atomic.Pointer[Auth]
	route, model string
}

// Account routes always include the provider namespace, optionally preceded
// by the operator's prefix. Static catalogs without source IDs are not grants.
func pluginRouteAllowed(a *Auth, id, source string) bool {
	if !pluginExecutionEnabled(a) || strings.TrimSpace(source) == "" {
		return false
	}
	namespace := a.Provider + "/"
	if strings.HasPrefix(id, namespace) {
		return true
	}
	prefix := strings.TrimSpace(a.Prefix)
	return prefix != "" && strings.HasPrefix(id, prefix+"/"+namespace)
}

func (m *Manager) bindPluginExecution(ctx context.Context, executor ProviderExecutor, a *Auth, route string, req *cliproxyexecutor.Request, active *atomic.Pointer[Auth]) (context.Context, error) {
	revision := m.pluginExecutionRevision(executor, a)
	if revision == 0 || ctx.Err() != nil {
		return nil, pluginExecutionDenied()
	}
	exact, fallback := PublishedModelCandidates(a.Provider, route)
	info := registry.GetGlobalRegistry().LookupClientModelInfo(a.ID, exact, fallback)
	model := req.Model
	if info == nil || !pluginRouteAllowed(a, info.ID, info.SourceModelID) || PublishedExecutionModel(info.SourceModelID, info.OAuthAliasSource, route) != model {
		return nil, pluginExecutionDenied()
	}
	metadata := make(map[string]any, len(req.Metadata)+1)
	maps.Copy(metadata, req.Metadata)
	metadata[resolvedPluginModelInfoMetadataKey] = info
	req.Metadata = metadata
	if active == nil {
		// Token counting is read-only.
		return ctx, nil
	}
	// Keep a private snapshot independent of the executor's mutable argument.
	active.Store(a.Clone())
	binding := &pluginExecution{attempt: ctx, manager: m, executor: executor, revision: revision, active: active, route: route, model: model}
	return context.WithValue(ctx, pluginExecutionKey{}, binding), nil
}

func (p *pluginExecution) current(a *Auth) bool {
	if p.attempt.Err() != nil || p.manager.pluginExecutionRevision(p.executor, a) != p.revision {
		return false
	}
	route := publishedModelRouteForAuth(registry.GetGlobalRegistry(), a, p.route)
	return route.SourceModelID != "" && PublishedExecutionModel(route.SourceModelID, route.OAuthAliasSource, p.route) == p.model
}

// PluginExecutionCurrent reports whether the caller still owns the selected
// local inference attempt, including any grant successfully committed by it.
func PluginExecutionCurrent(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	p, _ := ctx.Value(pluginExecutionKey{}).(*pluginExecution)
	return p != nil && p.current(p.active.Load())
}

// CommitPluginExecutionAuth persists a host-validated, non-rotating OAuth
// update for this inference attempt only. Login, refresh and API key replacement
// remain separate operations. The caller cannot change host policy or paths.
func CommitPluginExecutionAuth(ctx context.Context, next *Auth) error {
	if ctx == nil || !pluginExecutionEnabled(next) || next.FileName != next.ID || next.AuthKind() != AuthKindOAuth || next.Metadata["magpie_rotating"] == true {
		return ErrPluginAuthConflict
	}
	p, _ := ctx.Value(pluginExecutionKey{}).(*pluginExecution)
	if p == nil {
		return ErrPluginAuthConflict
	}
	base := p.active.Load()
	if !samePluginOwner(base, next) || base.AuthKind() != AuthKindOAuth || base.Metadata["magpie_rotating"] == true ||
		magpieRevision(base) == magpieRevision(next) || sameOptionalInterface(base.Storage, next.Storage) || !p.current(base) {
		return ErrPluginAuthConflict
	}
	// Do not pass the attempt's write capability to stores or lifecycle hooks.
	ctx = WithoutSkipPersist(context.WithValue(ctx, pluginExecutionKey{}, nil))
	m := p.manager
	releaseRefresh, err := m.lockRefreshContext(ctx, base.ID)
	if err != nil {
		return err
	}
	defer releaseRefresh()
	release, err := m.lockAuthMutationContext(ctx, base.ID)
	if err != nil {
		return err
	}
	defer release()
	current := func() bool { return p.current(base) }
	candidate, ok := m.GetByID(base.ID)
	if !ok || !current() || candidate.Metadata["magpie_rotating"] == true {
		return ErrPluginAuthConflict
	}
	candidate.Storage = next.Storage
	candidate.Metadata["magpie_revision"] = magpieRevision(next)
	if expiry, exists := next.Metadata["expired"]; exists {
		candidate.Metadata["expired"] = expiry
	} else {
		delete(candidate.Metadata, "expired")
	}
	committed, changed, _, cooldown, err := m.updateInternalLockedWithOptions(ctx, base, candidate, updateModePrepare, true, current)
	if err != nil {
		return err
	}
	if !changed {
		return ErrPluginAuthConflict
	}
	p.active.Store(committed)
	release()
	releaseRefresh()
	m.finishAuthUpdate(ctx, committed, cooldown)
	return nil
}
