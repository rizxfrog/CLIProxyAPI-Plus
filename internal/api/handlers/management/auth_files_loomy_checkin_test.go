package management

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestLoomyWebSessionSurvivesReloadAndNeverReplacesGateway(t *testing.T) {
	dir := t.TempDir()
	const id = "loomy-user.json"
	if err := os.WriteFile(filepath.Join(dir, id), []byte(`{"type":"loomy","access_token":"gateway-secret","userid":"123"}`), 0600); err != nil {
		t.Fatal(err)
	}
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	h := &Handler{cfg: &config.Config{AuthDir: dir}, tokenStore: store}
	load := func() string {
		h.authManager = coreauth.NewManager(store, nil, nil)
		if err := h.authManager.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
		auth, ok := h.authManager.GetByID(id)
		if !ok || auth.Metadata["access_token"] != "gateway-secret" {
			t.Fatal("lost gateway credential")
		}
		return auth.EnsureIndex()
	}
	index := load()
	calls := 0
	rt := loomyTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Cookie") != "loomy_web_session=web-secret" || r.Header.Get("token") != "" || r.Header.Get("Authorization") != "" {
			t.Fatal("incorrect check-in credentials")
		}
		body, _ := io.ReadAll(r.Body)
		var submitted struct {
			Date string `json:"businessDate"`
		}
		if json.Unmarshal(body, &submitted) != nil || submitted.Date == "" {
			t.Fatal("missing business date")
		}
		return jsonResponse(`{"success":true,"data":{"dailyCheckIn":{"status":"claimed","businessDate":"` + submitted.Date + `"}}}`), nil
	})
	post := func(handler gin.HandlerFunc, fields string, want int) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"auth_index":"`+index+`"`+fields+`}`))
		r = r.WithContext(context.WithValue(r.Context(), "cliproxy.roundtripper", rt))
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		handler(c)
		body := w.Body.String()
		if w.Code != want || strings.Contains(body, "secret") {
			t.Fatalf("unexpected status or leaked secret (HTTP %d)", w.Code)
		}
		return body
	}
	post(h.PostLoomyCheckIn, "", 400)
	post(h.PostLoomyWebSession, `,"web_session":"other=discard; loomy_web_session=web-secret"`, 200)
	post(h.PostLoomyWebSession, `,"web_session":"bad\r\nX: injected"`, 400)
	post(h.PostLoomyWebSession, "", 400)
	index = load()
	if body := post(h.PostLoomyCheckIn, "", 200); !strings.Contains(body, `"status":"done"`) || !strings.Contains(body, `"business_date"`) {
		t.Fatal("missing check-in confirmation")
	}
	post(h.PostLoomyWebSession, `,"web_session":""`, 200)
	index = load()
	post(h.PostLoomyCheckIn, "", 400)
	if calls != 1 {
		t.Fatalf("expected one manual check-in, got %d", calls)
	}
}
