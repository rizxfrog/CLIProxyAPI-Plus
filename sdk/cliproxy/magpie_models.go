package cliproxy

import (
	"context"
	"errors"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A catalog is evidence for one credential and one source lease, not an
// inference registration. Never retain the auth, its storage or the lease.
type magpieCatalogKey struct {
	authID, provider, instance, revision string
	registrationEpoch, registryEpoch     uint64
	runtimeGeneration                    uint64
}

type magpieModelCatalog struct {
	key    magpieCatalogKey
	models []*ModelInfo
}

func sameMagpieCatalogGrant(a, current *coreauth.Auth) bool {
	instance, _ := a.Metadata["magpie_instance"].(string)
	revision, _ := a.Metadata["magpie_revision"].(string)
	currentInstance, _ := current.Metadata["magpie_instance"].(string)
	currentRevision, _ := current.Metadata["magpie_revision"].(string)
	return a.RegistrationEpoch == current.RegistrationEpoch && a.Generation == current.Generation &&
		a.Provider == current.Provider && instance == currentInstance && revision == currentRevision &&
		(a.Metadata["magpie_refresh_pending"] == revision) == (current.Metadata["magpie_refresh_pending"] == revision)
}

func (s *Service) magpieCatalogKey(a *coreauth.Auth, registryEpoch uint64) (magpieCatalogKey, bool) {
	instance, _ := a.Metadata["magpie_instance"].(string)
	revision, _ := a.Metadata["magpie_revision"].(string)
	if instance == "" || revision == "" || s.pluginHost == nil || a.Disabled || a.Status == coreauth.StatusDisabled ||
		a.RequiresSignIn || a.Metadata["magpie_refresh_pending"] == revision {
		return magpieCatalogKey{}, false
	}
	provider, generation := s.pluginHost.AccountProvider(instance)
	if provider == nil || provider.Identifier() != a.Provider || !s.pluginHost.AuthModelProviderOwnedBy(instance, a.Provider) {
		return magpieCatalogKey{}, false
	}
	return magpieCatalogKey{
		authID: a.ID, provider: a.Provider, instance: instance, revision: revision,
		registrationEpoch: a.RegistrationEpoch, registryEpoch: registryEpoch, runtimeGeneration: generation,
	}, true
}

// MagpieAccountModels returns the last authoritative, provider-native catalog
// for a live account. A successful empty catalog is distinct from no discovery.
// No plugin model hook runs here and no returned model is a route declaration.
func (s *Service) MagpieAccountModels(authID string) ([]*ModelInfo, bool) {
	a, ok := s.latestAuthForModelRegistration(authID)
	if !ok || !coreauth.IsMagpieAuth(a) {
		return nil, false
	}
	cached, ok := s.magpieCatalogs.Load(authID)
	if !ok {
		return nil, false
	}
	catalog := cached.(*magpieModelCatalog)
	key, active := s.magpieCatalogKey(a, GlobalModelRegistry().ClientRegistrationEpoch(authID))
	if !active || catalog.key != key {
		return nil, false
	}
	models := make([]*ModelInfo, len(catalog.models))
	for i, model := range catalog.models {
		models[i] = registry.CloneModelInfo(model)
	}
	return models, true
}

func (s *Service) registerMagpieCatalog(ctx context.Context, a *coreauth.Auth, fence modelRegistrationFence, opts authModelRegistrationOptions) (bool, error) {
	if opts.forbidPluginModels {
		return true, nil
	}
	if s == nil || s.coreManager == nil || a.Status == coreauth.StatusDisabled {
		return s.unregisterModelsForAuthFenced(a, fence), nil
	}
	// A reused ID might still carry routes from its previous owner. Remove
	// them before discovery, including when the hook later fails or stalls.
	if fence.registryEpoch != 0 && len(GlobalModelRegistry().GetModelsForClient(a.ID)) != 0 {
		if !fence.publishIfCurrent(s, a.ID, func() bool {
			epoch, ok := registry.GetGlobalRegistry().ReplaceClientModels(a.ID, a.Provider, fence.registryEpoch, nil)
			fence.registryEpoch = epoch
			return ok
		}) {
			return false, nil
		}
	}
	key, active := s.magpieCatalogKey(a, fence.registryEpoch)
	if !active {
		return s.unregisterModelsForAuthFenced(a, fence), nil
	}
	if opts.allowPluginModelsForID != "" && opts.allowPluginModelsForID != key.instance {
		return true, nil
	}
	// The watcher, startup registration and a post-commit notification may
	// observe the same credential. Only explicit refresh bypasses a hit.
	if opts.allowPluginModelsForID == "" {
		if _, running := s.magpieLoads.LoadOrStore(key, struct{}{}); running {
			return true, nil
		}
		defer s.magpieLoads.Delete(key)
		if cached, ok := s.magpieCatalogs.Load(a.ID); ok && cached.(*magpieModelCatalog).key == key {
			return true, nil
		}
		if GlobalModelRegistry().ClientRegistrationEpoch(a.ID) != fence.registryEpoch {
			return false, nil
		}
	}
	result := s.pluginHost.ModelsForAuthForPlugin(ctx, key.instance, a)
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if result.Err != nil {
		return true, result.Err
	}
	if !result.Handled || result.Provider != key.provider || result.Auth != nil {
		return true, errors.New("magpie: account model discovery unavailable")
	}
	if current, ok := s.magpieCatalogKey(a, fence.registryEpoch); !ok || current != key {
		return true, errors.New("magpie: model owner changed during discovery")
	}
	// Serialize against auth replacement and registry publication. Advance the
	// same epoch as routed catalogs, but remove rather than register routes.
	published := s.coreManager.PublishIfRegistrationCurrentContext(ctx, a.ID, fence.registrationEpoch, fence.prefix, fence.provider, fence.disabled, fence.authKind, fence.attributes, func(current *coreauth.Auth) bool {
		if !sameMagpieCatalogGrant(a, current) || ctx.Err() != nil {
			return false
		}
		epoch, ok := registry.GetGlobalRegistry().ReplaceClientModels(a.ID, a.Provider, fence.registryEpoch, nil)
		if !ok {
			return false
		}
		key.registryEpoch = epoch
		s.magpieCatalogs.Store(a.ID, &magpieModelCatalog{key: key, models: result.Models})
		return true
	})
	return published, ctx.Err()
}

// Refresh commits may suppress their own watcher events. Schedule discovery
// from committed IDs only; manager hooks must never wait on plugin network I/O.
type magpieCatalogHook struct {
	coreauth.NoopHook
	pending sync.Map
	wake    chan struct{}
}

func (*magpieCatalogHook) NeedsOriginalRequestOnResult() bool { return false }

func (h *magpieCatalogHook) OnAuthRegistered(ctx context.Context, a *coreauth.Auth) {
	h.OnAuthUpdated(ctx, a)
}

func (h *magpieCatalogHook) OnAuthUpdated(_ context.Context, a *coreauth.Auth) {
	if a == nil || !coreauth.IsMagpieAuth(a) {
		return
	}
	h.pending.Store(a.ID, struct{}{})
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (s *Service) startMagpieCatalogRefresh(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	h := &magpieCatalogHook{wake: make(chan struct{}, 1)}
	remove := s.coreManager.AddHook(h)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-h.wake:
				h.pending.Range(func(id, _ any) bool {
					h.pending.Delete(id)
					if a, ok := s.latestAuthForModelRegistration(id.(string)); ok && coreauth.IsMagpieAuth(a) {
						s.completeModelRegistrationForAuth(ctx, a)
					}
					return ctx.Err() == nil
				})
			}
		}
	}()
	return func() {
		remove()
		cancel()
		<-done
	}
}
