package checkin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type traeCheckinTransport struct {
	target *url.URL
	base   http.RoundTripper
	t      *testing.T
}

func (tr traeCheckinTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.trae.cn" {
		tr.t.Errorf("unexpected business host %s", req.URL.Host)
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme, clone.URL.Host = tr.target.Scheme, tr.target.Host
	clone.Host = tr.target.Host
	return tr.base.RoundTrip(clone)
}
func traeCheckinContext(t *testing.T, handler http.HandlerFunc) context.Context {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	return context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(traeCheckinTransport{target, server.Client().Transport, t}))
}

func TestTraeCheckinVerifiesClaimEvidence(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(key, home)
	}
	const ready = `{"enable":true,"checked_in":false}`
	const done = `{"checked_in":true,"credits":100,"extra_credits":100}`
	for _, scenario := range []struct {
		name, initial, claim, verified, outcome, reason string
		requests, credit                                int
	}{
		{"already_done", `{"data":{"checked_in":true,"credits":100}}`, "", "", OutcomeAlreadyDone, "", 1, 100},
		{"disabled", `{"enable":false}`, "", "", OutcomeUnavailable, "trae_checkin_inactive", 1, 0},
		{"denied_initial_status", `{"code":9074,"checked_in":true}`, "", "", OutcomeFailed, "trae_checkin_code_9074", 1, 0},
		{"malformed", `{"enable":true}`, "", "", OutcomeFailed, "trae_checkin_invalid_status", 1, 0},
		{"claim_then_checked_in", ready, `{"code":0}`, done, OutcomeSuccess, "", 3, 100},
		{"one_credit_only", ready, `{"credits":50,"extra_credits":50}`, done, OutcomeSuccess, "", 3, 50},
		{"extra_only", ready, `{"extra_credits":"25"}`, done, OutcomeSuccess, "", 3, 25},
		{"device_denied", ready, `{"code":9095}`, "", OutcomeUnavailable, "trae_checkin_code_9095", 2, 0},
		{"auth_denial", ready, `{"code":0,"message":"Not able to authenticate you"}`, "", OutcomeFailed, "trae_checkin_login_expired", 2, 0},
		{"nested_denial", `{"ResponseMetadata":{"Error":{"Code":"4011"}},"checked_in":true}`, "", "", OutcomeFailed, "trae_checkin_code_4011", 1, 0},
		{"rejected", `{"success":false,"checked_in":true}`, "", "", OutcomeFailed, "trae_checkin_rejected", 1, 0},
		{"claim_unconfirmed", ready, `{"code":"0"}`, ready, OutcomeUnavailable, "trae_checkin_unconfirmed", 3, 0},
		{"denied_recheck", ready, `{"code":0}`, `{"code":9,"checked_in":true}`, OutcomeUnavailable, "trae_checkin_code_9", 3, 0},
		{"unreadable_recheck", ready, `{"code":0}`, `not json`, OutcomeUnavailable, "trae_checkin_invalid_response", 3, 0},
		{"9074_never_retries_or_replaces_device", ready, `{"code":"9074","message":"sensitive-upstream-token"}`, "", OutcomeUnavailable, "trae_checkin_code_9074", 2, 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			requests, statuses := 0, 0
			ctx := traeCheckinContext(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Cloud-IDE-JWT synthetic-token" || r.Header.Get("X-Device-Id") != "1234567890123456" {
					t.Error("invalid auth, method or device identity")
				}
				if !strings.Contains(r.UserAgent(), "TRAE-SOLO-CN/"+r.Header.Get("X-App-Version")+" ") || r.Header.Get("X-Device-Type") == "" || r.Header.Get("X-OS-Version") == "" {
					t.Error("invalid growth request headers")
				}
				for _, key := range []string{"X-Machine-Id", "X-Market-Client-Id", "X-Helios", "X-Medusa", "X-Neptune", "X-Ide-Token"} {
					if r.Header.Get(key) != "" {
						t.Errorf("unexpected checkin header %s", key)
					}
				}
				body, _ := io.ReadAll(r.Body)
				response := ""
				switch r.URL.Path {
				case "/trae/api/v2/ug/checkin_credits/status":
					statuses++
					response = scenario.initial
					if statuses > 1 {
						response = scenario.verified
					}
					if string(body) != `{"req_source":1}` {
						t.Error("wrong status payload")
					}
				case "/trae/api/v2/ug/checkin_credits/claim":
					response = scenario.claim
					if string(body) != `{"req_source":1}` {
						t.Error("wrong claim payload")
					}
					if scenario.name == "device_denied" {
						w.WriteHeader(http.StatusForbidden)
					}
				default:
					t.Errorf("unexpected protocol path %s", r.URL.Path)
					w.WriteHeader(404)
				}
				if scenario.name == "claim_then_checked_in" {
					w.Header().Set("Content-Encoding", "br")
					encoder := brotli.NewWriter(w)
					_, _ = io.WriteString(encoder, response)
					if err := encoder.Close(); err != nil {
						t.Error(err)
					}
				} else {
					_, _ = io.WriteString(w, response)
				}
			})
			auth := &coreauth.Auth{Provider: "trae", Metadata: map[string]any{"access_token": "synthetic-token", "uid": "user-a", "device_id": "1234567890123456", "machine_id": strings.Repeat("a", 64), "api_host": "https://api.trae.com.cn", "base_url": "https://trae-api-cn.mchost.guru"}}
			result := NewTraeAdapter().CheckIn(ctx, nil, auth, nil, "2026-10-15")
			if result.Outcome != scenario.outcome || requests != scenario.requests || result.Message != scenario.reason || result.Credit != scenario.credit {
				t.Fatalf("result=%+v requests=%d", result, requests)
			}
			if strings.Contains(result.Message, "sensitive-upstream-token") {
				t.Fatal("raw response leaked")
			}
		})
	}
}

