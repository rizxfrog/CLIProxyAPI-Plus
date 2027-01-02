package management

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// SetMagpieStore installs the host's store before routes or maintenance start.
func (h *Handler) SetMagpieStore(store *magpie.PluginStore) {
	h.magpieStore = store
}

func (h *Handler) SetMagpieRefreshHook(refresh func(context.Context)) {
	h.mu.Lock()
	h.magpieRefresh = refresh
	h.mu.Unlock()
}

func (h *Handler) MaintainMagpieStore(ctx context.Context) {
	if h.magpieStore != nil {
		h.magpieStore.Maintain(ctx, h.configSnapshot)
	}
}

func (h *Handler) storeConfig() config.PluginsConfig {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil || h.cfg.Home.Enabled {
		return config.PluginsConfig{}
	}
	cfg := h.cfg.Plugins
	cfg.Configs = maps.Clone(cfg.Configs)
	cfg.MagpieSources = slices.Clone(cfg.MagpieSources)
	return cfg
}

func (h *Handler) storeTarget(c *gin.Context) (magpie.StoreTarget, bool) {
	c.Header("Cache-Control", "no-store")
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.magpieStore == nil || h.cfg == nil || h.cfg.Home.Enabled || c.GetString(magpiePrincipalKey) == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return magpie.StoreTarget{}, false
	}
	return magpie.StoreTarget{Host: h.pluginHost, Accounts: h.authManager, Config: h.storeConfig, Configure: h.configureStoreInstance, Refresh: h.magpieRefresh}, true
}

// Save only the ordinary instance switch. Neither the chosen artifact nor
// deployment permissions are remotely writable via a plugin YAML subtree.
func (h *Handler) configureStoreInstance(id string, install bool) error {
	return h.updateStoreConfig(func(cfg *config.PluginsConfig) error {
		item, exists := cfg.Configs[id]
		if exists && !magpie.IsStoreInstance(item) {
			return errors.New("store_conflict")
		}
		if !install {
			delete(cfg.Configs, id)
			return nil
		}
		if exists {
			return errors.New("store_conflict")
		}
		if cfg.Configs == nil {
			cfg.Configs = make(map[string]config.PluginInstanceConfig)
		}
		if err := yaml.Unmarshal([]byte("runtime: bun\nmagpie-store: true\nenabled: false\n"), &item); err != nil {
			return err
		}
		cfg.Configs[id] = item
		return nil
	})
}

func (h *Handler) updateStoreConfig(mutate func(*config.PluginsConfig) error) error {
	h.mu.Lock()
	if h.cfg == nil || h.cfg.Home.Enabled {
		h.mu.Unlock()
		return errors.New("store_unavailable")
	}
	next := h.cfg.CloneForRuntime()
	if err := mutate(&next.Plugins); err != nil {
		h.mu.Unlock()
		return err
	}
	if err := config.SaveConfigPreserveComments(h.configFilePath, next, true); err != nil {
		h.mu.Unlock()
		return errors.New("store_unavailable")
	}
	h.cfg = next
	snapshot := h.reloadSnapshotConfigLocked()
	h.mu.Unlock()
	h.reloadConfigAfterManagementSave(context.Background(), snapshot)
	return nil
}

func storeReply(c *gin.Context, value any, err error) {
	if err == nil {
		c.JSON(http.StatusOK, value)
		return
	}
	code := err.Error()
	log.WithFields(log.Fields{"client": c.ClientIP(), "operation": c.FullPath(), "result": code}).Warn("magpie: store request rejected")
	var status int
	switch code {
	case "store_not_authorized":
		status = http.StatusForbidden
	case "preview_expired":
		status = http.StatusGone
	case "store_conflict", "candidate_rejected":
		status = http.StatusConflict
	case "invalid_store_request":
		status = http.StatusBadRequest
	case "artifact_rejected":
		status = http.StatusUnprocessableEntity
	default:
		status = http.StatusServiceUnavailable
		code = "store_unavailable"
	}
	c.JSON(status, gin.H{"error": code})
}

