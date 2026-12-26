package management

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xiaohuanxiong"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

func (session oauthSession) isXiaohuanxiongQR() bool {
	return session.Source == oauthSessionSourceBuiltin && session.Provider == constant.Xiaohuanxiong && session.Metadata["qr_status"] != nil
}

type xiaohuanxiongQRPoller interface {
	PollQRLogin(context.Context, xiaohuanxiong.QRLogin) (string, *xiaohuanxiong.TokenData, error)
}

func (h *Handler) requestXiaohuanxiongQR(c *gin.Context) {
	proxyURL := oauthSessionProxyURLFromContext(c)
	client := xiaohuanxiong.NewClientWithProxyURL(h.configSnapshot(), proxyURL)
	h.startXiaohuanxiongQR(c, client, proxyURL)
}

func (h *Handler) startXiaohuanxiongQR(c *gin.Context, client xiaohuanxiongQRPoller, proxyURL string) {
	state, err := misc.GenerateRandomState()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	qr := xiaohuanxiong.NewQRLogin()
	RegisterOAuthSessionWithProxy(state, constant.Xiaohuanxiong, proxyURL)
	oauthSessions.updateXiaohuanxiongQR(state, qr, xiaohuanxiong.QRPending)
	response := gin.H{
		"status":     "ok",
		"state":      state,
		"flow":       "qrcode",
		"url":        qr.URL(),
		"expires_in": int(xiaohuanxiong.QRLoginTTL / time.Second),
	}
	bindOAuthSessionTarget(c, state, response)
	ctx := PopulateAuthContext(context.Background(), c)
	go h.runXiaohuanxiongQR(ctx, client, state, proxyURL, qr)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, response)
}

// Replace the snapshot atomically so the panel always receives the scan
// status and URL for the same code. Never store the issued tokens here.
func (s *oauthSessionStore) updateXiaohuanxiongQR(state string, qr xiaohuanxiong.QRLogin, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[state]
	if !ok || session.Provider != constant.Xiaohuanxiong || session.Completed || session.Committing || session.Status != "" {
		return
	}
	session.Metadata = map[string]any{"qr_status": status, "url": qr.URL()}
	s.sessions[state] = session
}

func (h *Handler) runXiaohuanxiongQR(ctx context.Context, client xiaohuanxiongQRPoller, state, proxyURL string, qr xiaohuanxiong.QRLogin) {
	pollCtx, cancel := context.WithTimeout(ctx, xiaohuanxiong.QRLoginTTL)
	defer cancel()
	go watchOAuthSessionCancel(pollCtx, cancel, state, constant.Xiaohuanxiong)
	ticker := time.NewTicker(xiaohuanxiong.QRPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-pollCtx.Done():
			if IsOAuthSessionPending(state, constant.Xiaohuanxiong) {
				SetOAuthSessionError(state, "Xiaohuanxiong QR login expired. Start again.")
			}
			return
		case <-ticker.C:
		}
		if !IsOAuthSessionPending(state, constant.Xiaohuanxiong) {
			return
		}
		status, token, err := client.PollQRLogin(pollCtx, qr)
		if pollCtx.Err() != nil {
			continue
		}
		if err != nil {
			SetOAuthSessionError(state, err.Error())
			return
		}
		switch status {
		case xiaohuanxiong.QRScanned:
			oauthSessions.updateXiaohuanxiongQR(state, qr, status)
		case xiaohuanxiong.QRCanceled:
			qr = xiaohuanxiong.NewQRLogin()
			oauthSessions.updateXiaohuanxiongQR(state, qr, "refreshed")
		case xiaohuanxiong.QRSuccess:
			h.commitAndCompleteBuiltinOAuthSession(ctx, state, constant.Xiaohuanxiong, proxyURL,
				xiaohuanxiongAuthRecord(token), "Failed to save Xiaohuanxiong authentication tokens", false)
			return
		}
	}
}