func TestTraeCheckinAccountHeadersAndDeviceOverridesRemainIsolated(t *testing.T) {
	ctx := traeCheckinContext(t, func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-Account")
		if uid != "user-a" && uid != "user-b" {
			t.Errorf("wrong account %q", uid)
		}
		if r.Header.Get("Authorization") != "Cloud-IDE-JWT token-"+uid || r.Header.Get("X-Device-Id") != "1234567890123456" || r.Header.Get("X-Device-Brand") != "brand-"+uid || r.Header.Get("X-App-Version") != "custom-version" {
			t.Errorf("lost or crossed account business headers for %s", uid)
		}
		_, _ = io.WriteString(w, `{"enable":true,"checked_in":true}`)
	})
	adapter := NewTraeAdapter()
	for _, uid := range []string{"user-a", "user-b"} {
		auth := &coreauth.Auth{Provider: "trae", Metadata: map[string]any{"auth": map[string]any{"accessToken": "token-" + uid, "deviceId": "hex-device-never-replaced"}, "account": map[string]any{"uid": uid}}}
		headers := http.Header{"X-Account": {uid}, "X-Device-Id": {"1234567890123456"}, "X-Device-Brand": {"brand-" + uid}, "X-App-Version": {"custom-version"}, "Authorization": {"untrusted-override"}}
		result := adapter.CheckIn(ctx, nil, auth, headers, "2026-10-15")
		if result.Outcome != OutcomeAlreadyDone {
			t.Fatalf("result=%+v", result)
		}
		if auth.Metadata["auth"].(map[string]any)["deviceId"] != "hex-device-never-replaced" {
			t.Fatal("device metadata was mutated")
		}
	}
}

func TestTraeCheckinBlocksMissingOrIncompatibleDevice(t *testing.T) {
	for _, device := range []string{"", "0123456789abcdef0123456789abcdef"} {
		auth := &coreauth.Auth{Provider: "trae", Metadata: map[string]any{"access_token": "synthetic-token", "device_id": device}}
		result := NewTraeAdapter().CheckIn(context.Background(), nil, auth, nil, "2026-10-15")
		if result.Outcome != OutcomeBlocked {
			t.Fatalf("missing or incompatible device was not blocked: %+v", result)
		}
	}
}

func TestTraeCheckinNeverFollowsRedirect(t *testing.T) {
	requests := 0
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer destination.Close()
	ctx := traeCheckinContext(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	})
	result := NewTraeAdapter().CheckIn(ctx, nil, &coreauth.Auth{Provider: "trae", Metadata: map[string]any{"access_token": "synthetic-token", "device_id": "1234567890123456"}}, http.Header{"X-Sensitive": {"local-only"}}, "2026-10-15")
	if result.Outcome != OutcomeFailed || requests != 0 {
		t.Fatalf("redirect followed or success invented: %+v requests=%d", result, requests)
	}
}
