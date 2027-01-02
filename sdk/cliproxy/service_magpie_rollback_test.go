//go:build !cpa_no_bun

package cliproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Only the upgrade rotates the access token. The original artifact must
// therefore read the committed grant, not re-enroll or silently mint another.
const rollbackLoader = `const build = %q
export default ({client}, opts) => ({
  auth:{provider:'proof', methods:[{type:'api',label:'Test',keyless:true,
    authorize:async()=>({type:'success',access:'initial',refresh:'keep'})}],
    async loader(getAuth){return {baseURL:opts.origin+'/v1', async fetch(url,init){
      const set = access => client.auth.set({path:{id:'proof'},body:{access}})
      if (build==='upgrade') await set('latest')
      const headers = {'content-type':'application/json','authorization':'Bearer '+(await getAuth()).access,'x-build':build}
      const response = await fetch(url,{...init,headers})
      if (!JSON.parse(init.body).stream) return response
      // The test sends a one-byte fault command only after the first event
      // has made the round trip through the SDK consumer.
      const stream = response.body.pipeThrough(new TransformStream({async transform(bytes,out){
        if (bytes[0]===33) process.exit(73)
        if (bytes[0]===63) {
          let content='write-accepted'
          try { await set('obsolete') } catch { content='write-rejected' }
          const event = {choices:[{index:0,delta:{content},finish_reason:'stop'}]}
          out.enqueue(new TextEncoder().encode('data: '+JSON.stringify(event)+'\n\ndata: [DONE]\n\n'))
        } else out.enqueue(bytes)
      }}))
      return new Response(stream,{headers:response.headers})
    }}}},
  provider:{id:'proof',models(){return {turn:{api:{npm:'@ai-sdk/openai-compatible'}}}}},
  config(c){c.provider.proof={models:{}}}
})`

func rollbackArtifact(t *testing.T, root, build string) string {
	t.Helper()
	dir := filepath.Join(root, "proof")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	for _, f := range []struct{ name, body string }{
		{"index.mjs", fmt.Sprintf(rollbackLoader, build)},
		{"package.json", `{"main":"index.mjs","version":"1.0.0"}`},
	} {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.body), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(digest, "%s\x00%x\n", f.name, sha256.Sum256([]byte(f.body)))
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}

func rollbackFixture(t *testing.T, origin string) (*Service, http.Handler, string, string) {
	t.Helper()
	root := t.TempDir()
	digest := rollbackArtifact(t, root, "original")
	instance := fmt.Sprintf(`    js-proof:
      package: proof
      version: "1.0.0"
      trust-group: reviewed
      providers: {proof: magpie-proof}
      options: {origin: %q}
`, origin)
	approval := fmt.Sprintf(`      sha256: %s
      accounts: true
      origins: ["%[2]s"]
      execution:
        proof:
          writeback: true
          models: {turn: openai}
          targets: ["%[2]s/v1/chat/completions"]
`, digest, origin)
	s, h := magpiePublicFixture(t, root, instance, approval, config.PayloadConfig{})
	return s, h, root, digest
}

