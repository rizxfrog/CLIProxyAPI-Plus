package auth

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestDevEcoLoginPersistRefreshAndReload(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	cfg := &config.Config{AuthDir: t.TempDir()}
	jwt := "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"userId":9007199254740993,"userName":"Alice"}`)) + ".sig"
	const proxy = "http://proxy.invalid:8000"
	catalog, access := "model-one", "first"
	var renew, unavailable, revoked bool
	client := &http.Client{Transport: stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		var body string
		switch r.URL.Path {
		case "/authrouter/auth/api/jwToken/check":
			if r.Header.Get("jwtToken") != jwt || (r.Header.Get("refresh") == "true") != renew {
				t.Fatal("wrong durable credential or renewal mode")
			}
			if revoked {
				status = http.StatusForbidden
			}
			body = `{"status":true,"userInfo":{"accessToken":"` + access + `","refreshToken":"not-the-JWT","nationalCode":"CN","realName":true}}`
		case "/codeGenie/modelConfig":
			if r.Header.Get("Authorization") != "Bearer "+access {
				t.Fatal("catalog was not fetched with the new access token")
			}
			if unavailable {
				status = http.StatusServiceUnavailable
			}
			body = `{"code":200,"body":{"inner_models":[{"protocol":"openai","group_name":"Test","model_configs":[{"id":1,"model_id":"` + catalog + `","tool_call_mode":"tool_calls","context_window":8192,"output":"1024"}]}]}}`
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	store := NewFileTokenStore()
	manager := NewManager(store, DevEcoAuthenticator{Client: client})
	login, saved, err := manager.Login(t.Context(), "deveco", cfg, &LoginOptions{
		NoBrowser: true, ProxyURL: proxy, Metadata: map[string]string{"jwt": `{"jwtToken":"` + jwt + `"}`},
	})
	if err != nil || saved == "" {
		t.Fatalf("JWT import failed: %v", err)
	}
	if strings.Contains(saved, jwt) || login.Label != "Alice" || login.Metadata["account_id"] != "9007199254740993" {
		t.Fatal("account identity was lost or exposed")
	}
	reload := func() *coreauth.Auth {
		t.Helper()
		fresh := NewFileTokenStore()
		fresh.SetBaseDir(cfg.AuthDir)
		records, errList := fresh.List(t.Context())
		if errList != nil || len(records) != 1 {
			t.Fatalf("reload: %v (%d records)", errList, len(records))
		}
		a := records[0]
		if a.ID != login.ID || a.Provider != "deveco" || a.AuthKind() != coreauth.AuthKindOAuth || a.ProxyURL != proxy || a.Metadata["refresh_token"] != jwt || a.Metadata["access_token"] != access || a.LastRefreshedAt.IsZero() || DevEcoNeedsRefresh(a) {
			t.Fatal("saved credential did not round trip")
		}
		if _, ok := deveco.ModelFor(a.Metadata, catalog); !ok {
			t.Fatal("catalog did not survive a restart")
		}
		return a
	}
	current := reload()
	lead := coreauth.ProviderRefreshLead(current.Provider, nil)
	expiry, ok := current.ExpirationTime()
	if !ok || lead == nil || *lead != 5*time.Minute || expiry.Sub(current.LastRefreshedAt) < 29*time.Minute || expiry.Sub(current.LastRefreshedAt) > 30*time.Minute {
		t.Fatal("wrong refresh schedule")
	}
	current.Metadata["expired"] = time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339)
	if !DevEcoNeedsRefresh(current) {
		t.Fatal("near-expiry access token remained usable")
	}
	renew, access, catalog = true, "second", "model-two"
	out, err := RefreshCredential(t.Context(), cfg, current, client)
	if err != nil || !out.Acquired || out.Auth == nil || current.Metadata["access_token"] != "first" {
		t.Fatalf("SDK renewal failed or mutated the original: %v", err)
	}
	if _, errSave := store.Save(t.Context(), out.Auth); errSave != nil {
		t.Fatal(errSave)
	}
	current = reload()
	unavailable, access = true, "third"
	next, err := RefreshDevEco(t.Context(), client, current)
	if err != nil || next.Metadata["access_token"] != access || next.Metadata["refresh_token"] != jwt {
		t.Fatalf("discovery outage invalidated a good token: %v", err)
	}
	if _, okModel := deveco.ModelFor(next.Metadata, catalog); !okModel {
		t.Fatal("discovery outage discarded the last catalog")
	}
	revoked = true
	if result, errRefresh := RefreshDevEco(t.Context(), client, next); result != nil || !coreauth.IsTerminalCredentialRefresh(next, errRefresh) {
		t.Fatal("revoked DevEco JWT was not terminal")
	}
}

func TestDevEcoEmbeddedLoginRefusesMalformedJWT(t *testing.T) {
	_, _, err := NewDefaultManager(nil).Login(t.Context(), "deveco", nil, &LoginOptions{Metadata: map[string]string{"jwt": "invalid"}})
	if err != deveco.ErrInvalidJWT {
		t.Fatalf("embedded login did not reject malformed JWT: %v", err)
	}
}
