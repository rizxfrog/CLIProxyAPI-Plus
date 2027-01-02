package trae

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestTraeCheckinSelectsMatchingProfile(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(key, home)
	}
	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"Trae CN":      `{"iCubeAuthInfo://icube-dc:11111111":true,"iCubeAuthInfo://icube.cloudide":"{\"userId\":\"other\"}"}`,
		"TRAE SOLO CN": `{"iCubeAuthInfo://icube-dc:12345678901234567890":true,"iCubeAuthInfo://icube.cloudide":"{\"userId\":\"mine\",\"token\":\"desktop\"}"}`,
	} {
		dir := filepath.Join(root, name, "User", "globalStorage")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "storage.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	meta := map[string]any{"uid": "mine", "access_token": "proxy", "device_id": "oauth-hex"}
	build := func(custom http.Header) http.Header {
		t.Helper()
		h, err := CheckinHeaders(CheckinCredentialsFromMetadata(meta, nil), custom)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := build(nil)
	if h.Get("X-Device-Id") != "12345678901234567890" || h.Get("Authorization") != "Cloud-IDE-JWT proxy" || h.Get("X-Device-Brand") != "" {
		t.Fatal("desktop device or token crossed accounts")
	}
	meta["uid"] = "missing"
	if _, err := CheckinHeaders(CheckinCredentialsFromMetadata(meta, nil), nil); !errors.Is(err, ErrCheckinDeviceID) {
		t.Fatal("unrelated profile accepted")
	}
	meta["uid"] = "mine"
	meta["checkin_device_id"] = "23456789"
	if build(nil).Get("X-Device-Id") != "23456789" || build(http.Header{"X-Device-Id": {"98765432"}}).Get("X-Device-Id") != "98765432" || meta["device_id"] != "oauth-hex" {
		t.Fatal("incorrect override priority or changed OAuth device")
	}
}

func TestTraeCheckinSkipsAmbiguousProfiles(t *testing.T) {
	for _, body := range []string{
		`{"iCubeAuthInfo://icube-dc:12345678":1,"iCubeAuthInfo://icube-dc:23456789":2,"iCubeAuthInfo://icube.cloudide":{"userId":"mine"}}`,
		`{"iCubeAuthInfo://icube-dc:12345678":1,"iCubeAuthInfo://icube.cloudide":"opaque"}`,
		`{"iCubeAuthInfo://icube-dc:1234567":1,"iCubeAuthInfo://icube.cloudide":{"userId":"mine"}}`,
		`{"iCubeAuthInfo://icube-dc:123456789012345678901":1,"iCubeAuthInfo://icube.cloudide":{"userId":"mine"}}`,
	} {
		if profileDevice([]byte(body), "mine") != "" {
			t.Fatal("accepted ambiguous or invalid profile")
		}
	}
}