func rollbackApply(t *testing.T, s *Service, cfg *config.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !s.syncPluginRuntimeConfigForConfig(ctx, cfg) {
		t.Fatal("runtime apply failed")
	}
	s.syncPluginModelRuntime(ctx)
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestMagpieRollbackApprovedArtifact(t *testing.T) {
	var business, native atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wantBuild, wantToken string
		switch r.URL.Path {
		case "/native/chat/completions":
			native.Add(1)
			wantToken = "native-key"
		case "/v1/chat/completions":
			switch business.Add(1) {
			case 1:
				wantBuild, wantToken = "original", "initial"
			case 2:
				wantBuild, wantToken = "upgrade", "latest"
			case 3:
				wantBuild, wantToken = "original", "latest"
			default:
				t.Error("unexpected business replay")
			}
		default:
			t.Errorf("unexpected target %s", r.URL.Path)
		}
		if r.Header.Get("X-Build") != wantBuild || r.Header.Get("Authorization") != "Bearer "+wantToken {
			t.Error("incorrect artifact or grant on outgoing request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"proof-ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(upstream.Close)
	s, h, root, original := rollbackFixture(t, upstream.URL)
	account := s.coreManager.List()[0]
	cfg := s.currentConfig().CloneForRuntime()
	base := upstream.URL + "/native"
	cfg.OpenAICompatibility = []config.OpenAICompatibility{{Name: "rollback", BaseURL: base, Models: []config.OpenAICompatibilityModel{{Name: "native-turn"}}}}
	s.cfgMu.Lock()
	s.cfg = cfg
	s.cfgMu.Unlock()
	const provider = "openai-compatible-rollback"
	_, err := s.coreManager.Register(t.Context(), &coreauth.Auth{ID: "rollback-native", Provider: provider, Status: coreauth.StatusActive, Attributes: map[string]string{
		"compat_name": "rollback", "provider_key": provider, "base_url": base, "api_key": "native-key", coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey,
	}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(model string, ok bool) {
		t.Helper()
		rec := magpiePublicRequest(h, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, model))
		if (rec.Code == 200) != ok || ok && !strings.Contains(rec.Body.String(), "proof-ok") {
			t.Fatalf("%s: status %d, want success=%v", model, rec.Code, ok)
		}
	}
	const route = "magpie-proof/turn"
	policy := os.Getenv("CLIPROXY_BUN_POLICY")
	initial, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	approve := func(digest string) {
		t.Helper()
		if err := os.WriteFile(policy, []byte(strings.Replace(string(initial), original, digest, 1)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A priority change forces preparation even while the old grant remains
	// valid. The changed package must not run before its digest is approved.
	first := s.pluginHost.RegisteredPlugins()[0].RuntimeGeneration
	upgrade := rollbackArtifact(t, root, "upgrade")
	candidate := cfg.CloneForRuntime()
	item := candidate.Plugins.Configs["js-proof"]
	item.Priority++
	candidate.Plugins.Configs["js-proof"] = item
	rollbackApply(t, s, candidate)
	if !s.pluginHost.PluginRegistered("js-proof") || s.pluginHost.RegisteredPlugins()[0].RuntimeGeneration != first {
		t.Fatal("bad candidate displaced approved generation")
	}
	request(route, true)
	request("native-turn", true)
	approve(upgrade)
	rollbackApply(t, s, candidate)
	request(route, true)
	latest, ok := s.coreManager.GetByID(account.ID)
	if !ok || latest.Metadata["magpie_revision"] == account.Metadata["magpie_revision"] {
		t.Fatal("upgrade did not commit new credentials")
	}
	checkGrant := func() {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(cfg.AuthDir, account.ID))
		if err != nil {
			t.Fatal(err)
		}
		doc := ojson.ParseBytes(raw)
		if doc.Get("magpie_revision").String() != latest.Metadata["magpie_revision"] || doc.Get("magpie.auth.access").String() != "latest" || doc.Get("magpie.auth.refresh").String() != "keep" {
			t.Fatal("durable grant changed during rollback")
		}
	}
	checkGrant()
	disabled := cfg.CloneForRuntime()
	disabled.Plugins.Runtimes.Bun.Enabled = false
	item.Enabled = new(bool)
	disabled.Plugins.Configs["js-proof"] = item
	rollbackApply(t, s, disabled)
	if s.pluginHost.PluginRegistered("js-proof") || fetchV1ModelIDs(t, h)[route] {
		t.Fatal("disabled route still published")
	}
	request(route, false)
	request("native-turn", true)
	checkGrant()
	rollbackArtifact(t, root, "original")
	rollbackApply(t, s, cfg)
	if s.pluginHost.PluginRegistered("js-proof") {
		t.Fatal("restored artifact ran without renewed approval")
	}
	approve(original)
	rollbackApply(t, s, cfg)
	request(route, true)
	request("native-turn", true)
	checkGrant()
	if business.Load() != 3 || native.Load() != 3 {
		t.Fatalf("business=%d native=%d", business.Load(), native.Load())
	}
}

func TestMagpieRollbackInFlight(t *testing.T) {
	for _, mode := range []string{"reload", "late-write", "revoke", "reload-revoke", "crash", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			resume := make(chan struct{})
			stopped := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) != 1 {
					t.Error("business request replayed")
					w.WriteHeader(500)
					return
				}
				defer close(stopped)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"before\"}}]}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-resume:
				}
				switch mode {
				case "crash":
					_, _ = io.WriteString(w, "!")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "late-write":
					_, _ = io.WriteString(w, "?")
				default:
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"after\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}
			}))
			t.Cleanup(upstream.Close)
			s, _, _, _ := rollbackFixture(t, upstream.URL)
			account := s.coreManager.List()[0]
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			stream, err := s.coreManager.ExecuteStream(ctx, []string{"magpie-proof"}, coreexecutor.Request{Model: "magpie-proof/turn", Payload: []byte(`{"model":"magpie-proof/turn","messages":[{"role":"user","content":"hi"}],"stream":true}`)}, coreexecutor.Options{SourceFormat: translator.FormatOpenAI, Stream: true})
			if err != nil {
				t.Fatal(err)
			}
			next := func() (coreexecutor.StreamChunk, bool) {
				t.Helper()
				select {
				case chunk, ok := <-stream.Chunks:
					return chunk, ok
				case <-ctx.Done():
					t.Fatal("timed out waiting for stream")
					return coreexecutor.StreamChunk{}, false
				}
			}
			first, _ := next()
			if first.Err != nil || !strings.Contains(string(first.Payload), "before") {
				t.Fatalf("missing initial streamed token: %v", first.Err)
			}
			cfg := s.currentConfig().CloneForRuntime()
			if mode == "reload" || mode == "late-write" || mode == "reload-revoke" {
				generation := s.pluginHost.RegisteredPlugins()[0].RuntimeGeneration
				item := cfg.Plugins.Configs["js-proof"]
				item.Priority++
				cfg.Plugins.Configs["js-proof"] = item
				rollbackApply(t, s, cfg)
				if !s.pluginHost.PluginRegistered("js-proof") || s.pluginHost.RegisteredPlugins()[0].RuntimeGeneration <= generation {
					t.Fatal("replacement was not published")
				}
			}
			switch mode {
			case "revoke", "reload-revoke":
				if err := os.Remove(os.Getenv("CLIPROXY_BUN_POLICY")); err != nil {
					t.Fatal(err)
				}
				rollbackApply(t, s, cfg)
				if s.pluginHost.PluginRegistered("js-proof") {
					t.Fatal("revoked plugin still registered")
				}
			case "shutdown":
				s.pluginHost.ShutdownAllContext(ctx)
			default:
				close(resume)
			}
			var tail strings.Builder
			var failed bool
			for chunk, ok := next(); ok; chunk, ok = next() {
				failed = failed || chunk.Err != nil
				tail.Write(chunk.Payload)
			}
			select {
			case <-stopped:
			case <-ctx.Done():
				t.Fatal("upstream not released")
			}
			if ctx.Err() != nil || hits.Load() != 1 || strings.Contains(tail.String(), "before") {
				t.Fatalf("did not terminate exactly once: %v, hits=%d", ctx.Err(), hits.Load())
			}
			switch mode {
			case "reload":
				if failed || !strings.Contains(tail.String(), "after") {
					t.Fatal("authorized old stream did not drain")
				}
			case "late-write":
				if !strings.Contains(tail.String(), "write-rejected") {
					t.Fatal("retired generation did not reject a credential callback")
				}
			default:
				if !failed || strings.Contains(tail.String(), "after") {
					t.Fatal("interrupted stream reported success")
				}
			}
			if latest, ok := s.coreManager.GetByID(account.ID); !ok || latest.Metadata["magpie_revision"] != account.Metadata["magpie_revision"] {
				t.Fatal("in-flight operation changed grant")
			}
		})
	}
}
