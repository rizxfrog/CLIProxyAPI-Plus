package cliproxy

import (
	"context"
	"errors"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
)

// A renewal can change the revision without replacing the account. Only a
// manager-verified continuation can use the previous routes during discovery.
type magpieRouteBinding struct {
	enabled                            bool
	lineage, prefix, aliases, excluded string
}

func magpieBinding(a *coreauth.Auth) magpieRouteBinding {
	return magpieRouteBinding{
		enabled: a.Metadata["magpie_execution"] == true,
		lineage: coreauth.PluginGrantLineage(a), prefix: a.Prefix,
		aliases: a.Attributes["model_aliases"], excluded: a.Attributes["excluded_models"],
	}
}

func (c *magpieModelCatalog) accepts(a *coreauth.Auth, generation, epoch uint64) bool {
	return c != nil && c.routes.enabled && c.routes.lineage != "" &&
		c.key.runtimeGeneration == generation && c.key.registryEpoch == epoch &&
		c.key.registrationEpoch == a.RegistrationEpoch && c.key.provider == a.Provider &&
		c.key.instance == a.Metadata["magpie_instance"] && c.routes == magpieBinding(a)
}

func (s *Service) magpieRouteCurrent(a *coreauth.Auth, generation uint64) bool {
	// Do not reject an in-flight fetch in the interval between registry
	// replacement and publication of the matching account snapshot.
	s.magpiePublicationMu.RLock()
	defer s.magpiePublicationMu.RUnlock()
	cached, ok := s.magpieCatalogs.Load(a.ID)
	return ok && cached.(*magpieModelCatalog).accepts(a, generation, GlobalModelRegistry().ClientRegistrationEpoch(a.ID))
}

func (s *Service) publishMagpieCatalog(ctx context.Context, a *coreauth.Auth, fence modelRegistrationFence, key magpieCatalogKey, models []*ModelInfo) (bool, error) {
	snapshot := s.pluginHost.Snapshot()
	if current, ok := s.magpieCatalogKey(a, fence.registryEpoch); !ok || current != key {
		return true, errors.New("magpie: model owner changed during discovery")
	}
	cfg := s.currentConfig()
	var routes []*ModelInfo
	var binding magpieRouteBinding
	if a.Metadata["magpie_execution"] == true && (cfg == nil || !cfg.Home.Enabled) {
		// Bind the very adapter selected by host arbitration. The source may
		// have no static models, and an unrelated executor may own this name.
		s.executorRegistrationMu.Lock()
		defer s.executorRegistrationMu.Unlock()
		exec, _ := s.coreManager.Executor(a.Provider)
		approved := s.pluginHost.BindAccountCatalog(exec, a, key.runtimeGeneration, s.magpieRouteCurrent)
		routes = magpieExecutionRoutes(cfg, a, models, approved)
		if len(routes) != 0 {
			binding = magpieBinding(a)
		}
	}
	// Keep the raw catalog (including authoritative empty) separate from
	// the registry projection. No plugin calls under the publication locks.
	published := s.coreManager.PublishIfRegistrationCurrentContext(ctx, a.ID, fence.registrationEpoch, fence.prefix, fence.provider, fence.disabled, fence.authKind, fence.attributes, func(current *coreauth.Auth) bool {
		if !sameMagpieCatalogGrant(a, current) || ctx.Err() != nil {
			return false
		}
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		if cfg != s.cfg || snapshot != s.pluginHost.Snapshot() {
			return false
		}
		s.magpiePublicationMu.Lock()
		defer s.magpiePublicationMu.Unlock()
		epoch, ok := registry.GetGlobalRegistry().ReplaceClientModels(a.ID, a.Provider, fence.registryEpoch, routes)
		if !ok {
			return false
		}
		key.registryEpoch = epoch
		s.magpieCatalogs.Store(a.ID, &magpieModelCatalog{key: key, models: models, routes: binding})
		return true
	})
	return published, ctx.Err()
}

func magpieExecutionRoutes(cfg *config.Config, a *coreauth.Auth, models []*ModelInfo, approved map[string]string) []*ModelInfo {
	if len(approved) == 0 || len(models) == 0 {
		return nil
	}
	provider, kind := a.Provider, a.AuthKind()
	excluded := oauthExcludedModelsForConfig(cfg, provider, kind)
	if own := strings.TrimSpace(a.Attributes["excluded_models"]); own != "" {
		excluded = strings.Split(own, ",")
	}
	patterns := config.NormalizeExcludedModels(excluded)
	routes := make([]*ModelInfo, 0, min(len(models), len(approved)))
	for _, model := range models {
		format := approved[model.ID]
		if format == "" || (len(patterns) != 0 && publication.MatchesExcludedModel(patterns, provider+"/"+model.ID, model.ID)) {
			continue
		}
		route := *model
		route.SourceModelID, route.MetadataModelID = model.ID, model.ID
		route.UpstreamAPIFormat = format
		route.OwnedBy, route.Type = provider, provider
		routes = append(routes, &route)
	}
	if cfg != nil {
		overlay := cfg.ProviderModels[provider]
		if len(overlay.Custom) > 0 {
			routes = config.MergeProviderModels(routes, provider, overlay, false)
		}
		if len(overlay.Disabled) > 0 {
			routes = config.FilterProviderModels(routes, overlay)
		}
	}
	if len(routes) == 0 {
		return nil
	}
	// Never let a provider alias shadow an approved native ID (including
	// one served only by a different account). API keys can have per-file
	// aliases but do not inherit the channel's OAuth aliases.
	aliases := oauthModelAliasesForAuth(cfg, coreauth.OAuthModelAliasChannel(provider, kind), a.Attributes)
	if len(aliases) > 0 {
		reserved := make(map[string]bool, len(approved))
		for id := range approved {
			reserved[strings.ToLower(id)] = true
		}
		allowed := make([]config.OAuthModelAlias, 0, len(aliases))
		for _, alias := range aliases {
			id := strings.ToLower(strings.TrimSpace(alias.Alias))
			if !reserved[id] {
				allowed = append(allowed, alias)
				reserved[id] = true
			}
		}
		routes = publication.ApplyOAuthAliases(allowed, routes)
	}
	routes = applyOAuthSettingsForAuth(cfg, provider, kind, routes)
	qualified := routes[:0]
	for _, route := range routes {
		id := provider + "/" + route.ID
		if len(patterns) == 0 || !publication.MatchesExcludedModel(patterns, id, route.ID) {
			route.ID = id
			qualified = append(qualified, route)
		}
	}
	routes = publication.ApplyModelPrefixes(qualified, a.Prefix, cfg != nil && cfg.ForceModelPrefix)
	// A native alias can already occupy a qualified name. Never opt that
	// route into a mixed pool, even when the unqualified names differ.
	available := routes[:0]
	for _, route := range routes {
		if len(patterns) != 0 && a.Prefix != "" && publication.MatchesExcludedModel(patterns, route.ID, a.Prefix+"/"+provider+"/"+route.SourceModelID) {
			continue
		}
		owners := registry.GetGlobalRegistry().GetModelProviders(route.ID)
		if len(owners) == 0 || (len(owners) == 1 && owners[0] == provider) {
			available = append(available, route)
		}
	}
	return available
}
