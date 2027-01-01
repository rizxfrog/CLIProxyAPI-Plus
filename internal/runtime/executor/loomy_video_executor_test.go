package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestLoomyVideoValidation(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	auth := &cliproxyauth.Auth{Provider: constant.Loomy, Attributes: map[string]string{"base_url": server.URL, "access_token": "fixture"}}
	opts := cliproxyexecutor.Options{SourceFormat: "openai-video"}
	exec := NewLoomyExecutor(&config.Config{})
	for _, payload := range []string{`{}`, `{"prompt":"rain","seconds":3}`, `{"prompt":"rain","seconds":16}`, `{"prompt":"rain","seconds":5.1}`, `{"prompt":"rain","size":"1920x1080"}`, `{"prompt":"rain","size":"9:16"}`, `{"prompt":"rain","last_frame":"x"}`, `{"prompt":"rain","reference_images":["x"]}`, `{"input_reference":"http://example.invalid/"}`, `{"input_reference":{"file_id":"x"}}`} {
		_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "seedance-2-0-fast", Payload: []byte(payload)}, opts)
		if clienterror.HTTPStatusFromError(err) != 400 {
			t.Errorf("payload %s: %v", payload, err)
		}
	}
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "seedance-2-0", Payload: []byte(`{"input_reference":"data:image/png;base64,` + strings.Repeat("A", helps.LoomyVideoMaxBytes) + `"}`)}, opts)
	if clienterror.HTTPStatusFromError(err) != 413 {
		t.Fatalf("oversize body: %v", err)
	}
	opts.Alt = "videos/retrieve"
	_, err = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "seedance-2-0", Payload: []byte(`{"request_id":"video-../a"}`)}, opts)
	if clienterror.HTTPStatusFromError(err) != 404 || calls.Load() != 0 {
		t.Fatalf("invalid task ID: %v, upstream calls=%d", err, calls.Load())
	}
}

func TestLoomyVideoTaskErrors(t *testing.T) {
	for _, tc := range []struct {
		raw, status, code string
		httpStatus        int
	}{
		{`{"id":"video-1","status":"acceptance_unknown"}`, "in_progress", "", 0},
		{`{"id":"video-1","status":"cancelled","error":null}`, "failed", "cancelled", 0},
		{`{"id":"video-1","status":"expired"}`, "failed", "expired", 0},
		{`{"id":"video-1","status":"failed","error":{"code":"content_policy","message":"blocked"}}`, "failed", "content_policy", 0},
		{`{"id":"video-other","status":"queued"}`, "", "", 502},
		{`{"code":"100002","desc":"expired"}`, "", "", 401},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, tc.raw) }))
		auth := &cliproxyauth.Auth{Provider: constant.Loomy, Attributes: map[string]string{"base_url": server.URL, "access_token": "fixture"}}
		req := cliproxyexecutor.Request{Model: "seedance-2-0", Payload: []byte(`{"request_id":"video-1"}`)}
		out, err := NewLoomyExecutor(&config.Config{}).Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: "openai-video", Alt: "videos/retrieve"})
		server.Close()
		if clienterror.HTTPStatusFromError(err) != tc.httpStatus || ojson.GetBytes(out.Payload, "status").String() != tc.status || ojson.GetBytes(out.Payload, "error.code").String() != tc.code {
			t.Errorf("%s: task=%s, err=%v", tc.raw, out.Payload, err)
		}
	}
}

func TestLoomyVideoContentRejectsUnsafeResponses(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer other.Close()
	for _, tc := range []struct {
		location, body string
		code           int
	}{
		{other.URL + "/movie.mp4", "", 502},
		{"https://127.0.0.1/private", "", 502},
		{"https://[::1]/private", "", 502},
		{"https://user:pass@cdn.invalid/video", "", 502},
		{"https://100.64.0.1/private", "", 502},
		{"", `{"code":"100002","desc":"expired"}`, 401},
		{"", `{"code":"000000","desc":"ok"}`, 502},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.location != "" {
				http.Redirect(w, r, tc.location, http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, tc.body)
		}))
		auth := &cliproxyauth.Auth{Provider: constant.Loomy, Attributes: map[string]string{"base_url": server.URL, "access_token": "fixture"}}
		req := cliproxyexecutor.Request{Model: "seedance-2-0", Payload: []byte(`{"request_id":"video-1"}`)}
		_, err := NewLoomyExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: "openai-video", Alt: "videos/content", Stream: true})
		server.Close()
		if clienterror.HTTPStatusFromError(err) != tc.code {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("download contacted a private origin %d times", hits.Load())
	}
}
