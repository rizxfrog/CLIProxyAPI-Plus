package management

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// GetDevEcoQuota observes the account without issuing a generation or feeding
// the balance into inference cooldown state.
func (h *Handler) GetDevEcoQuota(c *gin.Context) {
	index := strings.TrimSpace(c.Query("auth_index"))
	if index == "" {
		writeQuotaError(c, http.StatusBadRequest, "auth_index is required")
		return
	}
	a := h.authByIndex(index)
	if a == nil || a.Provider != constant.DevEco {
		writeQuotaError(c, http.StatusNotFound, "DevEco credential not found")
		return
	}
	if err := deveco.CheckRegion(); err != nil {
		writeQuotaError(c, http.StatusUnavailableForLegalReasons, err.Error())
		return
	}
	ctx := c.Request.Context()
	a, err := h.authManager.PrepareCredentialForBackground(ctx, a.ID, a.RegistrationEpoch)
	if err != nil {
		writeQuotaError(c, http.StatusBadGateway, "DevEco credential unavailable; check sign-in status")
		return
	}
	for tried := false; ; tried = true {
		token, _ := a.Metadata["access_token"].(string)
		client := helps.NewProxyAwareHTTPClient(ctx, h.cfg, a, 0)
		windows, errQuery := deveco.ReadQuota(ctx, client, token)
		if errQuery == nil {
			c.JSON(http.StatusOK, gin.H{"provider": constant.DevEco, "observed_at": time.Now().UTC(), "windows": windows})
			return
		}
		if errQuery == deveco.ErrQuotaUnauthorized {
			if fresh, ok := h.authManager.RefreshAfterUnauthorized(ctx, a, errQuery, tried); ok {
				a = fresh
				continue
			}
			writeQuotaError(c, http.StatusUnauthorized, errQuery.Error())
			return
		}
		writeQuotaError(c, http.StatusBadGateway, "DevEco quota unavailable")
		return
	}
}
