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
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"

	loomyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/loomy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func loomyAcquisitionRequest(fn gin.HandlerFunc, rt loomyTestTransport, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req.WithContext(context.WithValue(req.Context(), "cliproxy.roundtripper", rt))
	fn(c)
	return rec
}

func TestLoomyImportValidatesAndIsolatesAccounts(t *testing.T) {
	dir := t.TempDir()
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	h := NewHandler(&config.Config{AuthDir: dir}, "", manager)
	var calls []string
	rt := loomyTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != loomyauth.APIBase+"/models" || req.Method != http.MethodGet || req.Header.Get("Cookie") != "" {
			t.Errorf("unexpected import request: %s", req.URL)
		}
		session := req.Header.Get("token")
		calls = append(calls, session)
		if session == "secret-bad" {
			return jsonResponse(`{"code":"100002","desc":"secret-bad"}`), nil
		}
		return jsonResponse(`{"data":[]}`), nil
	})
	input := `{"bundle":{"accounts":[{"material":"secret-good","userId":"existing","webSession":"other=x; loomy_web_session=secret-cookie","base_url":"https://invalid.test","expires":2000000000},{"accessToken":"secret-bad"},{"token":"secret-good"},{"session":"invalid\nvalue"}]}}`
	body, err := json.Marshal(map[string]string{"input": input})
	if err != nil {
		t.Fatal(err)
	}
	rec := loomyAcquisitionRequest(h.PostLoomyImport, rt, string(body))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"imported":1`) || !strings.Contains(rec.Body.String(), `"failed":3`) || strings.Contains(rec.Body.String(), "secret-") {
		t.Fatalf("bad import result: %d %s", rec.Code, rec.Body)
	}
	if strings.Join(calls, ",") != "secret-good,secret-bad" {
		t.Fatalf("unexpected probes: %v", calls)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || !strings.HasPrefix(files[0].Name(), "loomy-import-") {
		t.Fatalf("import files: %v %v", files, err)
	}
	file := filepath.Join(dir, files[0].Name())
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err = json.Unmarshal(raw, &saved); err != nil || saved["base_url"] != loomyauth.APIBase || saved["userid"] == "existing" || saved["access_token"] != "secret-good" || saved["web_session"] != "secret-cookie" || saved["expired"] != time.Unix(2000000000, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("unexpected imported credential: %s (%v)", raw, err)
	}
	if _, err := manager.Register(t.Context(), &coreauth.Auth{ID: files[0].Name(), Provider: "loomy", Metadata: saved}); err != nil {
		t.Fatal(err)
	}
	rec = loomyAcquisitionRequest(h.PostLoomyImport, rt, `{"input":"secret-good"}`)
	files, err = os.ReadDir(dir)
	if err != nil || len(files) != 1 || rec.Code != 200 {
		t.Fatalf("reimport duplicated account: %v %v", files, err)
	}
	raw, err = os.ReadFile(file)
	if err != nil || !strings.Contains(string(raw), "secret-cookie") {
		t.Fatalf("reimport lost website session: %v", err)
	}
}

func TestLoomyImportPluginMapSkipsOtherProviders(t *testing.T) {
	rows := loomyImportRows(`{"other":{"token":"foreign"},"loomy#2":{"access":"second"},"loomy":{"access_token":"first"}}`)
	if len(rows) != 2 {
		t.Fatalf("bad plugin selection: %v", rows)
	}
	for i, want := range []string{"first", "second"} {
		entry, problem := parseLoomyCredential(rows[i])
		if problem != "" || entry.token.Session != want {
			t.Fatalf("entry %d: %s %s", i, entry.token.Session, problem)
		}
	}
}

func TestLoomyWeChatBindingAndReplay(t *testing.T) {
	for _, mode := range []string{"skip", "bind"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			h := NewHandler(&config.Config{AuthDir: dir}, "", nil)
			fn := h.LoomyWeChatHandler()
			polls := 0
			rt := loomyTestTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/connect/qrconnect":
					return jsonResponse(`<img src="/connect/qrcode/uuid-test">`), nil
				case "/connect/qrcode/uuid-test":
					return jsonResponse("\x89PNG" + strings.Repeat("x", 200)), nil
				case "/connect/l/qrconnect":
					polls++
					if polls == 1 {
						return jsonResponse(`window.wx_errcode=404;`), nil
					}
					if req.URL.Query().Get("last") != "404" {
						t.Error("lost last WeChat status")
					}
					return jsonResponse(`window.wx_errcode=405;window.wx_code='private-code';`), nil
				case "/login/thirdAccount/bind/auth":
					if mode == "skip" {
						return jsonResponse(`{"code":"000000","data":{"bind":1,"rcode":"private-bind"}}`), nil
					}
					return jsonResponse(`{"code":"000000","data":{"bind":0,"rcode":"private-bind"}}`), nil
				case "/login/thirdAccount/bind/sendMsg":
					return jsonResponse(`{"code":"000000","data":{"msgid":"private-msg"}}`), nil
				case "/login/thirdAccount/bind/checkCode", "/login/thirdAccount/bind/skip":
					body, _ := io.ReadAll(req.Body)
					if !strings.Contains(string(body), "private-bind") || (mode == "bind" && !strings.Contains(string(body), "private-msg")) {
						t.Error("lost server-side bind context")
					}
					return jsonResponse(`{"code":"000000","data":{"userid":"verified","session":"private-session"}}`), nil
				default:
					t.Errorf("unexpected path %s", req.URL.Path)
					return jsonResponse(`{}`), nil
				}
			})
			state := ""
			step := func(action string, code int, status string) {
				t.Helper()
				rec := loomyAcquisitionRequest(fn, rt, `{"action":"`+action+`","state":"`+state+`","phone":"+8613800000000","code":"123456"}`)
				var data map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil || rec.Code != code || (status != "" && data["status"] != status) || strings.Contains(rec.Body.String(), "private-") {
					t.Fatalf("%s: %d %s", action, rec.Code, rec.Body)
				}
				if action == "start" {
					state, _ = data["state"].(string)
					if state == "" || data["qr_image"] == nil {
						t.Fatal("missing QR challenge")
					}
				}
			}
			step("start", 200, "waiting")
			step("send", 400, "")
			step("poll", 200, "scanned")
			if mode == "bind" {
				step("poll", 200, "bind")
				step("verify", 400, "")
				step("send", 200, "sent")
				step("send", 429, "")
				step("verify", 200, "ok")
			} else {
				step("poll", 200, "ok")
			}
			step("poll", 410, "")
			step("verify", 410, "")
			raw, err := os.ReadFile(filepath.Join(dir, loomyAuthFileName(&loomyauth.TokenData{UserID: "verified"})))
			if err != nil || !strings.Contains(string(raw), "private-session") {
				t.Fatalf("missing verified session: %v", err)
			}
		})
	}
}

func TestLoomyWeChatCancelInterruptsPoll(t *testing.T) {
	h := NewHandler(&config.Config{AuthDir: t.TempDir()}, "", nil)
	flow := &loomyScan{uuid: "test-uuid", expires: time.Now().Add(time.Minute), timer: time.NewTimer(time.Minute)}
	defer flow.timer.Stop()
	scans := &loomyScans{pending: map[string]*loomyScan{"active": flow, "stale": {expires: time.Now().Add(-time.Minute)}}}
	fn := func(c *gin.Context) { scans.handle(h, c) }
	started := make(chan struct{})
	rt := loomyTestTransport(func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	if rec := loomyAcquisitionRequest(fn, rt, `{"action":"poll","state":"stale"}`); rec.Code != 410 {
		t.Fatalf("expired state: %d", rec.Code)
	}
	done := make(chan int, 1)
	go func() { done <- loomyAcquisitionRequest(fn, rt, `{"action":"poll","state":"active"}`).Code }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("poll not dispatched")
	}
	if rec := loomyAcquisitionRequest(fn, rt, `{"action":"poll","state":"active"}`); rec.Code != 409 {
		t.Fatalf("parallel poll: %d", rec.Code)
	}
	if rec := loomyAcquisitionRequest(fn, rt, `{"action":"cancel","state":"active"}`); rec.Code != 200 {
		t.Fatalf("cancel: %d", rec.Code)
	}
	select {
	case code := <-done:
		if code != 410 {
			t.Fatalf("late poll: %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poll not cancelled")
	}
}
