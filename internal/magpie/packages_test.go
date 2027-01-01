package magpie

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

// MAGPIE_PACKAGES must point at a trusted local plugins/packages checkout.
// These are actual JS imports, not a sandbox. All fetches go to the Go fixture.
func packagePath(t *testing.T, name string) string {
	t.Helper()
	root := os.Getenv("MAGPIE_PACKAGES")
	if root == "" {
		t.Skip("set MAGPIE_PACKAGES to run the local package proof")
	}
	if !filepath.IsAbs(root) {
		t.Fatal("MAGPIE_PACKAGES must be absolute")
	}
	return filepath.Join(root, name)
}

func zenOptions() map[string]string {
	return map[string]string{"baseURL": "https://fixture.invalid/v1", "catalogURL": "https://fixture.invalid/catalog", "docsURL": "https://fixture.invalid/docs"}
}

func TestOriginalPackages(t *testing.T) {
	root := packagePath(t, "")
	for _, name := range []string{"zen-free", "loomy", "deveco", "minimax"} {
		dir := filepath.Join(root, name)
		pkg, err := os.ReadFile(filepath.Join(dir, "package.json"))
		var meta struct{ Name, Version string }
		if err != nil || json.Unmarshal(pkg, &meta) != nil {
			t.Fatalf("missing or invalid manifest: %s", name)
		}
		t.Logf("%s@%s sha256=%s", meta.Name, meta.Version, packageDigest(t, dir))
	}
	w := start(t)
	call := func(t *testing.T, input map[string]any, upstream http.HandlerFunc) []byte {
		t.Helper()
		res, err := w.call(t.Context(), input, upstream)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("package response: HTTP %d, read error %v, body %q", res.StatusCode, err, body)
		}
		return body
	}

	t.Run("minimax server entry", func(t *testing.T) {
		data := call(t, map[string]any{"packageDir": filepath.Join(root, "minimax")}, func(rw http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected discovery request: %s", r.URL.Path)
			rw.WriteHeader(http.StatusBadRequest)
		})
		var got struct{ Providers, Tools []string }
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Providers, []string{"minimax-code", "minimax-code-global"}) || len(got.Tools) == 0 {
			t.Fatalf("expected both providers and server-only tools: %s", data)
		}
		slices.Sort(got.Tools)
		if len(slices.Compact(got.Tools)) != len(got.Tools) {
			t.Fatal("duplicate tool registration")
		}
	})

	for _, tc := range []struct{ pkg, provider, model, path, outbound string }{
		{"zen-free", "opencode-zen-free", "chat-free", "/chat/completions", "/v1/chat/completions"},
		{"loomy", "loomy", "spark-x", "/chat/completions", "/api/v1/chat/completions"},
		{"deveco", "deveco", "fixture-model", "/chat/completions", "/sse/codeGenie/maas/v2/no-stream/chat/completions"},
		{"minimax", "minimax-code", "MiniMax-M3", "/messages", "/mavis/api/v1/llm/v1/messages"},
		{"minimax", "minimax-code-global", "MiniMax-M3", "/messages", "/mavis/api/v1/llm/v1/messages"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			access := "fixture-" + tc.provider
			auth := map[string]any{"type": "oauth", "access": access, "refresh": "refresh-" + tc.provider, "expires": time.Now().Add(time.Hour).UnixMilli()}
			body := map[string]any{"model": tc.model, "messages": []any{map[string]string{"role": "user", "content": "hello"}}, "stream": false}
			input := map[string]any{"packageDir": filepath.Join(root, tc.pkg), "provider": tc.provider, "auth": auth, "path": tc.path, "body": body}
			switch tc.pkg {
			case "zen-free":
				access = "public"
				input["auth"] = map[string]string{"type": "api", "key": "public"}
				input["options"] = zenOptions()
				body["stream"] = true
			case "loomy":
				body["reasoning_effort"] = "max"
			case "deveco":
				auth["expires"] = 1
				access = "fixture-renewed"
			}
			upstream := func(rw http.ResponseWriter, r *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				switch tc.pkg + r.URL.Path {
				case "zen-free/v1/models":
					io.WriteString(rw, `{"data":[{"id":"chat-free"}]}`)
					return
				case "zen-free/catalog":
					io.WriteString(rw, `{"opencode":{"npm":"@ai-sdk/openai-compatible","models":{"chat-free":{"name":"Chat Free","limit":{"context":200000,"output":8192}}}}}`)
					return
				case "zen-free/docs":
					io.WriteString(rw, "| Model | chat-free | `https://opencode.ai/zen/v1/chat/completions` | sdk |")
					return
				case "deveco/authrouter/auth/api/jwToken/check":
					if r.Header.Get("jwtToken") != "refresh-deveco" || r.Header.Get("refresh") != "true" {
						t.Error("missing synthetic refresh credentials")
					}
					io.WriteString(rw, `{"status":true,"userInfo":{"accessToken":"fixture-renewed","nationalCode":"CN","realName":true}}`)
					return
				case "minimax/mavis/api/v1/models":
					io.WriteString(rw, `{"models":[]}`)
					return
				case "loomy/api/v1/models":
					io.WriteString(rw, `{"data":[{"id":"spark-x","type":"chat"}]}`)
					return
				case "deveco/codeGenie/modelConfig":
					io.WriteString(rw, `{}`)
					return
				case "deveco/sse/codeGenie/exitSessionQueue":
					io.WriteString(rw, `{}`)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != tc.outbound || r.Header.Get("Authorization") != "Bearer "+access {
					t.Errorf("unexpected route or credential: %s %s", r.Method, r.URL.Path)
				}
				var sent map[string]any
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil || sent["model"] != tc.model {
					t.Errorf("outbound model: %v, decode error: %v", sent["model"], err)
				}
				switch tc.pkg {
				case "zen-free":
					if r.Header.Get("x-opencode-session") == "" || sent["stream"] != true {
						t.Error("missing Zen session or streaming mode")
					}
					rw.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(rw, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture-answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				case "loomy":
					if sent["stream"] != false || sent["reasoning_effort"] != "high" || r.Header.Get("token") != access {
						t.Error("missing Loomy reasoning rewrite or token")
					}
				case "deveco":
					if r.Header.Get("Chat-Id") == "" || !strings.HasPrefix(r.Header.Get("x-deveco-task"), "msg_") {
						t.Error("missing DevEco conversation or task")
					}
				case "minimax":
					if r.Header.Get("X-Mavis-Session-Id") == "" || r.Header.Get("anthropic-version") == "" {
						t.Error("missing MiniMax conversation or Anthropic version")
					}
					io.WriteString(rw, `{"type":"message","content":[{"type":"text","text":"fixture-answer"}]}`)
					return
				}
				io.WriteString(rw, `{"choices":[{"message":{"role":"assistant","content":"fixture-answer"}}]}`)
			}
			data := call(t, input, upstream)
			if !bytes.Contains(data, []byte("fixture-answer")) {
				t.Fatalf("missing upstream answer: %q", data)
			}
			if tc.pkg == "loomy" || tc.pkg == "deveco" {
				compareNative(t, tc.pkg, tc.model, body)
			}
			if host := os.Getenv("MAGPIE_HOST"); host != "" {
				reference(t, host, input, upstream)
			}
		})
	}
}
