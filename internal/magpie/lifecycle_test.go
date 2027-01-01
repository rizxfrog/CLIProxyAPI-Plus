package magpie

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Record the exact regular files evaluated in a local checkout. This is
// reproducibility evidence, not an installer or an immutable trust boundary.
func packageDigest(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := fs.WalkDir(os.DirFS(dir), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("not a regular package file: %s", path)
		}
		data, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%x\n", path, sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

type zenCatalog struct {
	w       *worker
	dir     string
	model   atomic.Value
	revoked atomic.Bool
}

func (z *zenCatalog) RegisterModels(ctx context.Context, _ pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	var result pluginapi.ModelRegistrationResponse
	if z.revoked.Load() {
		return result, errors.New("lease revoked")
	}
	input := map[string]any{"packageDir": z.dir, "operation": "models", "provider": "opencode-zen-free", "auth": map[string]string{"type": "api", "key": "public"}, "options": zenOptions()}
	res, err := z.w.call(ctx, input, http.HandlerFunc(z.serve))
	if err != nil {
		return result, err
	}
	defer func() { _ = res.Body.Close() }()
	var ids []string
	if err := json.NewDecoder(res.Body).Decode(&ids); err != nil {
		return result, err
	}
	result.Provider = z.Identifier()
	for _, id := range ids {
		result.Models = append(result.Models, pluginapi.ModelInfo{ID: id})
	}
	return result, nil
}

func (z *zenCatalog) serve(rw http.ResponseWriter, r *http.Request) {
	id := z.model.Load().(string)
	switch r.URL.Path {
	case "/v1/chat/completions":
		var body struct{ Model string }
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer public" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != id {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		rw.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(rw, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"via-host\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	case "/v1/models":
		switch id {
		case "failed":
			rw.WriteHeader(503)
		case "":
			_, _ = io.WriteString(rw, `{"data":[]}`)
		default:
			_, _ = fmt.Fprintf(rw, `{"data":[{"id":%q}]}`, id)
		}
	case "/catalog":
		_, _ = fmt.Fprintf(rw, `{"opencode":{"npm":"@ai-sdk/openai-compatible","models":{%q:{"name":"Chat Free","limit":{"context":200000,"output":8192}}}}}`, id)
	case "/docs":
		_, _ = fmt.Fprintf(rw, "| Model | %s | `https://opencode.ai/zen/v1/chat/completions` | sdk |", id)
	default:
		rw.WriteHeader(404)
	}
}

func (z *zenCatalog) Identifier() string { return "opencode-zen-free" }

func (z *zenCatalog) chat(ctx context.Context, req pluginapi.ExecutorRequest) (*http.Response, error) {
	if z.revoked.Load() || req.HTTPClient == nil {
		return nil, errors.New("missing active host transport")
	}
	input := map[string]any{"packageDir": z.dir, "provider": z.Identifier(), "auth": map[string]string{"type": "api", "key": "public"}, "options": zenOptions(), "path": "/chat/completions", "body": json.RawMessage(req.Payload)}
	res, err := z.w.call(context.WithValue(ctx, clientKey{}, req.HTTPClient), input, http.HandlerFunc(z.serve))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, fmt.Errorf("zen fixture: HTTP %d", res.StatusCode)
	}
	return res, nil
}

func (z *zenCatalog) Execute(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	res, err := z.chat(ctx, req)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return pluginapi.ExecutorResponse{Payload: body, Headers: res.Header}, err
}

