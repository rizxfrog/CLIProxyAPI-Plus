package management

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

func devEcoLoginRequest(t *testing.T, router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var response string
		status := http.StatusOK
		switch r.URL.Path {
		case "/authrouter/auth/api/temptoken/check":
			if r.URL.Query().Get("tempToken") != "secret-temp" {
				return nil, errors.New("wrong temporary token")
			}
			response = "test.synthetic.secret"
		case "/authrouter/auth/api/jwToken/check":
			if r.Header.Get("jwtToken") != "test.synthetic.secret" {
				status = http.StatusUnauthorized
				response = "sensitive"
			} else {
				response = `{"status":true,"userInfo":{"nationalCode":"CN","accessToken":"secret-access","realName":true}}`
			}
		case "/codeGenie/modelConfig":
			response = `{"code":200,"body":{"inner_models":[{"protocol":"openai","group_name":"Test","model_configs":[{"id":1,"model_id":"test-model","context_window":4096,"output":"1024","tool_call_mode":"tool_calls"}]}]}}`
		default:
			return nil, errors.New("unexpected auth request")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "sensitive") {
		t.Fatal("credential leaked to management response")
	}
	return w
}

func TestDevEcoManagementLogin(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	for _, method := range []string{"browser", "headless"} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			store := sdkAuth.NewFileTokenStore()
			h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
			router := gin.New()
			router.POST("/v8/management/deveco-login", h.PostDevEcoLogin)
			router.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
			router.GET("/status", h.GetAuthStatus)
			if method == "headless" {
				for body, expected := range map[string]int{
					`{"jwt":"invalid"}`:               400,
					`{"jwt":"bad.synthetic.secret"}`:  403,
					`{"jwt":"test.synthetic.secret"}`: 200,
				} {
					w := devEcoLoginRequest(t, router, http.MethodPost, "/v8/management/deveco-login", body)
					if w.Code != expected {
						t.Fatalf("JWT login returned %d, want %d", w.Code, expected)
					}
				}
			} else {
				stateDir := t.TempDir()
				t.Setenv("XDG_STATE_HOME", stateDir)
				if err := os.Mkdir(filepath.Join(stateDir, "deveco"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(stateDir, "deveco", "product-agreement.json"), []byte(`{"version":"1"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				w := devEcoLoginRequest(t, router, http.MethodGet, "/v8/management/oauth/auth-url?provider=deveco", "")
				if w.Code != http.StatusOK {
					t.Fatalf("start: %d %s", w.Code, w.Body.String())
				}
				response := ojson.ParseBytes(w.Body.Bytes())
				state := response.Get("state").Str
				defer CancelOAuthSession(state)
				authorize, err := url.Parse(response.Get("url").Str)
				if err != nil || len(state) != 32 || authorize.Scheme+"://"+authorize.Host+authorize.Path != deveco.BaseURL+"/console/DevEcoIDE/apply" || authorize.Query().Get("code") != state || authorize.Query().Get("appid") != "1008" {
					t.Fatal("wrong browser URL or state")
				}
				if pending := performOAuthStatusRequest(t, router, state); pending.Status != "wait" {
					t.Fatal("browser login did not wait for the loopback callback")
				}
				if _, errWrite := WriteOAuthCallbackFileForPendingSession(dir, "deveco", state, "wrong", ""); errWrite == nil {
					t.Fatal("generic code callback accepted for a loopback-only grant")
				}
				client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				callback := "http://127.0.0.1:" + authorize.Query().Get("port") + "/callback?code=" + state + "&siteId=1&tempToken=secret-temp"
				res, err := client.Get(callback)
				if err != nil {
					t.Fatal("loopback request failed")
				}
				if errClose := res.Body.Close(); errClose != nil {
					t.Fatal(errClose)
				}
				if res.StatusCode != 302 || res.Header.Get("Location") != deveco.BaseURL+"/console/DevEcoCode/loginSuccess" {
					t.Fatal("wrong callback redirect")
				}
				if status := waitForOAuthStatus(t, router, state); status.Status != "ok" {
					t.Fatalf("browser login failed: %s", status.Error)
				}
			}
			records, err := store.List(t.Context())
			if err != nil || len(records) != 1 || records[0].Provider != "deveco" || records[0].Metadata["refresh_token"] != "test.synthetic.secret" || records[0].Metadata["access_token"] != "secret-access" {
				t.Fatal("management login failed to persist checked DevEco credentials")
			}
		})
	}
}

func TestDevEcoCancelledSessionCannotSave(t *testing.T) {
	store := newOAuthSessionStore(time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.registerBuiltin("state", "deveco", "", oauthSession{cancelLogin: cancel})
	if !store.Cancel("state") || ctx.Err() == nil || store.claimCommit("state", "deveco") {
		t.Fatal("cancelled login continued or could still commit")
	}
}
