//go:build !cpa_no_bun

package cliproxy

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"gopkg.in/yaml.v3"
)

// Start with the same typed builder, management enrollment, host arbitration,
// registry and HTTP routing used by the server, without opening a public port.
func magpiePublicFixture(t *testing.T, root, instance, approval string, rules config.PayloadConfig) (*Service, http.Handler) {
	t.Helper()
	exe, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("Bun not installed")
	}
	policy := fmt.Sprintf("executable: %q\npackage-root: %q\ninstances:\n%s%s", exe, root, instance, approval)
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err = os.WriteFile(path, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLIPROXY_BUN_POLICY", path)
	t.Setenv("MANAGEMENT_PASSWORD", "test-secret")
	var cfg config.Config
	if err = yaml.Unmarshal([]byte("plugins:\n  enabled: true\n  runtimes: {bun: {enabled: true}}\n  configs:\n"+instance+"      runtime: bun\n      enabled: true\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.APIKeys = []string{"test-api-key"}
	cfg.Plugins.Dir = t.TempDir()
	cfg.AuthDir = t.TempDir()
	cfg.Payload = rules
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(cfg.AuthDir)
	s, err := NewBuilder().WithConfig(&cfg).WithConfigPath(filepath.Join(t.TempDir(), "config.yaml")).WithCoreAuthManager(coreauth.NewManager(store, nil, nil)).Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, entry := range s.coreManager.List() {
			GlobalModelRegistry().UnregisterClient(entry.ID)
		}
		if errStop := s.Shutdown(t.Context()); errStop != nil {
			t.Error(errStop)
		}
	})
	s.syncPluginRuntime(t.Context())
	if !s.pluginHost.PluginRegistered("js-proof") {
		t.Fatal("execution source not published")
	}
	handler := api.NewServer(s.currentConfig(), s.coreManager, s.accessManager, s.configPath, s.serverOptions...).Handler()
	rec := doMgmtPost(handler, "/v8/management/plugins/js-proof/login-sessions", `{"method":0}`)
	if rec.Code != http.StatusOK || ojson.Get(rec.Body.String(), "step").String() != "complete" {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, err = s.RefreshPluginModels(t.Context(), "js-proof"); err != nil {
		t.Fatal(err)
	}
	return s, handler
}

func magpiePublicRequest(handler http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-api-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "frontend-only")
	req.Header.Set("X-Management-Key", "frontend-only")
	req.Header.Set("X-Magpie-Fallback", "spoofed")
	req.Header.Set("X-Magpie-Session", "spoofed")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestMagpieExecutionOriginalZen(t *testing.T) {
	root := os.Getenv("MAGPIE_PACKAGES")
	if root == "" {
		t.Skip("set MAGPIE_PACKAGES for pinned Zen")
	}
	var hits atomic.Int32
	var retired atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			if retired.Load() {
				io.WriteString(w, `{"data":[]}`)
			} else {
				io.WriteString(w, `{"data":[{"id":"chat-free"}]}`)
			}
		case "/catalog":
			io.WriteString(w, `{"opencode":{"npm":"@ai-sdk/openai-compatible","models":{"chat-free":{"name":"Chat Free","limit":{"context":200000,"output":8192}}}}}`)
		case "/docs":
			io.WriteString(w, "| Model | chat-free | `https://opencode.ai/zen/v1/chat/completions` | sdk |")
		case "/v1/chat/completions":
			hits.Add(1)
			payload, err := io.ReadAll(r.Body)
			if err != nil || ojson.GetBytes(payload, "model").String() != "chat-free" || !ojson.GetBytes(payload, "stream").Bool() || ojson.GetBytes(payload, "stream_options").Exists() || ojson.GetBytes(payload, "post_loader").String() != "applied" {
				t.Error("Zen rewrite did not precede the final payload barrier")
			}
			if r.Header.Get("Authorization") != "Bearer public" || r.Header.Get("X-Opencode-Session") == "" || r.Header.Get("X-Opencode-Session") == "spoofed" || r.Header.Get("X-Magpie-Fallback") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Management-Key") != "" {
				t.Error("untrusted headers passed the execution boundary")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-proof\",\"object\":\"chat.completion.chunk\",\"model\":\"chat-free\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"zen-proof\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3,\"total_tokens\":7}}\n\ndata: [DONE]\n\n")
		default:
			t.Errorf("unapproved path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	instance := fmt.Sprintf(`    js-proof:
      package: zen-free
      version: "0.1.42"
      trust-group: reviewed
      providers: {opencode-zen-free: magpie-zen}
      options: {baseURL: "%[1]s/v1", catalogURL: "%[1]s/catalog", docsURL: "%[1]s/docs"}
`, upstream.URL)
	approval := fmt.Sprintf(`      sha256: 4cf94843fa3348051cd7edb03e72c0643e0f20ab6bb7cbf7e2af26f32fb01e8d
      accounts: true
      origins: ["%[1]s"]
      execution:
        opencode-zen-free:
          models: {chat-free: openai}
          targets: ["%[1]s/v1/chat/completions"]
          controls: ["%[1]s/v1/models", "%[1]s/catalog", "%[1]s/docs"]
`, upstream.URL)
	rules := config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "chat-free", Match: []map[string]any{{"stream_options.include_usage": true}}}}, Params: map[string]any{"post_loader": "applied"}}}, Filter: []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "chat-free"}}, Params: []string{"stream_options"}}}}
	s, h := magpiePublicFixture(t, root, instance, approval, rules)
	ids := fetchV1ModelIDs(t, h)
	if !ids["magpie-zen/chat-free"] || ids["chat-free"] {
		t.Fatal("missing prefixed or leaked unprefixed Zen route")
	}
	const path = "/v1/chat/completions"
	for _, stream := range []bool{false, true} {
		rec := magpiePublicRequest(h, path, fmt.Sprintf(`{"model":"magpie-zen/chat-free","messages":[{"role":"user","content":"hello"}],"stream":%t}`, stream))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "zen-proof") || stream != strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("Zen stream=%v: %d %.400s", stream, rec.Code, rec.Body.String())
		}
	}
	retired.Store(true)
	if _, err := s.RefreshPluginModels(t.Context(), "js-proof"); err != nil {
		t.Fatal(err)
	}
	if fetchV1ModelIDs(t, h)["magpie-zen/chat-free"] {
		t.Fatal("authoritative empty catalog retained a model")
	}
	if rec := magpiePublicRequest(h, path, `{"model":"magpie-zen/chat-free","messages":[]}`); rec.Code == 200 || hits.Load() != 2 {
		t.Fatalf("retired route replayed: status=%d hits=%d", rec.Code, hits.Load())
	}
}

const mixedLoader = `export default ({client},opts)=>({
 auth:{provider:'multi',methods:[{type:'api',label:'Test',keyless:true,authorize:async()=>({type:'success',access:'enrolled',refresh:'retain',metadata:{tenant:'t'}})}],
   async loader(getAuth){return {baseURL:opts.origin+'/v1',async fetch(url,init){
     const payload=JSON.parse(init.body)
     if (payload.post_loader || payload.defaulted) throw Error('premature payload rule')
     payload.stage='loader'; payload.filtered='must disappear'
     const stored=await getAuth()
     if(stored.access==='enrolled')await client.auth.set({path:{id:'multi'},body:{access:'local-grant'}})
     if(payload.test==='identity')await client.auth.set({path:{id:'multi'},body:{metadata:{tenant:'changed'}}})
     const key=(await getAuth()).access
     const headers={'content-type':'application/json','authorization':'Bearer '+key,'x-magpie-fallback':'untrusted'}
     if(payload.test==='signed')headers['x-signature']='signed'
     if(payload.test==='gzip')headers['content-encoding']='gzip'
     if(payload.test==='unapproved')url+='/unapproved'
     if(payload.test==='forged')payload.model='forged'
     return fetch(url,{...init,headers,body:JSON.stringify(payload)})
   }}}},
 provider:{id:'multi',models(){return {c:{api:{npm:'@ai-sdk/openai-compatible'}},r:{api:{npm:'@ai-sdk/openai'}},m:{api:{npm:'@ai-sdk/anthropic'}},unknown:{},mismatch:{api:{npm:'@ai-sdk/anthropic'}}}}},
 config(c){c.provider.multi={models:{}}}
})`

func TestMagpieExecutionPublicProtocols(t *testing.T) {
	root := t.TempDir()
	pkg := filepath.Join(root, "mixed")
	if err := os.Mkdir(pkg, 0700); err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	for _, file := range []struct{ name, body string }{{"index.mjs", mixedLoader}, {"package.json", `{"main":"index.mjs","version":"1.0.0"}`}} {
		if err := os.WriteFile(filepath.Join(pkg, file.name), []byte(file.body), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(digest, "%s\x00%x\n", file.name, sha256.Sum256([]byte(file.body)))
	}
	var hits, redirected, leaks atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaks.Add(1); w.WriteHeader(401) }))
	defer other.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		body := ojson.ParseBytes(raw)
		if r.URL.Path == "/read" {
			redirected.Add(1)
			if r.Method != "GET" || len(raw) != 0 || r.Header.Get("Content-Type") != "" {
				t.Error("redirect replayed a POST body as GET")
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"redirect-ok"},"finish_reason":"stop"}]}`)
			return
		}
		if r.URL.Path == "/write" {
			redirected.Add(1)
			if r.Method != "POST" || body.Get("post_loader").String() != "done" || body.Get("filtered").Exists() || body.Get("model").String() != "c" {
				t.Error("redirect lost the finalized business body")
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"redirect-ok"},"finish_reason":"stop"}]}`)
			return
		}
		hits.Add(1)
		if tag := body.Get("test").String(); tag != "" {
			switch tag {
			case "301", "302", "303":
				w.Header().Set("Location", "/read")
			case "307", "308":
				w.Header().Set("Location", "/write")
			case "cross":
				w.Header().Set("Location", other.URL+"/write")
				w.WriteHeader(307)
				return
			default:
				t.Errorf("policy bypass: %q", tag)
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(int(body.Get("test").Int()))
			return
		}
		if err != nil || r.Header.Get("Authorization") != "Bearer local-grant" || r.Header.Get("X-Magpie-Fallback") != "" || body.Get("post_loader").String() != "done" || body.Get("filtered").Exists() || body.Get("defaulted").Int() != 3 {
			t.Error("credential, headers or payload barrier violated")
		}
		stream := body.Get("stream").Bool()
		w.Header().Set("Content-Type", "application/json")
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		switch r.URL.Path + ":" + body.Get("model").String() {
		case "/v1/chat/completions:c":
			if !body.Get("tools.0.function.name").Exists() {
				t.Error("lost chat tool declaration")
			}
			if stream {
				io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chat-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			} else {
				io.WriteString(w, `{"id":"chatcmpl-test","object":"chat.completion","model":"c","choices":[{"index":0,"message":{"role":"assistant","content":"chat-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)
			}
		case "/v1/responses:r":
			if stream {
				io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"responses-ok\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_proof\",\"status\":\"completed\",\"output\":[]}}\n\n")
			} else {
				io.WriteString(w, `{"id":"resp_proof","object":"response","status":"completed","model":"r","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"responses-ok"}]}]}`)
			}
		case "/v1/messages:m":
			if stream {
				io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_proof","type":"message","role":"assistant","content":[]}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"messages-ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`)
			} else {
				io.WriteString(w, `{"id":"msg_proof","type":"message","model":"m","role":"assistant","content":[{"type":"text","text":"messages-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`)
			}
		default:
			t.Errorf("wrong format: %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer upstream.Close()
	instance := fmt.Sprintf(`    js-proof:
      package: mixed
      version: "1.0.0"
      trust-group: reviewed
      providers: {multi: magpie-multi}
      options: {origin: %q}
`, upstream.URL)
	approval := fmt.Sprintf(`      sha256: %x
      accounts: true
      origins: ["%[2]s", "%[3]s"]
      execution:
        multi:
          writeback: true
          models: {c: openai, r: openai-response, m: claude, mismatch: openai}
          controls: ["%[2]s/read"]
          targets: ["%[2]s/v1/chat/completions", "%[2]s/v1/responses", "%[2]s/v1/messages", "%[2]s/write", "%[3]s/write"]
`, digest.Sum(nil), upstream.URL, other.URL)
	match := []config.PayloadModelRule{{Name: "*"}}
	rules := config.PayloadConfig{Default: []config.PayloadRule{{Models: match, Params: map[string]any{"defaulted": 3}}}, Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*", Match: []map[string]any{{"stage": "loader"}}}}, Params: map[string]any{"post_loader": "done"}}}, Filter: []config.PayloadFilterRule{{Models: match, Params: []string{"filtered"}}}}
	s, h := magpiePublicFixture(t, root, instance, approval, rules)
	enrolled := s.coreManager.List()[0]
	ids := fetchV1ModelIDs(t, h)
	if ids["magpie-multi/unknown"] || ids["magpie-multi/mismatch"] {
		t.Fatal("unapproved model or SDK mismatch promoted")
	}
	for _, tc := range []struct{ path, model, input, want string }{
		{"/v1/chat/completions", "c", `"messages":[{"role":"system","content":"test"},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"clock","parameters":{"type":"object"}}}]`, "chat-ok"},
		{"/v1/responses", "r", `"input":"hi"`, "responses-ok"},
		{"/v1/messages", "m", `"messages":[{"role":"user","content":"hi"}],"max_tokens":100`, "messages-ok"},
	} {
		if !ids["magpie-multi/"+tc.model] {
			t.Fatalf("model not published: %s", tc.model)
		}
		for _, stream := range []bool{false, true} {
			rec := magpiePublicRequest(h, tc.path, fmt.Sprintf(`{"model":"magpie-multi/%s",%s,"stream":%t}`, tc.model, tc.input, stream))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), "local-grant") {
				t.Errorf("%s stream=%v status=%d %.400s", tc.path, stream, rec.Code, rec.Body.String())
			}
		}
	}
	if hits.Load() != 6 {
		t.Fatalf("expected one business request per turn, got %d", hits.Load())
	}
	committed, ok := s.coreManager.GetByID(enrolled.ID)
	if !ok || committed.Metadata["magpie_revision"] == enrolled.Metadata["magpie_revision"] {
		t.Fatal("execution did not advance stored grant")
	}
	for _, tag := range []string{"301", "302", "303", "307", "308", "cross", "signed", "gzip", "unapproved", "forged", "identity"} {
		rec := magpiePublicRequest(h, "/v1/chat/completions", fmt.Sprintf(`{"model":"magpie-multi/c","messages":[{"role":"user","content":"hello"}],"test":%q}`, tag))
		if strings.HasPrefix(tag, "3") {
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "redirect-ok") {
				t.Errorf("redirect %s: %d %.240s", tag, rec.Code, rec.Body.String())
			}
		} else if rec.Code == 200 {
			t.Errorf("accepted %s", tag)
		}
	}
	if latest, ok := s.coreManager.GetByID(enrolled.ID); !ok || latest.Metadata["magpie_revision"] != committed.Metadata["magpie_revision"] {
		t.Fatal("rejected write changed the account")
	}
	if redirected.Load() != 5 || leaks.Load() != 0 || hits.Load() != 12 {
		t.Fatalf("unexpected network activity: redirects=%d cross-origin=%d attempts=%d", redirected.Load(), leaks.Load(), hits.Load())
	}
}
