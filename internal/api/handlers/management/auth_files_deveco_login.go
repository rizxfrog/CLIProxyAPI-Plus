package management

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// Huawei posts a temporary token directly to a fixed set of loopback ports.
// Its code parameter is our state, not an authorization code to save to disk.
func (h *Handler) requestDevEcoToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	login, err := deveco.StartBrowser(0)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": err.Error()})
		return
	}
	proxy := oauthSessionProxyURLFromContext(c)
	client := helps.NewProxyAwareHTTPClient(c.Request.Context(), h.oauthConfigWithProxy(proxy), nil, 0)
	loginCtx, cancel := context.WithCancel(context.Background())
	ctx := PopulateAuthContext(loginCtx, c)
	state := login.State
	oauthSessions.registerBuiltin(state, constant.DevEco, proxy, oauthSession{cancelLogin: cancel})
	response := gin.H{
		"status": "ok", "url": login.URL, "state": state, "flow": "auto",
		"expires_in": int(deveco.LoginWait / time.Second),
	}
	bindOAuthSessionTarget(c, state, response)
	go func() {
		defer cancel()
		temp, errWait := login.Wait(ctx)
		if !IsOAuthSessionPending(state, constant.DevEco) {
			return
		}
		if errWait != nil {
			SetOAuthSessionError(state, errWait.Error())
			return
		}
		jwt, errExchange := deveco.Exchange(ctx, client, temp)
		if errExchange != nil {
			SetOAuthSessionError(state, errExchange.Error())
			return
		}
		record, errLogin := sdkAuth.CompleteDevEcoLogin(ctx, client, jwt)
		if errLogin != nil {
			SetOAuthSessionError(state, errLogin.Error())
			return
		}
		h.commitAndCompleteBuiltinOAuthSession(ctx, state, constant.DevEco, proxy, record, "Failed to save DevEco credential", true)
	}()
	c.JSON(http.StatusOK, response)
}

// PostDevEcoLogin validates a headless JWT on the protected management route.
func (h *Handler) PostDevEcoLogin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	var request struct {
		JWT      string `json:"jwt"`
		ProxyURL string `json:"proxy_url"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), gin.H{"status": "error", "error": "invalid request body"})
		return
	}
	proxy, err := validateOAuthSessionProxyURL(request.ProxyURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid proxy_url"})
		return
	}
	ctx := PopulateAuthContext(c.Request.Context(), c)
	client := helps.NewProxyAwareHTTPClient(ctx, h.oauthConfigWithProxy(proxy), nil, 0)
	record, err := sdkAuth.CompleteDevEcoLogin(ctx, client, request.JWT)
	if err != nil {
		status := clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway)
		switch {
		case errors.Is(err, deveco.ErrInvalidJWT):
			status = http.StatusBadRequest
		case status == http.StatusUnauthorized || status == http.StatusUnavailableForLegalReasons:
			// 401 on this route means an invalid management key, not a rejected JWT.
			status = http.StatusForbidden
		case status < 400:
			status = http.StatusBadGateway
		}
		c.JSON(status, gin.H{"status": "error", "error": err.Error()})
		return
	}
	applySessionProxyToAuthRecord(record, proxy)
	if _, errSave := h.saveTokenRecord(ctx, record); errSave != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "failed to save DevEco credential"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
