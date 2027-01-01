package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	apihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestLoomyVideoLifecycle(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	store := &videoHomeKV{}
	previous := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return store, true, nil })
	t.Cleanup(func() { kvstore.RegisterHomeProvider(previous) })
	const model = "seedance-2-0"
	var mu sync.Mutex
	var owner string
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if r.URL.Path == "/signed.mp4" {
			if r.Header.Get("Authorization") != "" || r.Header.Get("token") != "" || r.Header.Get("X-Custom") != "" || r.Header.Get("Cookie") != "" {
				t.Error("credentials followed the video redirect")
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, "video bytes")
			return
		}
		token := r.Header.Get("token")
		if owner == "" {
			owner = token
		}
		if token == "" || token != owner || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("request not pinned to creating credential")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			raw, _ := io.ReadAll(r.Body)
			body := ojson.ParseBytes(raw)
			if body.Get("prompt").String() != "rain" || body.Get("size").String() != "1080p" || body.Get("seconds").Type != ojson.Number || body.Get("seconds").Int() != 5 || body.Get("generate_audio").Exists() || body.Get("frame_images.0.image_url.url").String() != "data:image/png;base64,YQ==" || body.Get("frame_images.0.frame_type").String() != "first_frame" || body.Get("input_reference").Exists() {
				t.Errorf("video payload: %s", raw)
			}
			if r.Header.Get("Idempotency-Key") == "" || r.Header.Get("TurnId") == "" {
				t.Error("missing video idempotency or turn id")
			}
			_, _ = io.WriteString(w, `{"id":"video-upstream_1","status":"queued"}`)
		case "GET /v1/videos/video-upstream_1":
			_, _ = io.WriteString(w, `{"id":"video-upstream_1","status":"completed","seconds":5}`)
		case "GET /v1/videos/video-upstream_1/content":
			http.Redirect(w, r, "/signed.mp4", http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected video route: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	cfg := &config.Config{}
	match := []config.PayloadModelRule{{Name: model}}
	cfg.Payload.Override = []config.PayloadRule{{Models: match, Params: map[string]any{"size": "1080p"}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: match, Params: []string{"generate_audio"}}}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(runtimeexecutor.NewLoomyExecutor(cfg))
	for _, id := range []string{"loomy-video-account-a", "loomy-video-account-b"} {
		auth := &coreauth.Auth{ID: id, Provider: constant.Loomy, Status: coreauth.StatusActive, Attributes: map[string]string{"base_url": upstream.URL + "/v1", "access_token": id, "header:X-Custom": "sensitive"}}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, constant.Loomy, []*registry.ModelInfo{{ID: model, Type: constant.Loomy, SupportedOutputModalities: []string{"video"}}})
		manager.RefreshSchedulerEntry(id)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	h := NewOpenAIAPIHandler(apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	before := helps.PayloadConfigEvaluationCount()
	created := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", strings.NewReader(`{"model":"seedance-2-0","prompt":"  rain  ","size":"16:9","seconds":"5","input_reference":{"image_url":{"url":"data:image/png;base64,YQ=="}}}`), h.VideosCreate)
	if created.Code != 200 {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	if n := helps.PayloadConfigEvaluationCount() - before; n != 1 {
		t.Fatalf("payload rules evaluated %d times", n)
	}
	id := ojson.GetBytes(created.Body.Bytes(), "id").String()
	if !strings.HasPrefix(id, loomyVideoPrefix) {
		t.Fatalf("unexpected video handle: %s", created.Body.String())
	}
	videoAuthBindings = newVideoAuthBindingStore()
	retrieve := func() *httptest.ResponseRecorder {
		return performVideosRouteRequest(t, http.MethodGet, openAIVideosPath+"/:video_id", openAIVideosPath+"/"+id, "", nil, h.VideosRetrieve)
	}
	task := retrieve()
	if task.Code != 200 || ojson.GetBytes(task.Body.Bytes(), "id").String() != id || ojson.GetBytes(task.Body.Bytes(), "seconds").Type != ojson.String {
		t.Fatalf("retrieve: %d %s", task.Code, task.Body.String())
	}
	download := performVideosRouteRequest(t, http.MethodGet, openAIVideosPath+"/:video_id/content", openAIVideosPath+"/"+id+"/content", "", nil, h.VideosContent)
	if download.Code != 200 || download.Header().Get("Content-Type") != "video/mp4" || download.Body.String() != "video bytes" {
		t.Fatalf("download: %d %s", download.Code, download.Body.String())
	}
	videoAuthBindings = newVideoAuthBindingStore()
	store.key = ""
	if expired := retrieve(); expired.Code != 404 {
		t.Fatalf("expired binding status: %d", expired.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 4 {
		t.Fatalf("unexpected requests: %d", calls)
	}
}
