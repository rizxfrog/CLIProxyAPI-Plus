package cliproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// loomyModelRefreshScanInterval is how often accounts are rescanned for an
	// expired or unfetched catalogue.
	loomyModelRefreshScanInterval = time.Minute
	// loomyModelRefreshInterval is how long a fetched catalogue is trusted.
	loomyModelRefreshInterval = registry.ModelsRefreshInterval
	// loomyModelRetryInterval bounds retries after a failed fetch.
	loomyModelRetryInterval = 10 * time.Minute
	// loomyModelCreatedAt is the registry entry creation timestamp.
	loomyModelCreatedAt int64 = 1759276800
)

// loomyCatalogueEntry records the last successful fetch for one account.
type loomyCatalogueEntry struct {
	expiresAt time.Time
	nextRetry time.Time
	catalogue []loomyauth.Model
	inFlight  bool
}

var (
	loomyNowFunc     = time.Now
	loomyProbeWg     sync.WaitGroup
	loomyCatalogueMu sync.RWMutex
	loomyCatalogue   = make(map[string]loomyCatalogueEntry)
	// loomyProbeSlots bounds concurrent catalogue fetches.
	loomyProbeSlots = make(chan struct{}, modelRegistrationMaxWorkersPerCategory)
)

// loomyCatalogueKey isolates catalogues by account and credential. The session
// is part of the key because a new login can belong to a different account.
func loomyCatalogueKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	baseURL := strings.TrimRight(loomyAttribute(auth, "base_url"), "/")
	return fmt.Sprintf("%s|%s|%x", auth.ID, baseURL, sha256.Sum256([]byte(loomyAttribute(auth, "access_token"))))
}

// asyncProbeLoomyCatalogue launches a bounded detached fetch for one account.
// The caller's context only gates admission: a request-scoped context would
// cancel the probe as soon as the registration call returns.
func (s *Service) asyncProbeLoomyCatalogue(ctx context.Context, auth *coreauth.Auth) {
	if s == nil || auth == nil || auth.ID == "" || auth.Disabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || s.antigravityHomeEnabled() {
		return
	}
	if pluginHostHasAuthModelProvider(s.pluginHost, auth.Provider) {
		return
	}
	s.cfgMu.RLock()
	lifetime := s.antigravityContext
	s.cfgMu.RUnlock()
	if lifetime != nil && lifetime.Err() != nil {
		return
	}
	snapshotKey := loomyCatalogueKey(auth)
	now := loomyNowFunc()
	loomyCatalogueMu.Lock()
	entry := loomyCatalogue[snapshotKey]
	if entry.inFlight || now.Before(entry.expiresAt) || now.Before(entry.nextRetry) {
		loomyCatalogueMu.Unlock()
		return
	}
	entry.inFlight = true
	loomyCatalogue[snapshotKey] = entry
	loomyCatalogueMu.Unlock()
	snapshot := auth.Clone()
	loomyProbeWg.Add(1)
	go func() {
		defer loomyProbeWg.Done()
		defer func() {
			loomyCatalogueMu.Lock()
			entry := loomyCatalogue[snapshotKey]
			entry.inFlight = false
			loomyCatalogue[snapshotKey] = entry
			loomyCatalogueMu.Unlock()
		}()
		loomyProbeSlots <- struct{}{}
		defer func() { <-loomyProbeSlots }()
		probeCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if lifetime != nil {
			stop := context.AfterFunc(lifetime, cancel)
			defer stop()
			if lifetime.Err() != nil {
				return
			}
		}
		s.executeLoomyCatalogueProbe(probeCtx, snapshot, snapshotKey)
	}()
}

// executeLoomyCatalogueProbe fetches the account's model catalogue and
// republishes the account's registered models when the fetch succeeds.
func (s *Service) executeLoomyCatalogueProbe(ctx context.Context, auth *coreauth.Auth, snapshotKey string) {
	catalogue, errFetch := s.fetchLoomyCatalogue(ctx, auth)
	if ctx.Err() != nil {
		return
	}
	if s.coreManager != nil {
		current, exists := s.coreManager.GetByID(auth.ID)
		if !exists || current == nil || current.Disabled || current.Provider != auth.Provider || current.RegistrationEpoch != auth.RegistrationEpoch || loomyCatalogueKey(current) != snapshotKey {
			return
		}
	}
	loomyCatalogueMu.Lock()
	entry := loomyCatalogue[snapshotKey]
	if errFetch != nil {
		entry.nextRetry = loomyNowFunc().Add(loomyModelRetryInterval)
	} else {
		entry.expiresAt = loomyNowFunc().Add(loomyModelRefreshInterval)
		entry.nextRetry = time.Time{}
		entry.catalogue = catalogue
	}
	loomyCatalogue[snapshotKey] = entry
	loomyCatalogueMu.Unlock()
	if errFetch != nil {
		log.Debugf("loomy: catalogue probe for %s failed: %v", auth.ID, errFetch)
		return
	}
	// Reuse normal registration for overlays, aliases, exclusions, fencing and
	// scheduler refresh. The fresh cache prevents a recursive network probe.
	if s.coreManager != nil {
		s.completeModelRegistrationForAuth(ctx, auth)
	} else {
		s.registerModelsForAuth(ctx, auth)
	}
}

// fetchLoomyCatalogue reads the account's model catalogue with its session.
func (s *Service) fetchLoomyCatalogue(ctx context.Context, auth *coreauth.Auth) ([]loomyauth.Model, error) {
	if auth == nil {
		return nil, fmt.Errorf("loomy: auth is required")
	}
	session := loomyAttribute(auth, "access_token")
	if session == "" {
		return nil, fmt.Errorf("loomy: no session on auth %s", auth.ID)
	}
	baseURL := loomyAttribute(auth, "base_url")
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	client := loomyauth.NewClientWithBaseURLs(cfg, loomyModelFetchProxyURL(s, auth), baseURL, "")
	return client.FetchModels(ctx, session)
}

