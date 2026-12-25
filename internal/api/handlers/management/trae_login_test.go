package management

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"

	traeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/trae"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

func TestTraeV8CallbackWithoutStateEcho(t *testing.T) {
	dir := t.TempDir()
	h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: sdkAuth.NewFileTokenStore()}
	start := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(start)
	c.Request = httptest.NewRequest(http.MethodGet, "/v8/management/oauth/start?provider=trae", nil)
	h.StartOAuthV8(c)
	session := ojson.NewDoc(start.Body.Bytes())
	state := session.Get("state").String()
	login, err := url.Parse(session.Get("url").String())
	if err != nil || state == "" || start.Code != http.StatusOK {
		t.Fatal("could not start TRAE login")
	}
	t.Cleanup(func() { CompleteOAuthSession(state) })
	callback := login.Query().Get("auth_callback_url") + "?authCodeInfo=" + url.QueryEscape(`{"AuthCode":"test-code"}`)

	var exchanges int
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		exchanges++
		body, errRead := io.ReadAll(r.Body)
		doc := ojson.NewDoc(body)
		if errRead != nil || r.URL.Path != traeauth.ExchangeV3Path || doc.Get("AuthCode").String() != "test-code" || doc.Get("CodeVerifier").String() == "" {
			t.Fatal("unexpected token exchange")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"Result":{"UserID":"42","Token":"access","RefreshToken":"refresh"}}`))}, nil
	})
	submit := func(s string) int {
		t.Helper()
		body, errMarshal := json.Marshal(map[string]string{"state": s, "redirect_url": callback})
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v8/management/trae-auth-callback", bytes.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		h.PostTraeAuthCallback(ctx)
		return recorder.Code
	}
	if status := submit(""); status != http.StatusBadRequest || exchanges != 0 {
		t.Fatalf("missing management state: status %d, exchanges %d", status, exchanges)
	}
	if status := submit(state); status != http.StatusOK || exchanges != 1 {
		t.Fatalf("missing callback echo: status %d, exchanges %d", status, exchanges)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "trae-42.json"))
	if err != nil {
		t.Fatal(err)
	}
	saved := ojson.NewDoc(raw)
	if saved.Get("uid").String() != "42" || saved.Get("device_id").String() != session.Get("device").String() || saved.Get("trae_device_private_key").String() == "" {
		t.Fatal("credential missing its original session binding")
	}
	if status := submit(state); status != http.StatusConflict || exchanges != 1 {
		t.Fatalf("replayed callback: status %d, exchanges %d", status, exchanges)
	}
}

func TestTraeV8LoginSession(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v8/management/oauth/start?provider=trae", nil)
	h := &Handler{cfg: &config.Config{}}
	h.StartOAuthV8(c)
	doc := ojson.NewDoc(recorder.Body.Bytes())
	state := doc.Get("state").String()
	login, err := url.Parse(doc.Get("url").String())
	if err != nil || state == "" || login.Query().Get("code_challenge_method") != "S256" || login.Query().Get("login_trace_id") != state {
		t.Fatalf("missing v8 login challenge, status %d", recorder.Code)
	}
	session, ok := oauthSessions.Get(state)
	if !ok || session.traeLogin == nil || session.traeLogin.DeviceID != doc.Get("device").String() {
		t.Fatal("missing server identity")
	}
	if strings.Contains(recorder.Body.String(), "verifier") || len(session.Metadata) > 0 {
		t.Fatal("exposed login material")
	}
	CompleteOAuthSession(state)
	session, _ = oauthSessions.Get(state)
	if session.traeLogin != nil {
		t.Fatal("completed session retains login material")
	}
}
