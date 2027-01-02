package magpie

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func executionHooks(t *testing.T, source, base string) (*process, string) {
	t.Helper()
	spec := processFixture(t, `{"version":"1"}`, source)
	spec.Providers["b"] = "cpa-b"
	spec.Options = map[string]any{"base": base}
	p, _, err := launch(t.Context(), processBun(t), t.TempDir(), []packageSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.stop)
	return p, spec.ID
}

func executionLoopback(server *httptest.Server, redirect string) func(context.Context, pluginapi.HTTPRequest, string) (*http.Response, error) {
	return func(ctx context.Context, req pluginapi.HTTPRequest, mode string) (*http.Response, error) {
		if !strings.HasPrefix(req.URL, server.URL+"/") || mode != redirect {
			return nil, errors.New("unexpected destination or redirect mode")
		}
		r, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
		if err != nil {
			return nil, err
		}
		r.Header = req.Headers
		return server.Client().Do(r)
	}
}

func TestExecutionHooksDirectProtocols(t *testing.T) {
	const payload = `{"model":"upstream","tools":[{"name":"weather"}],"stream":false}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != payload || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Error("direct fetch changed the translated JSON or request method")
		}
		if r.URL.Path == "/v1/messages" {
			if r.Header.Get("X-Api-Key") != "key-a" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected Anthropic credential headers")
			}
		} else if r.Header.Get("Authorization") != "Bearer key-a" || r.Header.Get("X-Api-Key") != "" {
			t.Error("unexpected OpenAI credential headers")
		}
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-magpie-") {
				t.Error("internal context escaped to upstream")
			}
		}
		if r.Header.Get("X-Hook") != "session-a" || r.Header.Get("X-Model") == "" || r.Header.Get("X-Other") != "" {
			t.Error("selected model, session or provider scope lost")
		}
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer server.Close()
	p, id := executionHooks(t, `
export const a = (_, {base}) => ({
  config(c) {
    const models = {}
    for (const [id, npm] of [['chat','openai-compatible'],['responses','openai'],['messages','anthropic'],['unknown','google']]) {
      models[id] = {provider:{npm:'@ai-sdk/'+npm}, headers:{'x-model':id}}
    }
    c.provider.a = {api:base+'/v1/', npm:'@ai-sdk/openai-compatible', models}
  },
  auth:{provider:'a'},
  'chat.headers'({sessionID, model, provider, caller}, output) {
    if (provider.info.id !== 'a' || model.providerID !== 'a' || caller.agent !== 'cpa') throw Error()
    output.headers = {'X-Hook':sessionID, 'X-Magpie-Fallback':'forged'}
  },
})
export const b = () => ({auth:{provider:'b'},'chat.headers'(_, out) {out.headers['X-Other']='wrong'}})
`, server.URL)
	for _, tc := range []struct{ model, format, path string }{
		{"chat", "openai", "/v1/chat/completions"},
		{"responses", "openai-response", "/v1/responses"},
		{"messages", "claude", "/v1/messages"},
		{"chat", "claude", ""}, {"unknown", "openai", ""}, {"messages", "not-supported", ""},
	} {
		req := executionRequest{Provider: "a", Account: "one", Revision: "1", Model: tc.model, Format: tc.format, Session: "session-a", Auth: json.RawMessage(`{"type":"api","key":"key-a"}`), Body: []byte(payload)}
		resp, err := p.execute(t.Context(), id, req, executionLoopback(server, "follow"), nil)
		if tc.path == "" {
			if err == nil {
				_ = resp.Body.Close()
				t.Fatalf("accepted %s as %s", tc.model, tc.format)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		path, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(path) != tc.path {
			t.Fatalf("%s selected %q, want %q: %v", tc.format, path, tc.path, err)
		}
	}
}

func TestExecutionHooksConcurrentWriteback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/final" || r.Header.Get("X-Magpie-Session") != "" || r.Header.Get("Authorization") != "Bearer committed-"+string(body) {
			t.Error("loader used another session or an uncommitted credential")
		}
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	p, id := executionHooks(t, `
const send = fetch
export default ({client}, {base}) => {
  let session
  return {
    auth:{provider:'a', async loader(getAuth, info) {
      const first = await getAuth()
      first.metadata.tenant = 'local mutation'
      if (info.id !== 'a') throw Error()
      return {baseURL:base, async fetch(url, init) {
        if (url !== base+'/chat/completions' || typeof init.body !== 'string' || init.headers.get('x-magpie-session') !== session) throw Error()
        const before = await getAuth()
        if (before.metadata.tenant !== session || before.access !== session) throw Error()
        const result = await client.auth.set({path:{id:'a'}, body:{access:'committed-'+session}})
        const after = await getAuth()
        if (!result.data || after.refresh !== before.refresh || after.access !== 'committed-'+session) throw Error()
        init.headers.set('Authorization', 'Bearer '+after.access)
        const response = await send(new Request(base+'/start', {...init, body:session}))
        if (!response.redirected || response.url !== base+'/final' || response.headers.getSetCookie().length !== 2) throw Error()
        return new Response((await response.text())+':'+(await getAuth()).access, {status:201})
      }}
    }},
    'chat.headers'(input) {session=input.sessionID},
  }
}`, server.URL)
	commits := make(chan string, 2)
	results := make(chan error, 2)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, account := range []string{"one", "two"} {
		go func() {
			auth := json.RawMessage(`{"type":"oauth","access":"` + account + `","refresh":"r-` + account + `","metadata":{"tenant":"` + account + `"}}`)
			req := executionRequest{Provider: "a", Account: account, Revision: "1", Model: "m", Format: "openai", Session: account, Auth: auth, Body: []byte(`{"model":"m"}`)}
			update := func(ctx context.Context, raw json.RawMessage) error {
				var grant struct {
					Access, Refresh string
					Metadata        struct{ Tenant string }
				}
				if json.Unmarshal(raw, &grant) != nil || grant.Access != "committed-"+account || grant.Refresh != "r-"+account || grant.Metadata.Tenant != account {
					t.Error("commit did not contain this account's merged grant")
				}
				commits <- account
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			resp, err := p.execute(ctx, id, req, executionLoopback(server, "follow"), update)
			if err == nil {
				var body []byte
				body, err = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err == nil && (resp.StatusCode != http.StatusCreated || string(body) != account+":committed-"+account) {
					err = errors.New("account scope lost across nested fetch")
				}
			}
			results <- err
		}()
	}
	if awaitIPC(t, commits) == awaitIPC(t, commits) {
		t.Fatal("duplicate writeback")
	}
	close(release)
	for range 2 {
		if err := awaitIPC(t, results); err != nil {
			t.Error(err)
		}
	}
}

func TestExecutionHooksDeniedWrites(t *testing.T) {
	p, id := executionHooks(t, `
export default ({client}) => ({auth:{provider:'a',loader:async getAuth => ({
  baseURL:'https://fixture.invalid', async fetch() {
    const {mode} = await getAuth()
    try {
      if (mode === 'lock') await client.auth.lock({id:'a'}, () => {})
      else if (mode === 'other') await client.auth.set({id:'b',body:{access:'sensitive'}})
      else if (mode === 'rotate') await client.auth.set({id:'a',body:{refresh:'sensitive'}})
      else await client.auth.set({id:'a',body:{access:'denied'}})
    } catch {}
    return Response.json({ok:true})
  }
})}})`, "")
	var commits atomic.Int32
	update := func(context.Context, json.RawMessage) error {
		commits.Add(1)
		return errors.New("sensitive")
	}
	for _, mode := range []string{"other", "rotate", "lock", "ack"} {
		auth := json.RawMessage(`{"type":"oauth","access":"a","refresh":"original","mode":"` + mode + `"}`)
		req := executionRequest{Provider: "a", Model: "m", Format: "openai", Account: "one", Revision: "1", Auth: auth, Body: []byte(`{}`)}
		resp, err := p.execute(t.Context(), id, req, nil, update)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("ignored denied %s", mode)
		}
		if strings.Contains(err.Error(), "sensitive") {
			t.Fatal("exposed a persistence error")
		}
	}
	if commits.Load() != 1 {
		t.Fatal("unexpected credential commit count")
	}
}

func TestAccountUsageReadOnly(t *testing.T) {
	call, reject := accountHooks(t, `
export default ({client}) => ({
  config(c) {c.provider.a = {models:{small:{limit:{context:2048}}}}},
  auth:{provider:'a', async usage(getAuth, provider, {signal}) {
    const auth = await getAuth()
    if (auth.write) {
      try { await client.auth.set({id:'a',body:{access:'sensitive'}}) } catch {}
    }
    if (signal.aborted || provider.models.small.limit.context !== 2048) throw Error()
    auth.tag = 'mutated'
    return {plan:(await getAuth()).tag, windows:[{used:0},{}]}
  }},
})`)
	got := call(accountRequest{Op: "usage", Auth: json.RawMessage(`{"type":"oauth","access":"test","tag":"basic"}`)})
	var usage struct {
		Plan    string
		Windows []struct{ Used *float64 }
	}
	if json.Unmarshal(got.Usage, &usage) != nil || usage.Plan != "basic" || len(usage.Windows) != 2 || usage.Windows[0].Used == nil || *usage.Windows[0].Used != 0 || usage.Windows[1].Used != nil {
		t.Fatal("usage lost account isolation or conflated unknown with zero")
	}
	reject(accountRequest{Op: "usage", Auth: json.RawMessage(`{"type":"oauth","access":"test","write":true}`)})
}

// The optional local packages exercise the embedded supervisor, including
// module-scope fetch capture and both factories in the same MiniMax package.
// Replace only the destination in Go; no vendor host is ever contacted.
func TestExecutionOriginalLoaders(t *testing.T) {
	root := packagePath(t, "")
	var specs []packageSpec
	for _, name := range []string{"zen-free", "loomy", "deveco", "minimax"} {
		dir := filepath.Join(root, name)
		raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
		var info struct{ Version string }
		if err != nil || json.Unmarshal(raw, &info) != nil || info.Version == "" {
			t.Fatalf("missing or invalid package manifest: %s", name)
		}
		spec := packageSpec{ID: name, Dir: dir, Version: info.Version, Providers: map[string]string{name: "test-" + name}}
		switch name {
		case "zen-free":
			spec.Providers = map[string]string{"opencode-zen-free": "test-zen"}
			spec.Options = make(map[string]any)
			for key, value := range zenOptions() {
				spec.Options[key] = value
			}
		case "minimax":
			spec.Providers = map[string]string{"minimax-code": "test-cn", "minimax-code-global": "test-global"}
		}
		specs = append(specs, spec)
	}
	p, _, err := launch(t.Context(), processBun(t), t.TempDir(), specs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.stop)
	for _, tc := range []struct{ pkg, provider, model, path string }{
		{"zen-free", "opencode-zen-free", "chat-free", "/v1/chat/completions"},
		{"loomy", "loomy", "spark-x", "/api/v1/chat/completions"},
		{"deveco", "deveco", "fixture-model", "/sse/codeGenie/maas/v2/no-stream/chat/completions"},
		{"minimax", "minimax-code", "MiniMax-M3", "/mavis/api/v1/llm/v1/messages"},
		{"minimax", "minimax-code-global", "MiniMax-M3", "/mavis/api/v1/llm/v1/messages"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			access := "synthetic-" + tc.provider
			auth := map[string]any{"type": "oauth", "access": access, "refresh": "synthetic-refresh-" + tc.provider, "expires": int64(4102444800000)}
			stream := tc.pkg == "zen-free"
			body := map[string]any{"model": tc.model, "stream": stream, "messages": []map[string]string{{"role": "user", "content": "hello"}}}
			format := "openai"
			switch tc.pkg {
			case "zen-free":
				access = "public"
				auth = map[string]any{"type": "api", "key": access}
			case "loomy":
				body["reasoning_effort"] = "max"
			case "minimax":
				format = "claude"
			}
			credential, err := json.Marshal(auth)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			session := "session-" + tc.provider
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch tc.pkg + r.URL.Path {
				case "zen-free/v1/models":
					_, _ = io.WriteString(w, `{"data":[{"id":"chat-free"}]}`)
					return
				case "zen-free/catalog":
					_, _ = io.WriteString(w, `{"opencode":{"npm":"@ai-sdk/openai-compatible","models":{"chat-free":{"name":"Chat Free","limit":{"context":200000,"output":8192}}}}}`)
					return
				case "zen-free/docs":
					_, _ = io.WriteString(w, "| Model | chat-free | `https://opencode.ai/zen/v1/chat/completions` | sdk |")
					return
				case "deveco/sse/codeGenie/exitSessionQueue":
					_, _ = io.WriteString(w, `{}`)
					return
				}
				posts.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != tc.path || r.Header.Get("Authorization") != "Bearer "+access || r.Header.Get("X-Magpie-Session") != "" {
					t.Error("incorrect package method, path or credential scope")
				}
				var sent map[string]any
				if json.NewDecoder(r.Body).Decode(&sent) != nil || sent["model"] != tc.model || sent["stream"] != stream {
					t.Error("incorrect package model or stream mode")
				}
				switch tc.pkg {
				case "zen-free":
					if r.Header.Get("X-Opencode-Session") == "" {
						t.Error("missing Zen session")
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture-answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				case "loomy":
					if sent["reasoning_effort"] != "high" || r.Header.Get("Token") != access {
						t.Error("missing Loomy token or reasoning rewrite")
					}
				case "deveco":
					if r.Header.Get("Chat-Id") == "" || !strings.HasPrefix(r.Header.Get("X-Deveco-Task"), "msg_") {
						t.Error("missing DevEco task context")
					}
				case "minimax":
					if r.Header.Get("X-Mavis-Session-Id") != session || r.Header.Get("Anthropic-Version") == "" {
						t.Error("missing MiniMax session or Anthropic version")
					}
					_, _ = io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"fixture-answer"}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"fixture-answer"}}]}`)
			}))
			defer server.Close()
			fetch := func(ctx context.Context, req pluginapi.HTTPRequest, redirect string) (*http.Response, error) {
				u, err := url.Parse(req.URL)
				if err != nil {
					return nil, err
				}
				if tc.pkg == "minimax" {
					host := "agent.minimax.cn"
					if tc.provider == "minimax-code-global" {
						host = "agent.minimax.io"
					}
					if u.Host != host || redirect != "manual" {
						return nil, errors.New("incorrect MiniMax region or redirect policy")
					}
				}
				req.URL = server.URL + u.RequestURI()
				return executionLoopback(server, redirect)(ctx, req, redirect)
			}
			req := executionRequest{Provider: tc.provider, Model: tc.model, Format: format, Stream: stream, Session: session, Auth: credential, Account: "fixture", Revision: "1", Body: payload}
			resp, err := p.execute(t.Context(), tc.pkg, req, fetch, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || posts.Load() != 1 || resp.StatusCode != http.StatusOK || !bytes.Contains(got, []byte("fixture-answer")) {
				t.Fatalf("package round trip: status=%d posts=%d err=%v", resp.StatusCode, posts.Load(), err)
			}
			if tc.pkg == "loomy" || tc.pkg == "deveco" {
				compareNative(t, tc.pkg, tc.model, body)
			}
		})
	}
}
