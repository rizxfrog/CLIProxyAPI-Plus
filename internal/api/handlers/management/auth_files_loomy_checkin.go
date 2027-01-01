package management

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *Handler) loomyWalletAuth(c *gin.Context, index string) *coreauth.Auth {
	if strings.TrimSpace(index) == "" {
		writeQuotaError(c, http.StatusBadRequest, "auth_index is required")
		return nil
	}
	auth := h.authByIndex(index)
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), constant.Loomy) {
		writeQuotaError(c, http.StatusNotFound, "loomy credential not found")
		return nil
	}
	return auth
}

func loomyWebSession(auth *coreauth.Auth) string {
	value, _ := auth.Metadata["web_session"].(string)
	return loomyauth.NormalizeWebSession(value)
}

// PostLoomyWebSession sets or explicitly clears the independent website cookie.
func (h *Handler) PostLoomyWebSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16*1024)
	var req struct {
		AuthIndex  string  `json:"auth_index"`
		WebSession *string `json:"web_session"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.WebSession == nil {
		writeQuotaError(c, http.StatusBadRequest, "auth_index and web_session are required")
		return
	}
	auth := h.loomyWalletAuth(c, req.AuthIndex)
	if auth == nil {
		return
	}
	cookie := loomyauth.NormalizeWebSession(*req.WebSession)
	if cookie == "" && *req.WebSession != "" {
		writeQuotaError(c, http.StatusBadRequest, "invalid Loomy web session")
		return
	}
	ctx := c.Request.Context()
	updated, committed, err := h.authManager.Modify(ctx, auth.ID, auth.RegistrationEpoch, func(current *coreauth.Auth) error {
		if cookie == "" {
			delete(current.Metadata, "web_session")
		} else {
			if current.Metadata == nil {
				current.Metadata = make(map[string]any)
			}
			current.Metadata["web_session"] = cookie
		}
		current.UpdatedAt = time.Now()
		return nil
	})
	if err != nil {
		writeQuotaError(c, http.StatusInternalServerError, "could not save Loomy web session")
		return
	}
	if !committed || updated == nil {
		writeQuotaError(c, http.StatusConflict, "Loomy credential changed; reload and retry")
		return
	}
	if h.postAuthPersistHook != nil && h.postAuthPersistHook(ctx, updated) != nil {
		writeQuotaError(c, http.StatusInternalServerError, "could not publish updated Loomy credential")
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "web_session_configured": cookie != ""})
}

// PostLoomyCheckIn performs only the requested website action. A failure does
// not invalidate the credential used for inference or alter scheduler state.
func (h *Handler) PostLoomyCheckIn(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16*1024)
	var req struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeQuotaError(c, http.StatusBadRequest, "invalid body")
		return
	}
	auth := h.loomyWalletAuth(c, req.AuthIndex)
	if auth == nil {
		return
	}
	cookie := loomyWebSession(auth)
	if cookie == "" {
		writeQuotaError(c, http.StatusBadRequest, "Loomy web session is required for check-in")
		return
	}
	ctx := c.Request.Context()
	client := loomyauth.NewClientWithProxyURL(h.cfg, auth.ProxyURL).WithHTTPClient(helps.NewProxyAwareHTTPClient(ctx, h.cfg, auth, 0))
	date, err := client.CheckIn(ctx, cookie, time.Now())
	if err != nil {
		writeQuotaError(c, http.StatusBadGateway, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "done", "business_date": date})
}
