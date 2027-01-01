package magpie

import (
	"bufio"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Compare business fields, not volatile IDs. The Go providers have their own
// transport and authentication, so this comparison deliberately ends at payloads.
func compareNative(t *testing.T, pkg, model string, body map[string]any) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := executor.Request{Model: model, Payload: payload}
	if pkg == "loomy" {
		doc := helps.LoomyChatBody(ojson.NewDoc(payload), model, req)
		if doc.Get("model").String() != model || !doc.Get("stream").Bool() {
			t.Error("native Loomy did not request streaming")
		}
		t.Log("native Loomy requests upstream streaming; JS keeps stream=false")
		return
	}
	native, err := helps.DevEcoPayload(t.Context(), &config.Config{}, nil, req, executor.Options{SourceFormat: translator.FormatOpenAI}, false)
	if err != nil {
		t.Fatal(err)
	}
	doc := ojson.NewDoc(native)
	if doc.Get("model").String() != model || doc.Get("stream").Bool() {
		t.Error("native DevEco differs on model/stream")
	}
}

// Start the user's unmodified Magpie host with a temporary synthetic auth file.
// Its captured fetch must reach only the same loopback fixture as the CPA arm.
func reference(t *testing.T, host string, input map[string]any, handler http.HandlerFunc) {
	t.Helper()
	if !filepath.IsAbs(host) {
		t.Fatal("MAGPIE_HOST must be absolute")
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	provider := input["provider"].(string)
	auth, err := json.Marshal(map[string]any{provider: input["auth"]})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, auth, 0600); err != nil {
		t.Fatal(err)
	}
	preload := filepath.Join(dir, "loopback.mjs")
	if err := os.WriteFile(preload, []byte(`
const localFetch = globalThis.fetch
const origin = process.env.FIXTURE_ORIGIN
globalThis.fetch = (input,init) => {
 const req = new Request(input,init)
 const url = new URL(req.url)
 return localFetch(origin + url.pathname + url.search, {
   method:req.method, headers:req.headers, body:req.body, signal:req.signal, redirect:'manual'
 })
}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bun", "--no-install", "--preload", preload, host)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "FIXTURE_ORIGIN=" + server.URL}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(nil, frameLimit)
	rpc := func(id int, method string, params map[string]any) []byte {
		t.Helper()
		frame, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Write(append(frame, '\n')); err != nil {
			t.Fatal(err)
		}
		var result []byte
		for scanner.Scan() {
			var msg struct {
				ID, Status int
				Event      string
				Data       []byte
				Error      any
				Result     json.RawMessage
			}
			if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if msg.ID != id {
				continue
			}
			if msg.Error != nil {
				t.Fatalf("reference %s failed: %v", method, msg.Error)
			}
			switch msg.Event {
			case "head":
				if msg.Status != 200 {
					t.Fatalf("reference returned %d", msg.Status)
				}
			case "chunk":
				result = append(result, msg.Data...)
			case "":
				if method != "fetch" {
					return msg.Result
				}
				return result
			}
		}
		t.Fatalf("reference stopped during %s: %v", method, scanner.Err())
		return nil
	}
	rpc(1, "init", map[string]any{"directory": dir, "authPath": authPath, "plugins": []any{map[string]any{"spec": provider, "target": input["packageDir"], "options": input["options"]}}})
	b, err := json.Marshal(input["body"])
	if err != nil {
		t.Fatal(err)
	}
	loaded := ojson.NewDoc(rpc(2, "load", map[string]any{"provider": provider}))
	base := loaded.Get("baseURL").String()
	if base == "" || !loaded.Get("fetch").Bool() {
		t.Fatal("reference host did not resolve a custom loader")
	}
	npm := "@ai-sdk/openai-compatible"
	if input["path"] == "/messages" {
		npm = "@ai-sdk/anthropic"
	}
	got := rpc(3, "fetch", map[string]any{"provider": provider, "model": input["body"].(map[string]any)["model"], "url": base + input["path"].(string), "method": "POST", "body": b, "npm": npm})
	if !bytes.Contains(got, []byte("fixture-answer")) {
		t.Fatal("reference missing fixture reply")
	}
	if provider == "deveco" {
		b, err := os.ReadFile(authPath)
		if err != nil || ojson.NewDoc(b).Get("deveco.access").String() != "fixture-renewed" {
			t.Fatal("reference did not commit renewed access")
		}
	}
	t.Log("reference host returned the same fixture answer and passed the same wire assertions")
}
