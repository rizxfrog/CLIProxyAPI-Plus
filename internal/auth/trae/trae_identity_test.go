package trae

import (
	"net/url"
	"strings"
	"testing"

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

func TestBuildLoginURLGeneratesUsableIdentity(t *testing.T) {
	client := NewClient(nil)
	login, errBuild := client.BuildLoginURL()
	if errBuild != nil {
		t.Fatalf("BuildLoginURL error: %v", errBuild)
	}
	// The machine id stays hex32, but the device id must have the AHA shape the
	// SOLO agent gateway accepts: 16 decimal digits. A hex device id makes the
	// gateway answer code=4011 to every chat request.
	if len(login.MachineID) != 32 {
		t.Fatalf("machine id should be hex32, got %q", login.MachineID)
	}
	if len(login.DeviceID) != 16 {
		t.Fatalf("device id should be 16 digits, got %q", login.DeviceID)
	}
	if got := DeviceHeaderID(login.DeviceID); got != login.DeviceID {
		t.Fatalf("generated device id %q is not accepted as X-Device-Id", login.DeviceID)
	}
	if strings.TrimSpace(login.State) == "" {
		t.Fatal("state should not be empty")
	}
}