func (z *zenCatalog) ExecuteStream(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	res, err := z.chat(ctx, req)
	if err != nil {
		return pluginapi.ExecutorStreamResponse{}, err
	}
	out := make(chan pluginapi.ExecutorStreamChunk)
	go func() {
		defer close(out)
		defer func() { _ = res.Body.Close() }()
		buf := make([]byte, chunkSize)
		for {
			n, err := res.Body.Read(buf)
			if err == io.EOF {
				return
			}
			select {
			case out <- pluginapi.ExecutorStreamChunk{Payload: bytes.Clone(buf[:n]), Err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return pluginapi.ExecutorStreamResponse{Headers: res.Header, Chunks: out}, nil
}

func (z *zenCatalog) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, errors.ErrUnsupported
}
func (z *zenCatalog) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, errors.ErrUnsupported
}

func TestOriginalCatalogLifecycle(t *testing.T) {
	dir := packagePath(t, "zen-free")
	digest := packageDigest(t, dir)
	w := start(t)
	ctx := t.Context()
	mgr := auth.NewManager(nil, nil, nil)
	reg := registry.GetGlobalRegistry()
	var catalog *zenCatalog
	h := pluginhost.NewWithCapabilitySource(func(context.Context, *config.Config) []pluginhost.CapabilityCandidate {
		z := &zenCatalog{w: w, dir: dir}
		catalog = z
		z.model.Store("chat-free")
		return []pluginhost.CapabilityCandidate{{ID: "js-zen", Artifact: dir, SHA256: digest, Release: func() { z.revoked.Store(true) }, Plugin: pluginapi.Plugin{
			Metadata:     pluginapi.Metadata{Name: "Zen", Version: "0.1.42", Author: "magpie-community", GitHubRepository: "https://github.com/magpie-community/plugins"},
			Capabilities: pluginapi.Capabilities{ModelRegistrar: z, Executor: z, ExecutorModelScope: pluginapi.ExecutorModelScopeStatic, ExecutorInputFormats: []string{"openai"}, ExecutorOutputFormats: []string{"openai"}},
		}}}
	}, nil)
	defer h.ShutdownAll()
	cfg := &config.Config{Plugins: config.PluginsConfig{Enabled: true, Dir: t.TempDir()}}
	apply := func() { h.ApplyConfig(ctx, cfg); h.RegisterModels(ctx, reg); h.RegisterExecutors(mgr, reg) }
	check := func(id string) {
		t.Helper()
		models := h.ModelsForProvider("opencode-zen-free")
		if id == "" && len(models) == 0 {
			return
		}
		if len(models) != 1 || models[0].ID != id {
			t.Fatalf("catalog: %v, want %q", models, id)
		}
	}
	apply()
	check("chat-free")
	old := catalog
	exec, ok := mgr.Executor(old.Identifier())
	if !ok {
		t.Fatal("missing registered executor")
	}
	req := executor.Request{Model: "chat-free", Payload: []byte(`{"model":"chat-free","messages":[{"role":"user","content":"hello"}],"stream":false}`)}
	opts := executor.Options{SourceFormat: translator.FormatOpenAI}
	res, err := exec.Execute(ctx, nil, req, opts)
	if err != nil || !bytes.Contains(res.Payload, []byte("via-host")) {
		t.Fatalf("registered execution: %v", err)
	}
	apply()
	check("chat-free")
	if _, err := exec.Execute(ctx, nil, req, opts); err == nil {
		t.Fatal("retired executor accepted request")
	}
	exec, ok = mgr.Executor(catalog.Identifier())
	if !ok {
		t.Fatal("missing replacement")
	}
	req.Payload = []byte(`{"model":"chat-free","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	opts.Stream = true
	stream, err := exec.ExecuteStream(ctx, nil, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		got.Write(chunk.Payload)
	}
	if !bytes.Contains(got.Bytes(), []byte("via-host")) {
		t.Fatal("missing streamed reply")
	}
	if !old.revoked.Load() || catalog.revoked.Load() {
		t.Fatal("wrong lease after reload")
	}
	for _, id := range []string{"next-free", "failed", ""} {
		catalog.model.Store(id)
		_, err := h.RefreshPluginStaticModels(ctx, "js-zen", mgr, reg, nil)
		if id == "failed" {
			if err == nil {
				t.Fatal("non-authoritative catalog replaced valid registration")
			}
			check("next-free")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		check(id)
	}
	if len(reg.GetModelProviders("chat-free")) != 0 || len(reg.GetModelProviders("next-free")) != 0 {
		t.Fatal("stale routes after empty catalog")
	}
	cfg.Plugins.Enabled = false
	apply()
	check("")
	if _, ok := mgr.Executor(catalog.Identifier()); ok {
		t.Fatal("executor survived disable")
	}
	if !catalog.revoked.Load() || h.PluginLoaded("js-zen") {
		t.Fatal("source survived disable")
	}
}

func TestOriginalDevEcoRefresh(t *testing.T) {
	dir := packagePath(t, "deveco")
	w := start(t)
	ctx := t.Context()
	manager := auth.NewManager(nil, nil, nil)
	base, err := manager.Register(ctx, &auth.Auth{ID: "p0-a", Provider: "js-deveco", Metadata: map[string]any{"access": "old", "refresh": "jwt-a", "expires": int64(1)}})
	if err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"packageDir": dir, "provider": "deveco", "operation": "refresh", "auth": map[string]any{"type": "oauth", "access": base.Metadata["access"], "refresh": base.Metadata["refresh"], "expires": base.Metadata["expires"]}}
	res, err := w.call(ctx, input, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/authrouter/auth/api/jwToken/check" || r.Header.Get("jwtToken") != "jwt-a" {
			t.Error("unexpected refresh request")
		}
		_, _ = io.WriteString(rw, `{"status":true,"userInfo":{"accessToken":"access-b","nationalCode":"CN","realName":true}}`)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var grant struct {
		Access, Refresh string
		Expires         int64
	}
	if err := json.NewDecoder(res.Body).Decode(&grant); err != nil || grant.Access != "access-b" || grant.Refresh != "jwt-a" || grant.Expires <= time.Now().UnixMilli() {
		t.Fatalf("bad refresh: %v", err)
	}
	commit := func(a *auth.Auth) error {
		if a.Metadata["access"] != base.Metadata["access"] || a.Metadata["refresh"] != base.Metadata["refresh"] {
			return errors.New("stale grant")
		}
		a.Metadata["access"], a.Metadata["refresh"], a.Metadata["expires"] = grant.Access, grant.Refresh, grant.Expires
		return nil
	}
	if _, ok, err := manager.Modify(ctx, base.ID, base.RegistrationEpoch, commit); err != nil || !ok {
		t.Fatalf("commit: %v", err)
	}
	if _, ok, err := manager.Modify(ctx, base.ID, base.RegistrationEpoch, commit); err == nil && ok {
		t.Fatal("stale grant accepted")
	}
	current, ok := manager.GetByID(base.ID)
	if !ok || current.Metadata["access"] != "access-b" {
		t.Fatal("new grant lost")
	}

}

func TestOriginalLoomyPayload(t *testing.T) {
	w := start(t)
	ctx := t.Context()
	// A real loader folds max to high. User rules must see that rewrite and
	// replace it, and a filtered field must stay absent at the actual endpoint.
	models := []config.PayloadModelRule{{Name: "spark-x", Match: []map[string]any{{"reasoning_effort": "high"}}}}
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"reasoning_effort": "low"}}}, Filter: []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "spark-x"}}, Params: []string{"temperature"}}}}}
	ctx = context.WithValue(ctx, inferenceTarget{}, "https://loomyad.xunfei.cn/api/v1/chat/completions")
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(cfg, "loomy", "spark-x", "openai", "", nil, executor.Request{Model: "spark-x"}, executor.Options{}))
	input := map[string]any{
		"packageDir": packagePath(t, "loomy"), "provider": "loomy",
		"auth": map[string]string{"type": "oauth", "access": "fixture"},
		"path": "/chat/completions",
		"body": map[string]any{"model": "spark-x", "reasoning_effort": "max", "temperature": 0.5, "messages": []any{}},
	}
	out, err := w.call(ctx, input, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["reasoning_effort"] != "low" || body["temperature"] != nil {
			t.Errorf("payload barrier failed: %v, %v", body, err)
		}
		_, _ = io.WriteString(rw, `{"choices":[]}`)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Body.Close() }()
	if _, err := io.ReadAll(out.Body); err != nil || out.StatusCode != 200 {
		t.Fatalf("Loomy response: %d, %v", out.StatusCode, err)
	}
}
