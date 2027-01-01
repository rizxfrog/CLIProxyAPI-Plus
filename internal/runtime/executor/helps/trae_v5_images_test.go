package helps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

const traeImageTestAPI = "https://upload.example.test"

type traeImageRoundTrip func(*http.Request) (*http.Response, error)

func (rt traeImageRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	return rt(r)
}

func traeImageFixture(t *testing.T, handle traeImageRoundTrip) (context.Context, *http.Client) {
	t.Helper()
	// A public IP literal exercises the real address policy without DNS. The
	// decorator intercepts every request and even the underlying dial is inert.
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unexpected network access")
	}}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(&url.URL{Scheme: "https", Host: "8.8.8.8"}, []*http.Cookie{{Name: "account", Value: "private", Path: "/"}})
	ctx := httptransport.WithDecorator(t.Context(), func(http.RoundTripper) http.RoundTripper { return handle })
	return ctx, &http.Client{Transport: tr, Jar: jar}
}

func traeImageReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestUploadTraeImageWireAndAccountScope(t *testing.T) {
	image := []byte("\x89PNG\r\n\x1a\n1")
	headers := http.Header{"X-Request-Pin": {"sealed"}, "X-Requested-At": {"123"}, "X-Requested-At-Ms": {"123000"}, "Accept": {"text/event-stream"}, "X-Device-Id": {"private"}, "Cookie": {"private"}, "Referer": {"https://chat.example.test/"}}
	var calls, uploads int
	ctx, client := traeImageFixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if r.Method == http.MethodPut {
			uploads++
			if r.URL.String() != "https://8.8.8.8:443/store/1" || r.Host != "8.8.8.8" || !bytes.Equal(body, image) {
				t.Fatalf("wrong storage target or image: %v, Host %q", r.URL, r.Host)
			}
			if r.Header.Get("Authorization") != "storage-key" || r.Header.Get("Content-Type") != "image/png" || r.Header.Get("Content-CRC32") != "521d8f4f" {
				t.Fatalf("incorrect storage headers: %v", r.Header)
			}
			for _, k := range []string{"X-Cloudide-Token", "X-Ide-Token", "X-Device-Id", "Cookie", "Referer"} {
				if r.Header.Get(k) != "" {
					t.Fatalf("%s leaked to storage", k)
				}
			}
			return traeImageReply(200, `{"code":2000}`), nil
		}
		if r.Method != http.MethodPost || r.Host != "upload.example.test" || r.Header.Get("Authorization") != headers.Get("Authorization") || r.Header.Get("X-Cloudide-Token") != headers.Get("X-Ide-Token") || r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("wrong control request: %s %v %v", r.Method, r.URL, r.Header)
		}
		for _, k := range []string{"X-Request-Pin", "X-Requested-At", "X-Requested-At-Ms", "Referer"} {
			if r.Header.Get(k) != "" {
				t.Fatalf("chat header %s on upload API", k)
			}
		}
		doc := ojson.ParseBytes(body)
		if doc.Get("biz_type").String() != "image" {
			t.Fatalf("wrong upload business type: %s", body)
		}
		switch r.URL.Path {
		case "/api/ide/v1/get_resource_upload_url":
			name, ok := strings.CutSuffix(doc.Get("targets.0").String(), ".png")
			if !ok || uuid.Validate(name) != nil {
				t.Fatalf("invalid target: %s", body)
			}
			return traeImageReply(200, `{"session_key":"session","Result":{"upload_hosts":["8.8.8.8"],"store_infos":[{"store_uri":"store/1","auth":"storage-key","override_resource_id":"initial"}]}}`), nil
		case "/api/ide/v1/commit_resource_upload_result":
			if doc.Get("oids.0").String() != "store/1" || doc.Get("success_oids.0").String() != "store/1" || doc.Get("session_key").String() != "session" {
				t.Fatalf("wrong commit: %s", body)
			}
			return traeImageReply(200, fmt.Sprintf(`{"data":{"results":[{"override_resource_id":"final-%d"}]}}`, uploads)), nil
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
			return nil, nil
		}
	})
	scope := uuid.NewString()
	for _, n := range []int{1, 1, 2} {
		token := fmt.Sprintf("account-%d-%s", n, scope)
		headers.Set("Authorization", "Cloud-IDE-JWT "+token)
		headers.Set("X-Ide-Token", token)
		id, err := UploadTraeImage(ctx, client, traeImageTestAPI, headers, "image/png", image)
		if err != nil || id != fmt.Sprintf("final-%d", n) || calls != 3*n {
			t.Fatalf("account %d: id=%q err=%v calls=%d", n, id, err, calls)
		}
	}
	if headers.Get("X-Request-Pin") != "sealed" || headers.Get("Accept") != "text/event-stream" {
		t.Fatal("upload modified the chat headers")
	}
}

