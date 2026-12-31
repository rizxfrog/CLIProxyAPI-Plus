package deveco

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type loginTransport func(*http.Request) (*http.Response, error)

func (f loginTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDevEcoExchangeAndRealNameRecheck(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	var calls int
	client := &http.Client{Transport: loginTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.Scheme+"://"+r.URL.Host != BaseURL || r.Header.Get("Accept-Language") != "zh-CN" || !strings.Contains(r.UserAgent(), "Chrome/131.") {
			t.Fatal("incorrect auth request")
		}
		var body string
		switch calls {
		case 1:
			q := r.URL.Query()
			if r.URL.Path != "/authrouter/auth/api/temptoken/check" || q.Get("tempToken") != "test+token" || q.Get("site") != "CN" || q.Get("appid") != "1008" || q.Get("version") != "1.0.0" {
				t.Fatal("incorrect tempToken exchange")
			}
			body = "  one.two.three\n"
		case 2, 3:
			if r.URL.Path != "/authrouter/auth/api/jwToken/check" || r.Header.Get("jwtToken") != "one.two.three" || r.URL.RawQuery != "" {
				t.Fatal("incorrect JWT check")
			}
			if calls == 2 && r.Header.Get("refresh") == "false" {
				body = `{"status":true,"userInfo":{"nationalCode":"cn ","accessToken":"old","realName":false}}`
			} else if calls == 3 && r.Header.Get("refresh") == "true" {
				body = `{"status":true,"userInfo":{"nationalCode":"CN","accessToken":"new","realName":"true"}}`
			} else {
				t.Fatal("unexpected refresh order")
			}
		default:
			t.Fatal("unexpected retry")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	jwt, err := Exchange(t.Context(), client, "test+token&other=1")
	if err != nil {
		t.Fatal(err)
	}
	access, err := AccessToken(t.Context(), client, jwt, false)
	if err != nil || access != "new" {
		t.Fatalf("unverified token was not replaced: %v", err)
	}
}

func TestDevEcoRejectionsAndRedaction(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	for _, tc := range []struct {
		status   int
		body     string
		terminal bool
	}{
		{200, `{"status":false}`, true},
		{200, `{"status":true,"userInfo":{"nationalCode":"HK","accessToken":"sensitive","realName":true}}`, true},
		{200, `{"status":true,"userInfo":{"nationalCode":"CN","accessToken":"sensitive","realName":false}}`, true},
		{401, "sensitive", true}, {403, "sensitive", true}, {503, "sensitive", false}, {200, "not-json", false}, {302, "", false},
	} {
		client := &http.Client{Transport: loginTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "other.invalid" {
				t.Fatal("JWT followed a redirect")
			}
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://other.invalid"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		_, err := AccessToken(t.Context(), client, "header.sensitive.sig", true)
		var failure interface{ IsTerminalRefreshError() bool }
		if err == nil || strings.Contains(err.Error(), "sensitive") || (errors.As(err, &failure) && failure.IsTerminalRefreshError()) != tc.terminal {
			t.Fatalf("incorrect error handling for HTTP %d", tc.status)
		}
	}
	client := &http.Client{Transport: loginTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("sensitive transport diagnostic")
	})}
	if _, err := Exchange(t.Context(), client, "sensitive"); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("temporary token exposed on transport error")
	}
}

func TestDevEcoCallbackStateAndReplay(t *testing.T) {
	results := make(chan callbackResult, 1)
	handler := callbackHandler("expected", results)
	for _, invalid := range []string{"code=wrong&quit=true", "code=expected&code=bad", "code=expected&siteId=1&siteId=2"} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, "/callback?"+invalid, nil))
		if w.Code != 400 || len(results) != 0 {
			t.Fatal("invalid state consumed the login")
		}
	}
	form := url.Values{"code": {"expected"}, "siteId": {"1"}, "tempToken": {"abc+123"}}
	for _, expected := range []int{302, 409} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/callback", strings.NewReader(form.Encode())))
		if w.Code != expected {
			t.Fatalf("callback status = %d, want %d", w.Code, expected)
		}
	}
	if callback := <-results; callback.err != nil || callback.token != "abc+123" {
		t.Fatal("did not preserve form token")
	}
	for _, query := range []string{"quit=access_denied", "quit=true", "siteId=1", "siteId=2&tempToken=bad"} {
		w := httptest.NewRecorder()
		callbackHandler("expected", results)(w, httptest.NewRequest(http.MethodGet, "/callback?code=expected&"+query, nil))
		if w.Header().Get("Location") != BaseURL+"/console/DevEcoCode/loginFailed" || (<-results).err == nil {
			t.Fatal("invalid callback accepted")
		}
	}
}

func TestDevEcoLoginCancellationClosesListener(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	login := &BrowserLogin{State: "state", listener: listener}
	if _, err = login.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled login did not exit")
	}
	if errClose := listener.Close(); !errors.Is(errClose, net.ErrClosed) {
		t.Fatal("listener survived cancellation")
	}
}

func TestDevEcoPolicyAndJWTInput(t *testing.T) {
	for _, zone := range []string{"Europe/London", "Atlantic/Canary", "Asia/Yerevan", ":/usr/share/zoneinfo/Europe/Paris"} {
		t.Setenv("TZ", zone)
		if CheckRegion() == nil {
			t.Fatalf("allowed restricted zone %s", zone)
		}
	}
	t.Setenv("TZ", "Asia/Shanghai")
	dir := t.TempDir()
	for _, env := range []string{"HOME", "USERPROFILE", "XDG_STATE_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(env, dir)
	}
	if _, err := StartBrowser(0); err == nil || !strings.Contains(err.Error(), "agreements") {
		t.Fatal("browser login did not require DevEco consent")
	}
	if err := os.Mkdir(filepath.Join(dir, "deveco"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "deveco", "product-agreement.json"), []byte(`{"version":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !agreementsAccepted() {
		t.Fatal("DevEco agreement was not recognized")
	}
	for _, input := range []string{"a.b.c", `{"jwtToken":"a.b.c"}`, `{"jwt":"a.b.c"}`, `{"refresh":"a.b.c"}`} {
		if got, err := JWT(input); err != nil || got != "a.b.c" {
			t.Fatal("valid headless credential rejected")
		}
	}
	for _, input := range []string{"", "a.b", ".b.c", "a.b.c.d", "a.b.c\nheader: value", `{"other":"a.b.c"}`, `{"jwt":"a.b.c"`} {
		if _, err := JWT(input); !errors.Is(err, ErrInvalidJWT) {
			t.Fatal("malformed headless input accepted")
		}
	}
}
