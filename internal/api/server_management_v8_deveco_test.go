package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type devEcoQuotaTransport func(*http.Request) (*http.Response, error)

func (f devEcoQuotaTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDevEcoV8QuotaAndAccessControl(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewDevEcoExecutor(cfg))
	a, err := manager.Register(t.Context(), &coreauth.Auth{ID: "quota-dev", Provider: "deveco", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "synthetic", "refresh_token": "test.payload.signature", "expired": time.Now().Add(30 * time.Minute).Format(time.RFC3339)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANAGEMENT_PASSWORD", "management-test")
	h := management.NewHandler(cfg, "", manager)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementV8Routes()
	calls := 0
	transport := devEcoQuotaTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/codeGenie/credit/query" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("unexpected management probe")
		}
		status, body := 200, `{"code":200,"data":{"availableCredit":42}}`
		if calls > 1 {
			status, body = 500, `{"message":"sensitive"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	for _, tc := range []struct {
		method, path string
		key          bool
		want         int
	}{
		{"POST", "deveco-login", false, 401}, {"GET", "deveco-quota", false, 401}, {"GET", "deveco-quota", true, 400}, {"GET", "deveco-quota?auth_index=unknown", true, 404},
		{"GET", "deveco-quota?auth_index=" + a.EnsureIndex(), true, 200}, {"GET", "deveco-quota?auth_index=" + a.EnsureIndex(), true, 502},
	} {
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
		req := httptest.NewRequestWithContext(ctx, tc.method, "/v8/management/"+tc.path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		if tc.key {
			req.Header.Set("Authorization", "Bearer management-test")
		}
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		if w.Code != tc.want || strings.Contains(w.Body.String(), "sensitive") || strings.Contains(w.Body.String(), "synthetic") {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
		if w.Code == 200 {
			body := ojson.ParseBytes(w.Body.Bytes())
			if body.Get("provider").String() != "deveco" || body.Get("windows.0.balance").Int() != 42 || !body.Get("observed_at").Exists() {
				t.Fatalf("invalid reading: %s", w.Body.String())
			}
		}
	}
	updated, _ := manager.GetByID(a.ID)
	if calls != 2 || updated.Quota.Exceeded || updated.Unavailable || !updated.NextRetryAfter.IsZero() {
		t.Fatal("quota probe altered scheduling or sent extra traffic")
	}
	// A rejected access token gets exactly one renewal via the shared manager.
	var paths []string
	recovery := devEcoQuotaTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		var body string
		switch r.URL.Path {
		case "/codeGenie/credit/query":
			if r.Header.Get("Authorization") == "Bearer fresh" {
				body = `{"code":200,"data":{"availableCredit":7}}`
			} else {
				body = `{"code":401}`
			}
		case "/authrouter/auth/api/jwToken/check":
			if r.Header.Get("refresh") != "true" || r.Header.Get("jwtToken") != "test.payload.signature" {
				t.Fatal("incorrect grant exchange")
			}
			body = `{"status":true,"userInfo":{"accessToken":"fresh","nationalCode":"CN","realName":true}}`
		case "/codeGenie/modelConfig":
			body = `{"code":200,"body":{"inner_models":[]}}`
		default:
			t.Fatal("unexpected recovery request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", recovery)
	req := httptest.NewRequestWithContext(ctx, "GET", "/v8/management/deveco-quota?auth_index="+a.EnsureIndex(), nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer management-test")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	updated, _ = manager.GetByID(a.ID)
	if w.Code != 200 || ojson.GetBytes(w.Body.Bytes(), "windows.0.balance").Int() != 7 || updated.Metadata["access_token"] != "fresh" || len(paths) != 4 {
		t.Fatalf("recovery: status=%d paths=%v body=%s", w.Code, paths, w.Body.String())
	}
}
