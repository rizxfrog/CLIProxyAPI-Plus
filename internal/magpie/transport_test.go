package magpie

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A deterministic control alongside the opt-in unmodified package suite.
func control(t *testing.T) func(string) map[string]any {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"package.json": `{"main":"index.mjs"}`, "index.mjs": `
const transport = globalThis.fetch
export default async function plugin() {
 return {auth:{provider:'control',async loader(getAuth){
  const {token} = await getAuth()
  return {baseURL:'https://fixture.invalid',fetch(url,init){
   const body = {...JSON.parse(init.body), injected:'plugin', remove:true}
   const request = {...init,headers:{authorization:'Bearer '+token},body:JSON.stringify(body)}
   if (body.cancelFirst) {
     return transport(url+'/preview',request).then(async preview => {
       await preview.body.cancel()
       return transport(url,request)
     })
   }
   return transport(url,request)
  }}
 }}}
}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return func(account string) map[string]any {
		return map[string]any{"packageDir": dir, "provider": "control", "auth": map[string]string{"token": account}, "path": "/chat", "body": map[string]string{"model": "p0"}}
	}
}

func TestAccountPayloadIsolation(t *testing.T) {
	w := start(t)
	input := control(t)
	models := []config.PayloadModelRule{{Name: "p0"}}
	cfg := &config.Config{Payload: config.PayloadConfig{
		Default:  []config.PayloadRule{{Models: models, Params: map[string]any{"missing": "default"}}},
		Override: []config.PayloadRule{{Models: models, Params: map[string]any{"injected": "configured"}}},
		Filter:   []config.PayloadFilterRule{{Models: models, Params: []string{"remove"}}},
	}}
	var wg sync.WaitGroup
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	for _, account := range []string{"alice", "bob"} {
		wg.Go(func() {
			var count atomic.Int32
			finalize := helps.NewPayloadFinalizer(cfg, "control", "p0", "openai", "", nil, executor.Request{Model: "p0"}, executor.Options{})
			ctx := helps.WithPayloadFinalizer(context.WithValue(t.Context(), inferenceTarget{}, "https://fixture.invalid/chat"), func(b []byte) []byte { count.Add(1); return finalize(b) })
			res, err := w.call(ctx, input(account), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				arrived <- struct{}{}
				<-release
				var body map[string]any
				b, err := io.ReadAll(r.Body)
				if err != nil || json.Unmarshal(b, &body) != nil || body["injected"] != "configured" || body["missing"] != "default" || body["remove"] != nil || count.Load() != 1 {
					t.Errorf("wire payload %s, passes=%d", b, count.Load())
				}
				if r.Header.Get("Authorization") != "Bearer "+account {
					t.Error("cross-account header")
				}
				rw.WriteHeader(201)
				_, _ = io.WriteString(rw, strings.Repeat(account, 20000))
			}))
			if err != nil {
				arrived <- struct{}{}
				t.Error(err)
				return
			}
			defer func() { _ = res.Body.Close() }()
			b, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != 201 || string(b) != strings.Repeat(account, 20000) {
				t.Errorf("bad stream: %d bytes, %v", len(b), err)
			}
		})
	}
	<-arrived
	<-arrived
	close(release)
	wg.Wait()
}

func TestPluginCancelsOnlyItsSubrequest(t *testing.T) {
	w := start(t)
	input := control(t)("preview")
	input["body"] = map[string]bool{"cancelFirst": true}
	canceled := make(chan struct{})
	res, err := w.call(t.Context(), input, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/preview" {
			rw.(http.Flusher).Flush()
			<-r.Context().Done()
			close(canceled)
			return
		}
		// No data is returned on the second hop until the first is canceled.
		<-canceled
		_, _ = io.WriteString(rw, "continued")
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil || string(b) != "continued" {
		t.Fatalf("subrequest cancellation broke parent: %v", err)
	}
}

func TestBackpressureCancellationAndCrash(t *testing.T) {
	w := start(t)
	input := control(t)
	var hits atomic.Int32
	for _, crash := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		res, err := w.call(ctx, input("slow"), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			defer close(stopped)
			hits.Add(1)
			_, _ = io.WriteString(rw, "data: partial\n\n")
			rw.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		x := res.Body.(*exchange)
		if len(x.inbox) != 0 {
			t.Fatal("output without credit")
		}
		fast, err := w.call(ctx, input("fast"), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(rw, "other") }))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		b, err := io.ReadAll(fast.Body)
		_ = fast.Body.Close()
		if err != nil || string(b) != "other" {
			cancel()
			t.Fatalf("blocked peer: %v", err)
		}
		if x.reads.Load() != 0 || len(x.inbox) != 0 {
			cancel()
			t.Fatal("inner or outer stream advanced without consumer credit")
		}
		buf := make([]byte, len("data: partial\n\n"))
		if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != "data: partial\n\n" {
			cancel()
			t.Fatal("missing first event", err)
		}
		if x.reads.Load() != 1 {
			cancel()
			t.Fatal("one pull must read exactly one fixture chunk")
		}
		want := context.Canceled
		if crash {
			want = errStopped
			if err := w.cmd.Process.Kill(); err != nil {
				cancel()
				t.Fatal(err)
			}
			<-w.done
		} else {
			cancel()
		}
		_, err = res.Body.Read(buf)
		cancel()
		_ = res.Body.Close()
		<-stopped
		if !errors.Is(err, want) {
			t.Fatalf("stream error = %v, want %v", err, want)
		}
		if _, ok := w.calls.Load(x.id); ok {
			t.Fatal("call leaked")
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("unexpected replay: %d upstream calls", hits.Load())
	}
}
