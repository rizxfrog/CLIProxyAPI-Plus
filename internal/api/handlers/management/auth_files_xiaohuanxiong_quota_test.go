package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	xiaohuanxiongauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xiaohuanxiong"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestXiaohuanxiongQuotaTokenPrefersCurrentMetadata(t *testing.T) {
	auth := &coreauth.Auth{
		Metadata:   map[string]any{"access_token": "new-token"},
		Attributes: map[string]string{"api_key": "old-token"},
	}
	if got := xiaohuanxiongQuotaToken(auth); got != "new-token" {
		t.Fatalf("token = %q", got)
	}
}

func TestGetXiaohuanxiongQuotaRequiresAuthIndex(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/xiaohuanxiong-quota", nil)
	(&Handler{}).GetXiaohuanxiongQuota(ctx)
	if ctx.Writer.Status() != http.StatusBadRequest {
		t.Fatalf("status = %d", ctx.Writer.Status())
	}
}

func TestXiaohuanxiongQuotaUnauthorizedDoesNotEndManagementSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refreshOK  bool
		retryOK    bool
		wantStatus int
		wantBody   string
	}{
		{"refresh rejected", false, false, http.StatusBadGateway, "token expired"},
		{"retry rejected", true, false, http.StatusBadGateway, "token expired"},
		{"retry succeeded", true, true, http.StatusOK, `"available_points":120`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && tc.refreshOK:
					_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"fresh","refresh_token":"rotated"}}`))
				case r.Header.Get("Authorization") == "Bearer fresh" && tc.retryOK:
					_, _ = w.Write([]byte(`{"code":0,"data":{"available_points":120}}`))
				default:
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":401,"message":"token expired"}`))
				}
			}))
			defer server.Close()
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/xiaohuanxiong-quota", nil)
			client := xiaohuanxiongauth.NewClientWithBaseURL(nil, "", server.URL)
			auth := &coreauth.Auth{Metadata: map[string]any{"refresh_token": "refresh"}}
			(&Handler{}).fetchXiaohuanxiongQuota(ctx, client, auth, "expired")
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("got %d %s, want %d containing %q", rec.Code, rec.Body.String(), tc.wantStatus, tc.wantBody)
			}
		})
	}
}