func TestUploadTraeImageCommitAndCancellation(t *testing.T) {
	for _, tc := range []struct{ name, cancelAt, override, want string }{
		{name: "commit unavailable", want: "store/2"},
		{name: "initial rename", override: `,"override_resource_id":"initial"`, want: "initial"},
		{name: "cancel PUT", cancelAt: "/store/2"},
		{name: "cancel commit", cancelAt: traeImageCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancel context.CancelFunc
			var last string
			ctx, client := traeImageFixture(t, func(r *http.Request) (*http.Response, error) {
				last = r.URL.Path
				if last == tc.cancelAt {
					cancel()
					if r.Context().Err() != context.Canceled {
						t.Fatal("request not linked to caller cancellation")
					}
					return nil, r.Context().Err()
				}
				switch last {
				case traeImagePlace:
					return traeImageReply(200, `{"result":{"upload_hosts":"https://8.8.8.8","store_infos":[{"store_uri":"store/2","auth":"grant"}]`+tc.override+`}}`), nil
				case "/store/2":
					return traeImageReply(204, ""), nil
				case traeImageCommit:
					return traeImageReply(503, "unavailable"), nil
				}
				t.Fatalf("unexpected path: %s", last)
				return nil, nil
			})
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			id, err := UploadTraeImage(ctx, client, traeImageTestAPI, nil, "image/jpeg", []byte("image"))
			if tc.cancelAt != "" {
				if id != "" || !errors.Is(err, context.Canceled) || last != tc.cancelAt {
					t.Fatalf("id=%q err=%v last=%q", id, err, last)
				}
			} else if err != nil || id != tc.want || last != traeImageCommit {
				t.Fatalf("id=%q err=%v last=%q", id, err, last)
			}
		})
	}
}

func TestUploadTraeImageUnsafeLocations(t *testing.T) {
	for _, host := range []string{"http://8.8.8.8", "https://user:private@8.8.8.8", "8.8.8.8:8080", "8.8.8.8?private", "localhost", "127.0.0.1", "10.0.0.1", "169.254.169.254", "[::1]", "[::ffff:127.0.0.1]", "[fd00::1]"} {
		t.Run(host, func(t *testing.T) {
			ctx, client := traeImageFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != traeImagePlace {
					t.Fatalf("sent request to unsafe target %v", r.URL)
				}
				return traeImageReply(200, fmt.Sprintf(`{"upload_hosts":[%q],"store_infos":[{"store_uri":"store/private","auth":"private"}]}`, host)), nil
			})
			id, err := UploadTraeImage(ctx, client, traeImageTestAPI, nil, "image/gif", []byte("image"))
			if err == nil || id != "" || strings.Contains(err.Error(), "private") {
				t.Fatalf("id=%q err=%v", id, err)
			}
		})
	}
}

func TestUploadTraeImageRejectsRedirectsAndRedactsFailures(t *testing.T) {
	for _, tc := range []struct {
		name, failAt string
		status, want int
	}{
		{"API redirect", traeImagePlace, 307, 502}, {"storage redirect", "/store/private", 308, 502},
		{"grant rejected", "/store/private", 403, 502}, {"account limited", traeImagePlace, 429, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, client := traeImageFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == tc.failAt {
					resp := traeImageReply(tc.status, "private")
					resp.Header.Set("Location", "https://127.0.0.1/private")
					resp.Header.Set("Retry-After", "42")
					return resp, nil
				}
				if r.URL.Path != traeImagePlace {
					t.Fatalf("unexpected follow-up: %s", r.URL)
				}
				return traeImageReply(200, `{"upload_hosts":"8.8.8.8","store_infos":[{"store_uri":"store/private","auth":"private"}]}`), nil
			})
			id, err := UploadTraeImage(ctx, client, traeImageTestAPI, http.Header{"Authorization": {"private"}}, "image/webp", []byte("image"))
			var rejection *traeImageError
			if !errors.As(err, &rejection) || rejection.StatusCode() != tc.want || id != "" || strings.Contains(err.Error(), "private") {
				t.Fatalf("id=%q err=%v", id, err)
			}
			if tc.status == 429 && (rejection.RetryAfter() == nil || *rejection.RetryAfter() != 42*time.Second) {
				t.Fatalf("retry hint=%v", rejection.RetryAfter())
			}
		})
	}
}
