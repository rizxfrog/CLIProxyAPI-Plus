package trae

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestConfigIdentityReusesUnclaimedEntry(t *testing.T) {
	cfg := &config.Config{
		TraeKey: []config.TraeKey{
			{APIKey: "existing-token", MachineID: "bound-machine", DeviceID: "bound-device"},
			{MachineID: "aha-machine", DeviceID: "4241644404954854"},
		},
	}
	machineID, deviceID := ConfigIdentity(cfg)
	if machineID != "aha-machine" {
		t.Fatalf("machine id = %q, want aha-machine", machineID)
	}
	if deviceID != "4241644404954854" {
		t.Fatalf("device id = %q, want 4241644404954854", deviceID)
	}
}

func TestConfigIdentitySkipsAuthenticatedEntries(t *testing.T) {
	cfg := &config.Config{
		TraeKey: []config.TraeKey{
			{APIKey: "existing-token", MachineID: "bound-machine", DeviceID: "bound-device"},
		},
	}
	machineID, deviceID := ConfigIdentity(cfg)
	if machineID != "" || deviceID != "" {
		t.Fatalf("identity = (%q,%q), want empty when only authenticated entries exist", machineID, deviceID)
	}
}

func TestBuildLoginURLWithIdentityUsesProvidedValues(t *testing.T) {
	client := NewClient(nil)
	login, errBuild := client.BuildLoginURLWithIdentity("machine-1", "4241644404954854")
	if errBuild != nil {
		t.Fatalf("BuildLoginURLWithIdentity error: %v", errBuild)
	}
	if login.MachineID != "machine-1" || login.DeviceID != "4241644404954854" {
		t.Fatalf("identity = (%q,%q), want (machine-1,4241644404954854)", login.MachineID, login.DeviceID)
	}
	parsed, errParse := url.Parse(login.URL)
	if errParse != nil {
		t.Fatalf("parse login url: %v", errParse)
	}
	query := parsed.Query()
	if query.Get("device_id") != "4241644404954854" {
		t.Fatalf("device_id = %q, want 4241644404954854", query.Get("device_id"))
	}
	if query.Get("machine_id") != "machine-1" {
		t.Fatalf("machine_id = %q, want machine-1", query.Get("machine_id"))
	}
}

func TestBuildLoginURLGeneratesDesktopIdentity(t *testing.T) {
	client := NewClient(nil)
	login, errBuild := client.BuildLoginURL()
	if errBuild != nil {
		t.Fatalf("BuildLoginURL error: %v", errBuild)
	}
	if len(login.MachineID) != 64 || len(login.DeviceID) != 15 || strings.Trim(login.DeviceID, "0123456789") != "" {
		t.Fatalf("generated identity should match CN desktop format, got machine=%q device=%q", login.MachineID, login.DeviceID)
	}
	if strings.TrimSpace(login.State) == "" {
		t.Fatal("state should not be empty")
	}
}

func TestLegacyOAuthUsesCNClientIdentity(t *testing.T) {
	client := NewClient(nil)
	client.httpClient.Transport = traeTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("User-Agent") != "TraeClient/TTNet" || req.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected OAuth headers: %v", req.Header)
		}
		var response string
		switch req.URL.Path {
		case "/cloudide/api/v3/trae/oauth/ExchangeToken":
			if _, ok := req.Header["X-Cloudide-Token"]; ok {
				t.Fatal("unbound exchange must not include a Cloudide token")
			}
			response = `{"Result":{"Token":"access","RefreshToken":"new-refresh","TokenExpireAt":1900000000000}}`
		case "/cloudide/api/v3/trae/GetUserInfo":
			body, err := io.ReadAll(req.Body)
			if err != nil || ojson.ParseBytes(body).Get("IDEVersion").String() != "3.4.38" || req.Header.Get("X-Cloudide-Token") != "access" {
				t.Fatalf("incorrect account request: %s, %v", body, err)
			}
			response = `{"Result":{"UserID":"42"}}`
		default:
			t.Fatalf("unexpected OAuth endpoint: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	token, err := client.ExchangeToken(t.Context(), "refresh")
	if err != nil {
		t.Fatal(err)
	}
	uid, _, _, err := client.GetUserInfo(t.Context(), token.AccessToken)
	if err != nil || uid != "42" {
		t.Fatalf("account lookup: %q, %v", uid, err)
	}
}

func TestTraeLegacyDesktopIdentity(t *testing.T) {
	machine, device := DesktopIdentity("uid", "old-machine", "legacy")
	if len(machine) != 64 || len(device) != 15 || strings.Trim(device, "0123456789") != "" {
		t.Fatalf("identity %s %s", machine, device)
	}
	if m, d := DesktopIdentity("uid", machine, device); m != machine || d != device {
		t.Fatal("rotated valid identity")
	}
	if m, d := DesktopIdentity("other", "old-machine", "legacy"); m == machine || d == device {
		t.Fatal("shared identity")
	}
}
