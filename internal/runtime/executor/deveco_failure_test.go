package executor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestDevEcoRefusals(t *testing.T) {
	const sessionLimit = `{"error":{"code":"403","type":"UserSessionLimitExceeded"}}`
	const suspension = `Your account has been temporarily suspended.`
	const suspended = `{"error":{"message":"` + suspension + `"}}`
	for _, tc := range []struct {
		name, contentType, payload string
		stream                     bool
		status, want               int
		credential                 bool
		retry                      time.Duration
	}{
		{"session-403", "application/json", sessionLimit, false, 403, 429, true, 9 * time.Second},
		{"session-200", "application/json", sessionLimit, false, 200, 429, true, 9 * time.Second},
		{"session-json-on-stream", "application/json", sessionLimit, true, 200, 429, true, 9 * time.Second},
		{"session-mislabeled", "text/event-stream", sessionLimit, true, 200, 429, true, 9 * time.Second},
		{"session-frame", "text/event-stream", ": ping\n\ndata: " + sessionLimit + "\n\n", true, 200, 429, true, 9 * time.Second},
		{"suspended", "text/plain", suspension, false, 403, 403, true, 24 * time.Hour},
		{"suspended-200", "application/json", suspended, false, 200, 403, true, 24 * time.Hour},
		{"partial-suspended", "text/event-stream", devEcoTestDelta + "data: " + suspended + "\n\n", true, 200, 403, true, 24 * time.Hour},
		{"unauthorized", "application/json", `{"error":{"message":"expired"}}`, false, 401, 401, false, 0},
		{"unavailable", "text/event-stream", "event: error\ndata: {\"error\":{\"code\":503}}\n\n", true, 200, 503, false, 9 * time.Second},
		{"bad-json", "text/event-stream", "data: {bad\n\n", true, 200, 502, false, 0},
		{"truncated", "text/event-stream", devEcoTestDelta, true, 200, 502, false, 0},
		{"no-completion", "text/event-stream", "data: [DONE]\n\n", true, 200, 502, false, 0},
		{"no-message", "application/json", `{"choices":[]}`, false, 200, 502, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := devEcoTestAuth(t)
			ctx, capture := captureUpstreamUsage(t)
			ctx, exits := devEcoTestTransport(ctx, func(*http.Request) (*http.Response, error) {
				response := devEcoTestResponse(tc.status, tc.contentType, tc.payload)
				if tc.retry != 0 {
					response.Header.Set("Retry-After", "9")
				}
				return response, nil
			})
			req := coreexecutor.Request{Model: "example", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
			opts := coreexecutor.Options{SourceFormat: translator.FormatOpenAI, Stream: tc.stream}
			exec := NewDevEcoExecutor(&config.Config{})
			var err error
			var delivered int
			if tc.stream {
				var result *coreexecutor.StreamResult
				result, err = exec.ExecuteStream(ctx, auth, req, opts)
				if err == nil {
					for chunk := range result.Chunks {
						if err != nil {
							t.Fatal("received more data after stream failure")
						}
						err = chunk.Err
						if len(chunk.Payload) != 0 {
							delivered++
						}
					}
				}
			} else {
				_, err = exec.Execute(ctx, auth, req, opts)
			}
			var failure statusErr
			if !errors.As(err, &failure) || failure.StatusCode() != tc.want || failure.IsCredentialScoped() != tc.credential {
				t.Fatalf("wrong failure: %+v", err)
			}
			if tc.retry > 0 && (failure.RetryAfter() == nil || *failure.RetryAfter() != tc.retry) {
				t.Fatalf("retry = %v, want %s", failure.RetryAfter(), tc.retry)
			}
			if tc.want == 403 && err.Error() != suspension {
				t.Fatalf("scheduler did not receive plain suspension message: %v", err)
			}
			if strings.HasPrefix(tc.payload, devEcoTestDelta) != (delivered == 1) {
				t.Fatalf("delivered %d chunks before failure", delivered)
			}
			if record := capture.await(t); !record.Failed {
				t.Fatal("refusal recorded as a successful completion")
			}
			devEcoAwaitExit(t, exits)
		})
	}
}

func TestDevEcoCredentialBoundary(t *testing.T) {
	auth := devEcoTestAuth(t)
	exec := NewDevEcoExecutor(&config.Config{})
	calls := 0
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != deveco.BaseURL+"/private" || r.Header.Get("Authorization") != "Bearer test-access" {
			t.Fatal("sent token to an unrelated authority")
		}
		resp := devEcoTestResponse(307, "application/json", `{}`)
		resp.Header.Set("Location", deveco.BaseURL+"/redirected")
		return resp, nil
	}))
	for _, endpoint := range []string{"https://other.invalid/", deveco.BaseURL + ".other.invalid/", "http://cn.devecostudio.huawei.com/", deveco.BaseURL + "/private"} {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := exec.HttpRequest(ctx, auth, req)
		if endpoint != deveco.BaseURL+"/private" {
			if err == nil {
				t.Fatal("accepted untrusted endpoint")
			}
			continue
		}
		if err != nil || resp.StatusCode != 307 || calls != 1 || req.Header.Get("Authorization") != "" {
			t.Fatalf("unsafe redirect behavior: calls=%d, err=%v", calls, err)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		req.Host = "other.invalid"
		if _, errHost := exec.HttpRequest(ctx, auth, req); errHost == nil {
			t.Fatal("accepted mismatched Host")
		}
		t.Setenv("TZ", "Europe/Paris")
		req.Host = req.URL.Host
		_, err = exec.HttpRequest(ctx, auth, req)
		var denied coreexecutor.StatusError
		if !errors.As(err, &denied) || denied.StatusCode() != 451 || calls != 1 {
			t.Fatalf("region policy not enforced: %v", err)
		}
	}
}

func TestDevEcoPrepareRequestAuth(t *testing.T) {
	auth := devEcoTestAuth(t)
	exec := NewDevEcoExecutor(&config.Config{})
	if exec.ShouldPrepareRequestAuth(auth) {
		t.Fatal("would renew still valid credential")
	}
	auth.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/authrouter/auth/api/jwToken/check":
			if req.Header.Get("refresh") != "true" || req.Header.Get("jwtToken") != "test.jwt.signature" {
				t.Fatal("refresh contract lost")
			}
			return devEcoTestResponse(200, "application/json", `{"status":true,"userInfo":{"nationalCode":"CN","realName":true,"accessToken":"renewed"}}`), nil
		case "/codeGenie/modelConfig":
			if req.Header.Get("Authorization") != "Bearer renewed" {
				t.Fatal("catalog used stale access")
			}
			return devEcoTestResponse(200, "application/json", `{"code":200,"body":{"inner_models":[{"model_configs":[{"model_id":"new-model"}]}]}}`), nil
		default:
			return nil, errors.New("unexpected refresh request")
		}
	}))
	updated, err := exec.PrepareRequestAuth(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := deveco.ModelFor(updated.Metadata, "new-model"); !ok || updated.Metadata["access_token"] != "renewed" || auth.Metadata["access_token"] != "test-access" || exec.ShouldPrepareRequestAuth(updated) {
		t.Fatal("renewal did not return a fresh independent auth and model snapshot")
	}
}