func (h *Handler) GetMagpieCatalog(c *gin.Context) {
	t, ok := h.storeTarget(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, h.magpieStore.Catalog(c.Request.Context(), t.Config(), c.Query("refresh") == "true"))
}

func (h *Handler) ListMagpieInstallations(c *gin.Context) {
	t, ok := h.storeTarget(c)
	if !ok {
		return
	}
	items, err := h.magpieStore.Installations(t.Config(), t.Host)
	storeReply(c, gin.H{"installations": items}, err)
}

// SetMagpieRuntime changes both user-visible switches in a single config save.
func (h *Handler) SetMagpieRuntime(c *gin.Context) {
	if _, ok := h.storeTarget(c); !ok {
		return
	}
	var in struct {
		Plugins *bool `json:"plugins"`
		Bun     *bool `json:"bun"`
	}
	if !magpieBody(c, &in) {
		return
	}
	if in.Plugins == nil || in.Bun == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return
	}
	err := h.updateStoreConfig(func(cfg *config.PluginsConfig) error {
		return h.magpieStore.SetRuntime(cfg, *in.Plugins, *in.Bun)
	})
	if err == nil {
		log.WithFields(log.Fields{"client": c.ClientIP(), "plugins": *in.Plugins, "bun": *in.Bun}).Info("magpie: runtime switches changed")
	}
	storeReply(c, in, err)
}

// SetMagpieUpdates controls discovery only; installation always needs a plan.
func (h *Handler) SetMagpieUpdates(c *gin.Context) {
	if _, ok := h.storeTarget(c); !ok {
		return
	}
	var in struct {
		Check *bool `json:"check"`
	}
	if !magpieBody(c, &in) {
		return
	}
	if in.Check == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return
	}
	err := h.updateStoreConfig(func(cfg *config.PluginsConfig) error {
		return h.magpieStore.SetUpdateCheck(cfg, *in.Check)
	})
	storeReply(c, in, err)
}

func (h *Handler) SetMagpieSource(c *gin.Context) {
	if _, ok := h.storeTarget(c); !ok {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !magpieBody(c, &body) {
		return
	}
	if body.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return
	}
	err := h.updateStoreConfig(func(cfg *config.PluginsConfig) error {
		return h.magpieStore.SetSource(cfg, c.Param("id"), *body.Enabled)
	})
	if err == nil {
		log.WithFields(log.Fields{"client": c.ClientIP(), "source": c.Param("id"), "enabled": *body.Enabled}).Info("magpie: store discovery changed")
	}
	storeReply(c, gin.H{"status": "ok"}, err)
}

func (h *Handler) PreviewMagpieInstallation(c *gin.Context) {
	t, ok := h.storeTarget(c)
	if !ok {
		return
	}
	var body magpie.StoreRequest
	if !magpieBody(c, &body) {
		return
	}
	plan, err := h.magpieStore.Preview(c.Request.Context(), t, c.GetString(magpiePrincipalKey), body)
	storeReply(c, plan, err)
}

func (h *Handler) ApplyMagpieInstallation(c *gin.Context) {
	t, ok := h.storeTarget(c)
	if !ok {
		return
	}
	var body struct {
		Approval string `json:"approval"`
	}
	if !magpieBody(c, &body) {
		return
	}
	item, err := h.magpieStore.Apply(c.Request.Context(), t, c.GetString(magpiePrincipalKey), c.Param("id"), body.Approval)
	storeReply(c, item, err)
}

func (h *Handler) RemoveMagpieInstallation(c *gin.Context) {
	t, ok := h.storeTarget(c)
	if !ok {
		return
	}
	revision, err := strconv.ParseUint(c.Query("revision"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return
	}
	err = h.magpieStore.Uninstall(t, c.GetString(magpiePrincipalKey), c.Param("id"), revision)
	storeReply(c, gin.H{"status": "ok"}, err)
}
