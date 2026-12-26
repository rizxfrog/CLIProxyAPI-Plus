package management

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xiaohuanxiong"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

type qrLoginSequence struct {
	steps []string
	urls  []string
}

func (q *qrLoginSequence) PollQRLogin(_ context.Context, qr xiaohuanxiong.QRLogin) (string, *xiaohuanxiong.TokenData, error) {
	q.urls = append(q.urls, qr.URL())
	if len(q.steps) == 0 {
		return xiaohuanxiong.QRPending, nil, nil
	}
	status := q.steps[0]
	q.steps = q.steps[1:]
	if status == xiaohuanxiong.QRSuccess {
		return status, &xiaohuanxiong.TokenData{AccessToken: "test-access", RefreshToken: "test-refresh", OfficeIdentity: "test-office"}, nil
	}
	return status, nil, nil
}

func TestXiaohuanxiongQRSession(t *testing.T) {
	for _, outcome := range []string{"success", "cancel", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: sdkAuth.NewFileTokenStore()}
				poller := &qrLoginSequence{steps: []string{"pending", "logging", "canceled"}}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("GET", "/v8/management/oauth/auth-url?provider=xiaohuanxiong", nil)
				h.startXiaohuanxiongQR(c, poller, "")
				synctest.Wait()
				start := ojson.Parse(w.Body.String())
				state := start.Get("state").String()
				url := start.Get("url").String()
				if state == "" || strings.Contains(url, state) || start.Get("expires_in").Int() != 300 || start.Get("flow").String() != "qrcode" || start.Get("callback").Exists() || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("invalid session")
				}
				if err := completeXiaohuanxiongLogin(t.Context(), h, state, "manual"); err == nil {
					t.Fatal("QR session accepted a pasted code")
				}
				if _, err := WriteOAuthCallbackFileForPendingSession(dir, "xiaohuanxiong", state, "manual", ""); err == nil {
					t.Fatal("QR session accepted a callback file")
				}
				status := func() ojson.Result {
					t.Helper()
					out := httptest.NewRecorder()
					request, _ := gin.CreateTestContext(out)
					request.Request = httptest.NewRequest("GET", "/v8/management/oauth/status?state="+state, nil)
					h.GetAuthStatus(request)
					if strings.Contains(out.Body.String(), "test-access") || strings.Contains(out.Body.String(), "test-refresh") {
						t.Fatal("leaked token")
					}
					return ojson.Parse(out.Body.String())
				}
				tick := func() {
					<-time.After(xiaohuanxiong.QRPollInterval)
					synctest.Wait()
				}
				for _, want := range []string{"pending", "logging", "refreshed"} {
					tick()
					s := status()
					if s.Get("status").String() != "wait" || s.Get("qr_status").String() != want || (s.Get("url").String() != url) != (want == "refreshed") {
						t.Fatalf("unexpected state, want %s", want)
					}
				}
				nextURL := status().Get("url").String()
				switch outcome {
				case "success":
					poller.steps = []string{"success"}
					tick()
					if status().Get("status").String() != "ok" || len(poller.urls) != 4 || poller.urls[3] != nextURL || poller.urls[0] != url {
						t.Fatal("login did not complete with replacement QR")
					}
					files, err := filepath.Glob(filepath.Join(dir, "xiaohuanxiong-*.json"))
					if err != nil || len(files) != 1 {
						t.Fatalf("credential count %d, error %v", len(files), err)
					}
					raw, err := os.ReadFile(files[0])
					if err != nil || ojson.GetBytes(raw, "access_token").String() != "test-access" || ojson.GetBytes(raw, "refresh_token").String() != "test-refresh" || strings.Contains(string(raw), "qrcode_code") {
						t.Fatal("invalid saved record")
					}
					return
				case "cancel":
					if !CancelOAuthSession(state) {
						t.Fatal("could not cancel session")
					}
					poller.steps = []string{"success"}
					tick()
					if len(poller.urls) != 3 {
						t.Fatal("poll after cancellation")
					}
				case "timeout":
					<-time.After(xiaohuanxiong.QRLoginTTL)
					synctest.Wait()
					if status().Get("status").String() != "error" {
						t.Fatal("session did not expire")
					}
				}
				if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
					t.Fatal("unexpected credential or callback file")
				}
			})
		})
	}
}
