package management

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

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
