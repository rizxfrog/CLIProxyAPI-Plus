package management

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
)

const loomyQRValidity = 5 * time.Minute

type loomyWeChatRequest struct {
	Action string `json:"action"`
	State  string `json:"state"`
	Phone  string `json:"phone"`
	Code   string `json:"code"`
}

type loomyScan struct {
	expires time.Time
	timer   *time.Timer
	cancel  context.CancelFunc
	// Only the active request owns the exchange fields. Cancellation and
	// expiry can interrupt it but never read or modify those fields.
	uuid, last, rcode, nickname, msgID, phone string
	lastSMS                                   time.Time
}

type loomyScans struct {
	mu      sync.Mutex
	pending map[string]*loomyScan
}

// LoomyWeChatHandler keeps the QR challenges private to this management router.
// The browser receives only an opaque handle, never the exchange code or msgid.
func (h *Handler) LoomyWeChatHandler() gin.HandlerFunc {
	scans := &loomyScans{pending: make(map[string]*loomyScan)}
	return func(c *gin.Context) { scans.handle(h, c) }
}

func (s *loomyScans) start(c *gin.Context, client *loomyauth.Client) {
	ctx := c.Request.Context()
	// Use a separate nonce in the public authorization page, never the local handle.
	uuid, err := client.FetchWeChatUUID(ctx, rand.Text())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not start WeChat login"})
		return
	}
	image, err := client.FetchWeChatQRImage(ctx, uuid)
	if err != nil || ctx.Err() != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not load WeChat QR image"})
		return
	}
	state := rand.Text()
	s.mu.Lock()
	if len(s.pending) >= 128 {
		s.mu.Unlock()
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many active WeChat login requests"})
		return
	}
	flow := &loomyScan{uuid: uuid, expires: time.Now().Add(loomyQRValidity)}
	s.pending[state] = flow
	flow.timer = time.AfterFunc(loomyQRValidity, func() { s.remove(state) })
	s.mu.Unlock()
	c.JSON(http.StatusOK, gin.H{"status": "waiting", "state": state, "qr_image": image, "expires_in": int(loomyQRValidity.Seconds())})
}

// remove is the single consumption point for cancellation, expiry and success.
// A late upstream response must win this race before it may persist a session.
func (s *loomyScans) remove(state string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow := s.pending[state]
	if flow == nil {
		return false
	}
	delete(s.pending, state)
	flow.timer.Stop()
	if flow.cancel != nil {
		flow.cancel()
	}
	return time.Now().Before(flow.expires)
}

func (s *loomyScans) handle(h *Handler, c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	var req loomyWeChatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid WeChat login body"})
		return
	}
	parent := c.Request.Context()
	switch req.Action {
	case "start":
		s.start(c, loomyLoginClient(parent, h.configSnapshot()))
		return
	case "cancel":
		if !s.remove(req.State) {
			c.JSON(http.StatusGone, gin.H{"error": "inactive WeChat login"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "cancelled"})
		return
	case "poll", "send", "verify":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid WeChat action"})
		return
	}
	s.mu.Lock()
	flow := s.pending[req.State]
	if flow == nil || !time.Now().Before(flow.expires) {
		s.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "inactive WeChat login"})
		return
	}
	if flow.cancel != nil {
		s.mu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"error": "WeChat action already in progress"})
		return
	}
	ctx, cancel := context.WithDeadline(parent, flow.expires)
	flow.cancel = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		flow.cancel = nil
		s.mu.Unlock()
	}()
	cfg := h.configSnapshot()
	client := loomyLoginClient(ctx, cfg)
	var token *loomyauth.TokenData
	var err error
	switch req.Action {
	case "poll":
		if flow.rcode != "" {
			c.JSON(http.StatusOK, gin.H{"status": "bind"})
			return
		}
		poll := client.PollWeChat(ctx, flow.uuid, flow.last)
		if ctx.Err() != nil {
			c.JSON(http.StatusGone, gin.H{"error": "WeChat poll interrupted"})
			return
		}
		switch poll.Status {
		case loomyauth.WeChatExpired, loomyauth.WeChatCancelled:
			s.remove(req.State)
			c.JSON(http.StatusOK, gin.H{"status": poll.Status})
			return
		case loomyauth.WeChatPollError:
			c.JSON(http.StatusOK, gin.H{"status": "retry"})
			return
		case loomyauth.WeChatConfirmed:
			bind, errBind := client.BindWeChat(ctx, poll.Code)
			if errBind != nil {
				s.remove(req.State)
				c.JSON(http.StatusBadGateway, gin.H{"error": "WeChat authorization failed; start again"})
				return
			}
			flow.rcode, flow.nickname = bind.RCode, bind.Nickname
			if bind.Bind != 1 {
				c.JSON(http.StatusOK, gin.H{"status": "bind"})
				return
			}
			token, err = client.WeChatBindSkip(ctx, flow.rcode)
			if err != nil {
				s.remove(req.State)
				c.JSON(http.StatusBadGateway, gin.H{"error": "WeChat login failed; start again"})
				return
			}
		default:
			flow.last = poll.Errcode
			c.JSON(http.StatusOK, gin.H{"status": poll.Status})
			return
		}
	case "send":
		phone := loomyPhoneNumber(req.Phone)
		if flow.rcode == "" || phone == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "a pending phone binding and valid phone are required"})
			return
		}
		if time.Since(flow.lastSMS) < time.Minute {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "wait one minute before resending"})
			return
		}
		msgID, errSend := client.WeChatBindSendMsg(ctx, flow.rcode, phone)
		if errSend != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "could not send WeChat binding SMS"})
			return
		}
		flow.msgID, flow.phone, flow.lastSMS = msgID, phone, time.Now()
		c.JSON(http.StatusOK, gin.H{"status": "sent"})
		return
	case "verify":
		code := strings.TrimSpace(req.Code)
		if flow.msgID == "" || len(code) < 4 || len(code) > 8 || strings.Trim(code, "0123456789") != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "a pending SMS and valid verification code are required"})
			return
		}
		token, err = client.WeChatBindCheckCode(ctx, flow.rcode, code, flow.msgID)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "could not verify WeChat binding code"})
			return
		}
		if token.Phone == "" {
			token.Phone = flow.phone
		}
	}
	if !s.remove(req.State) || parent.Err() != nil {
		c.JSON(http.StatusGone, gin.H{"error": "inactive WeChat login"})
		return
	}
	if token.Nickname == "" {
		token.Nickname = flow.nickname
	}
	if errSave := h.saveLoomyCredential(parent, cfg, loomyCredential{token: *token}); errSave != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not save Loomy authentication"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
