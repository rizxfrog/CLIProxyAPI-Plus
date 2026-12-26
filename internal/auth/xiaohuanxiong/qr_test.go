package xiaohuanxiong

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestXiaohuanxiongQRLogin(t *testing.T) {
	qr := NewQRLogin()
	u, err := url.Parse(qr.URL())
	if err != nil || u.Scheme != "https" || u.Host != "xiaohuanxiong.com" || u.Path != "/login/mp" || u.Query().Get("appname") != "商汤小浣熊官网" || u.Query().Get("code") != qr.code {
		t.Fatal("invalid scan URL")
	}
	if len(qr.code) != 32 || strings.Trim(qr.code, "0123456789abcdef") != "" || qr == NewQRLogin() {
		t.Fatal("invalid QR nonce")
	}
	for _, tc := range []struct {
		name, body, status string
		httpStatus         int
	}{
		{"pending", `{"code":0,"data":{"status":"pending"}}`, QRPending, 200},
		{"scanned", `{"code":0,"data":{"status":"logging","access_token":"ignore"}}`, QRScanned, 200},
		{"canceled", `{"code":0,"data":{"status":"canceled"}}`, QRCanceled, 200},
		{"incomplete", `{"code":0,"data":{"status":"success","access_token":" "}}`, QRPending, 200},
		{"invalid", `{"code":9,"data":{"status":"success","access_token":"ignore"}}`, QRPending, 200},
		{"temporary", "unavailable", QRPending, 503},
		{"denied", "sensitive", "", 403},
		{"success", `{"code":0,"data":{"status":"success","access_token":"access","refresh_token":"refresh","office_identity":"personal"}}`, QRSuccess, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.URL.RequestURI() != "/api/web/auth/v1/login_with_qrcode_code" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" || ojson.GetBytes(raw, "qrcode_code").String() != qr.code || len(ojson.ParseBytes(raw).Map()) != 1 {
					t.Error("unexpected poll request")
				}
				w.WriteHeader(tc.httpStatus)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			status, token, err := NewClientWithBaseURL(nil, "", server.URL).PollQRLogin(t.Context(), qr)
			if status != tc.status || (err != nil) != (tc.status == "") || (err != nil && strings.Contains(err.Error(), "sensitive")) {
				t.Fatalf("status=%q err=%v", status, err)
			}
			if tc.status == QRSuccess {
				if token == nil || token.AccessToken != "access" || token.RefreshToken != "refresh" || token.OfficeIdentity != "personal" {
					t.Fatal("incomplete token")
				}
			} else if token != nil {
				t.Fatal("unexpected token")
			}
		})
	}
}
