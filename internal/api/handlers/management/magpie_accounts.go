package management

import (
	"crypto/sha256"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

type MagpieCatalogFunc func(string) ([]*registry.ModelInfo, bool)

func (h *Handler) SetMagpieCatalogHook(f MagpieCatalogFunc) {
	h.mu.Lock()
	h.magpieCatalog = f
	h.mu.Unlock()
}

const magpiePrincipalKey = "cpa.magpie.principal"

// Bind a turn to the authenticated management key and client, not a field
// supplied inside the plugin payload. Do not retain the key in the session.
func setMagpiePrincipal(c *gin.Context, key, ip string) {
	if strings.Contains(c.FullPath(), "/login-sessions") || strings.HasPrefix(c.FullPath(), "/v8/management/magpie-store/") {
		digest := sha256.Sum256([]byte(key + "\x00" + ip))
		c.Set(magpiePrincipalKey, string(digest[:]))
	}
}

func (h *Handler) magpieScope(c *gin.Context) (*magpie.Accounts, string) {
	c.Header("Cache-Control", "no-store")
	id, ok := pluginIDFromRequest(c)
	if !ok {
		return nil, ""
	}
	h.mu.Lock()
	host, manager := h.pluginHost, h.authManager
	enabled := h.cfg != nil && !h.cfg.Home.Enabled && h.cfg.Plugins.Enabled && h.cfg.Plugins.Runtimes.Bun.Enabled
	h.mu.Unlock()
	if !enabled || host == nil || manager == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return nil, ""
	}
	return magpie.NewAccounts(host, manager), id
}

func magpieBody(c *gin.Context, v any) bool {
	if c.Request.URL.RawQuery != "" || c.ContentType() != "application/json" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected_json_body"})
		return false
	}
	r := http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return false
	}
	return true
}
func magpieReply(c *gin.Context, v any, err error) {
	if err == nil {
		c.JSON(http.StatusOK, v)
		return
	}
	code := magpie.ErrorCode(err)
	status := http.StatusBadGateway
	switch code {
	case "invalid_session", "not_found":
		status = http.StatusNotFound
	case "conflict":
		status = http.StatusConflict
	case "expired", "invalid_input", "unsupported":
		status = http.StatusBadRequest
	case "runtime_unavailable":
		status = http.StatusServiceUnavailable
	case "too_large":
		status = http.StatusRequestEntityTooLarge
	case "canceled":
		status = http.StatusRequestTimeout
	}
	c.JSON(status, gin.H{"error": code})
}

func (h *Handler) MagpieLoginMethods(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	methods, err := a.Methods(c.Request.Context(), id)
	magpieReply(c, methods, err)
}
func (h *Handler) StartMagpieLogin(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	var input *magpie.LoginInput
	if !magpieBody(c, &input) {
		return
	}
	if input == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_input"})
		return
	}
	result, err := a.Start(c.Request.Context(), c.GetString(magpiePrincipalKey), id, *input)
	magpieReply(c, result, err)
}
func (h *Handler) ContinueMagpieLogin(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	var input magpie.LoginAnswer
	if !magpieBody(c, &input) {
		return
	}
	result, err := a.Continue(c.Request.Context(), c.GetString(magpiePrincipalKey), id, c.Param("state"), input)
	magpieReply(c, result, err)
}
func (h *Handler) GetMagpieLogin(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	result, err := a.Poll(c.GetString(magpiePrincipalKey), id, c.Param("state"))
	magpieReply(c, result, err)
}
func (h *Handler) CancelMagpieLogin(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	err := a.Cancel(c.GetString(magpiePrincipalKey), id, c.Param("state"))
	magpieReply(c, gin.H{"status": "canceled"}, err)
}
func (h *Handler) ImportMagpieAccounts(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	var in struct {
		Texts []string `json:"texts"`
	}
	if !magpieBody(c, &in) {
		return
	}
	results, err := a.Import(c.Request.Context(), id, in.Texts)
	magpieReply(c, gin.H{"results": results}, err)
}
func (h *Handler) MagpieAccountModels(c *gin.Context) {
	a, id := h.magpieScope(c)
	if a == nil {
		return
	}
	h.mu.Lock()
	hook, manager := h.magpieCatalog, h.authManager
	h.mu.Unlock()
	authID := c.Param("authID")
	entry, ok := manager.GetByID(authID)
	if !ok || entry.Metadata["magpie_instance"] != id || hook == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	models, ok := hook(authID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "catalog_unavailable"})
		return
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		if model != nil {
			ids = append(ids, model.ID)
		}
	}
	c.JSON(http.StatusOK, gin.H{"models": ids})
}
