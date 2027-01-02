package magpie

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

var (
	errStoreUnavailable = errors.New("store_unavailable")
	errStoreConflict    = errors.New("store_conflict")
	errStoreDenied      = errors.New("store_not_authorized")
	errStoreInvalid     = errors.New("invalid_store_request")
	errStoreArtifact    = errors.New("artifact_rejected")
	errStoreExpired     = errors.New("preview_expired")
	errStoreCandidate   = errors.New("candidate_rejected")
)

// PluginStore owns pending approvals for one local management server. The
// committed selection is read separately by the bridge, never from this cache.
type PluginStore struct {
	policyFile string
	clientMu   sync.Mutex
	clientRoot string
	client     *store.Client
	previews   chan struct{}
	mu         sync.Mutex
	plans      map[string]*pendingPlan
	now        func() time.Time
}

func NewPluginStore() *PluginStore {
	return &PluginStore{policyFile: os.Getenv(policyEnv), plans: make(map[string]*pendingPlan), now: time.Now, previews: make(chan struct{}, 2)}
}

func (s *PluginStore) policy() (*storePolicy, error) {
	if !RuntimeSupported || s.policyFile == "" {
		return nil, errStoreUnavailable
	}
	p, err := loadPolicy(s.policyFile)
	if err != nil || p.Store == nil || p.Store.init() != nil {
		return nil, errStoreUnavailable
	}
	return p.Store, nil
}

func (s *PluginStore) clientFor(p *storePolicy) *store.Client {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if s.client == nil || s.clientRoot != p.Root {
		s.client = store.NewClient(filepath.Join(p.Root, "cache"), nil)
		s.clientRoot = p.Root
	}
	return s.client
}

// An empty discovery list selects the deployment sources. Once specified,
// only matching IDs are visible. Never copy a remote URL, path or ref into a request.
func sourceEnabled(cfg config.PluginsConfig, source store.Source) bool {
	if len(cfg.MagpieSources) == 0 {
		return true
	}
	repo, ref := source.Repository, source.Ref
	if source.Type == "community" {
		repo, ref = "magpie-community/plugins", "main"
	}
	for _, filter := range cfg.MagpieSources {
		if filter.ID == source.ID {
			return !filter.Disabled && (filter.Type == "" || filter.Type == source.Type) && (filter.Repository == "" || filter.Repository == repo) && (filter.Ref == "" || filter.Ref == ref) && (filter.Registry == "" || source.Type == "community" && filter.Registry == "registry.json") && (filter.DistRef == "" || source.Type == "community" && filter.DistRef == "dist")
		}
	}
	return false
}

// SetSource changes discovery, never execution authority. Materialize the
// default selection before disabling a single source so siblings stay visible.
func (s *PluginStore) SetSource(cfg *config.PluginsConfig, id string, enabled bool) error {
	p, err := s.policy()
	if err != nil {
		return err
	}
	if _, ok := p.source(id); !ok {
		return errStoreDenied
	}
	if len(cfg.MagpieSources) == 0 {
		for _, source := range p.Sources {
			cfg.MagpieSources = append(cfg.MagpieSources, config.MagpieSource{ID: source.ID})
		}
	}
	for i, item := range cfg.MagpieSources {
		if item.ID == id {
			cfg.MagpieSources[i] = config.MagpieSource{ID: id, Disabled: !enabled}
			return nil
		}
	}
	cfg.MagpieSources = append(cfg.MagpieSources, config.MagpieSource{ID: id, Disabled: !enabled})
	return nil
}

type CatalogSource struct {
	store.Source
	store.Catalog
	Enabled bool `json:"enabled"`
}

type StoreCatalog struct {
	Supported bool            `json:"supported"`
	Check     bool            `json:"check"`
	Sources   []CatalogSource `json:"sources"`
	Grants    []StoreGrant    `json:"grants"`
}

func (s *PluginStore) Catalog(ctx context.Context, cfg config.PluginsConfig, refresh bool) StoreCatalog {
	result := StoreCatalog{Sources: []CatalogSource{}, Grants: []StoreGrant{}, Check: cfg.MagpieUpdates.Check}
	p, err := s.policy()
	if err != nil {
		return result
	}
	result.Supported = true
	result.Grants = p.Grants
	client := s.clientFor(p)
	for _, source := range p.Sources {
		row := CatalogSource{Source: source, Enabled: sourceEnabled(cfg, source)}
		if row.Enabled {
			row.Catalog = client.Catalog(ctx, source, refresh)
		}
		result.Sources = append(result.Sources, row)
	}
	return result
}

// Maintenance never downloads package bytes, executes a plugin, or commits an update.
func (s *PluginStore) Maintain(ctx context.Context, configSnapshot func() *config.Config) {
	if !RuntimeSupported || s.policyFile == "" {
		return
	}
	checks := time.NewTicker(time.Hour)
	cleanup := time.NewTicker(time.Minute)
	defer checks.Stop()
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			for id, plan := range s.plans {
				s.discard(id, plan)
			}
			s.mu.Unlock()
			return
		case <-checks.C:
			cfg := configSnapshot()
			if cfg != nil && !cfg.Home.Enabled && cfg.Plugins.MagpieUpdates.Check {
				s.Catalog(ctx, cfg.Plugins, true)
			}
		case <-cleanup.C:
			s.mu.Lock()
			s.expire()
			s.mu.Unlock()
		}
	}
}

func enabledStoreItem(cfg config.PluginsConfig, id string) bool {
	item := cfg.Configs[id]
	return IsStoreInstance(item) && item.Enabled != nil && *item.Enabled
}

func installationStatus(item Installation, cfg config.PluginsConfig, registrations []pluginhost.RuntimeRegistration) Installation {
	item.Enabled = enabledStoreItem(cfg, item.Instance)
	ready := 0
	for _, r := range registrations {
		if r.Source.Parent == item.Instance && r.Digest == item.Current.Digest && r.Source.Ready && !r.Fused {
			ready++
		}
	}
	item.Ready = item.Enabled && cfg.Enabled && cfg.Runtimes.Bun.Enabled && ready > 0 && ready == len(item.Current.Providers)
	return item
}

func (s *PluginStore) Installations(cfg config.PluginsConfig, host *pluginhost.Host) ([]Installation, error) {
	out := []Installation{}
	p, err := s.policy()
	if err != nil {
		return out, nil
	}
	state, err := p.read()
	if err != nil {
		return nil, err
	}
	registrations := host.RuntimeRegistrations()
	for _, id := range slices.Sorted(maps.Keys(state.Installations)) {
		out = append(out, installationStatus(state.Installations[id], cfg, registrations))
	}
	return out, nil
}