func loomyModelsForAuth(auth *coreauth.Auth) []*ModelInfo {
	key := loomyCatalogueKey(auth)
	loomyCatalogueMu.RLock()
	catalogue := loomyCatalogue[key].catalogue
	loomyCatalogueMu.RUnlock()
	if catalogue == nil {
		return registry.GetLoomyModels()
	}
	models := make([]*ModelInfo, 0, len(catalogue))
	for _, entry := range catalogue {
		if info := loomyCatalogueModelInfo(entry); info != nil {
			models = append(models, info)
		}
	}
	return models
}

// loomyCatalogueModelInfo builds the registry entry for one catalogue row,
// refining per-model metadata from the curated fallback catalogue.
func loomyCatalogueModelInfo(entry loomyauth.Model) *ModelInfo {
	id := strings.TrimSpace(entry.ID)
	if id == "" {
		return nil
	}
	info := registry.LookupStaticModelInfoByChannel(id, constant.Loomy)
	if info == nil {
		info = &ModelInfo{Object: "model", Created: loomyModelCreatedAt, OwnedBy: "iflytek"}
	}
	clone := *info
	clone.ID = id
	clone.Type = constant.Loomy
	if clone.Object == "" {
		clone.Object = "model"
	}
	if clone.Created == 0 {
		clone.Created = loomyModelCreatedAt
	}
	// The gateway's display name carries the points multiplier in its text; the
	// fallback catalog stores the same normalized name, so it wins when present.
	if strings.TrimSpace(clone.DisplayName) == "" {
		clone.DisplayName = entry.DisplayName
	}
	if clone.DisplayName == "" {
		clone.DisplayName = id
	}
	if entry.ContextLimit > 0 {
		clone.ContextLength = entry.ContextLimit
	}
	if entry.OutputLimit > 0 {
		clone.MaxCompletionTokens = entry.OutputLimit
		clone.OutputTokenLimit = entry.OutputLimit
	}
	if entry.ReasoningKnown && !entry.SupportsReason {
		clone.Thinking = nil
	} else if len(entry.ReasoningLevels) > 0 {
		zeroAllowed := false
		for _, level := range entry.ReasoningLevels {
			if strings.EqualFold(level, "none") {
				zeroAllowed = true
				break
			}
		}
		clone.Thinking = &registry.ThinkingSupport{ZeroAllowed: zeroAllowed, Levels: append([]string(nil), entry.ReasoningLevels...)}
	} else if entry.SupportsReason && clone.Thinking == nil {
		clone.Thinking = &registry.ThinkingSupport{}
	}
	if entry.FunctionCalling != nil {
		if *entry.FunctionCalling && !slices.Contains(clone.SupportedParameters, "tools") {
			clone.SupportedParameters = append(clone.SupportedParameters, "tools")
		} else if !*entry.FunctionCalling {
			clone.SupportedParameters = slices.DeleteFunc(clone.SupportedParameters, func(p string) bool { return p == "tools" || p == "tool_choice" })
		}
	}
	inputs := clone.SupportedInputModalities
	if entry.InputModalities != nil && !entry.AdditiveInputs {
		inputs = slices.Clone(entry.InputModalities)
	} else {
		if len(inputs) == 0 {
			inputs = []string{"text"}
		}
		for _, kind := range entry.InputModalities {
			if !slices.Contains(inputs, kind) {
				inputs = append(inputs, kind)
			}
		}
	}
	if entry.Vision != nil && !*entry.Vision {
		inputs = slices.DeleteFunc(inputs, func(kind string) bool { return kind == "image" })
	} else if entry.SupportsImage && !slices.Contains(inputs, "image") {
		inputs = append(inputs, "image")
	}
	clone.SupportedInputModalities = inputs
	if entry.OutputModalities != nil {
		clone.SupportedOutputModalities = entry.OutputModalities
	} else if len(clone.SupportedOutputModalities) == 0 {
		clone.SupportedOutputModalities = []string{"text"}
	}
	switch {
	case slices.Contains(clone.SupportedOutputModalities, "video"):
	case slices.Contains(clone.SupportedOutputModalities, "image"):
		clone.Type = registry.OpenAIImageModelType
	case !slices.Contains(clone.SupportedOutputModalities, "text"):
		return nil
	}
	return &clone
}

// loomyAttribute reads a credential attribute, falling back to metadata.
func loomyAttribute(auth *coreauth.Auth, key string) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes[key]); value != "" {
			return value
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// loomyModelFetchProxyURL resolves the proxy used for catalogue fetches.
func loomyModelFetchProxyURL(s *Service, auth *coreauth.Auth) string {
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if s != nil {
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		if s.cfg != nil {
			return strings.TrimSpace(s.cfg.ProxyURL)
		}
	}
	return ""
}

// refreshLoomyCatalogues reschedules accounts whose catalogue expired or whose
// last fetch failed. It never blocks on the fetch itself.
func (s *Service) refreshLoomyCatalogues(ctx context.Context) {
	if s == nil || s.coreManager == nil || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, auth := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if auth == nil || auth.Disabled || !strings.EqualFold(auth.Provider, constant.Loomy) {
			continue
		}
		s.asyncProbeLoomyCatalogue(ctx, auth)
	}
}

// runLoomyModelRefresh periodically reschedules stale catalogues.
func (s *Service) runLoomyModelRefresh(ctx context.Context) {
	if s == nil || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(loomyModelRefreshScanInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.refreshLoomyCatalogues(ctx)
			timer.Reset(loomyModelRefreshScanInterval)
		}
	}
}
