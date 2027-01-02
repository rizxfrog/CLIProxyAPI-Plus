package magpie

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Use the embedded supervisor, not the P0 worker. Both uploads exceed a
// control line, and neither the binary fetch nor the returned response is UTF-8.
func TestExecutionIPCBunBinaryRoundTrip(t *testing.T) {
	previewDone := make(chan struct{})
	const payloadSize = (1 << 20) + 17
	want := make([]byte, payloadSize)
	for i := range want {
		want[i] = byte(i)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/preview":
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(previewDone)
		case "/binary":
			got, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "POST" || r.Header.Get("X-Binary") != "yes" || !bytes.Equal(got, want) {
				t.Error("lost binary upload, method, or headers")
			}
			select {
			case <-previewDone:
			case <-r.Context().Done():
				return
			}
			w.Header().Add("X-Result", "first")
			w.Header().Add("X-Result", "second")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(want)
		default:
			t.Error("unexpected callback")
		}
	}))
	t.Cleanup(server.Close)
	p, id := executionHooks(t, `
const transport = fetch
export default (_, {base}) => ({auth:{provider:'a', loader:async () => ({
  baseURL:base,
  async fetch(url, init) {
    const preview = await transport(base+'/preview', {redirect:'manual'})
    await preview.body.cancel()
    const {pad} = JSON.parse(init.body)
    if (pad !== 'x'.repeat(pad.length)) throw Error()
    const bytes = new Uint8Array(pad.length)
    for (let i=0; i<bytes.length; i++) bytes[i] = i
    const req = new Request(base+'/binary', {method:'POST', headers:{'x-binary':'yes'}, body:bytes, redirect:'manual'})
    const resp = await transport(req)
    if (resp.url !== req.url || resp.redirected || !resp.headers.get('x-result').includes('second')) throw Error()
    return resp
  }
})}})`, server.URL)
	req := ipcRequest([]byte(`{"model":"m","pad":"` + strings.Repeat("x", payloadSize) + `"}`))
	ch := make(chan ipcExecutionResult, 1)
	go func() {
		resp, err := p.execute(t.Context(), id, req, executionLoopback(server, "manual"), nil)
		ch <- ipcExecutionResult{resp, err}
	}()
	got := awaitIPC(t, ch)
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer func() { _ = got.resp.Body.Close() }()
	b, err := io.ReadAll(got.resp.Body)
	if err != nil || got.resp.StatusCode != http.StatusCreated || !strings.Contains(got.resp.Header.Get("X-Result"), "first") || !bytes.Equal(b, want) {
		t.Fatalf("lost response data: status %d, %d bytes, %v", got.resp.StatusCode, len(b), err)
	}
}

func TestExecutionIPCBunCancellationAndCrash(t *testing.T) {
	var hits atomic.Int32
	stopped := make(chan struct{}, 2)
	const partial = "data: first\n\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, partial)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			stopped <- struct{}{}
		case "/fast":
			_, _ = io.WriteString(w, "unblocked")
		default:
			t.Error("unexpected callback")
		}
	}))
	t.Cleanup(server.Close)
	p, id := executionHooks(t, `
const send = fetch
export default (_, {base}) => ({auth:{provider:'a', loader:async () => ({
  baseURL:base,
  fetch(url, init) { return send(new URL(JSON.parse(init.body).path, base), {signal:init.signal}) }
})}})`, server.URL)
	call := func(ctx context.Context, path string) *http.Response {
		t.Helper()
		req := ipcRequest([]byte(`{"model":"m","path":"` + path + `"}`))
		req.Stream, req.Account = path == "/slow", path
		ch := make(chan ipcExecutionResult, 1)
		go func() {
			resp, err := p.execute(ctx, id, req, executionLoopback(server, "follow"), nil)
			ch <- ipcExecutionResult{resp, err}
		}()
		got := awaitIPC(t, ch)
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.resp
	}
	for _, mode := range []string{"close", "context", "crash"} {
		ctx, cancel := context.WithCancel(t.Context())
		slow := call(ctx, "/slow")
		fast := call(t.Context(), "/fast")
		b, err := io.ReadAll(fast.Body)
		_ = fast.Body.Close()
		if err != nil || string(b) != "unblocked" {
			cancel()
			t.Fatal("another account blocked behind a pending download", err)
		}
		buf := make([]byte, len(partial))
		if _, err := io.ReadFull(slow.Body, buf); err != nil || string(buf) != partial {
			cancel()
			t.Fatal("first event was not delivered incrementally", err)
		}
		want := context.Canceled
		switch mode {
		case "close":
			_ = slow.Body.Close()
		case "context":
			cancel()
		case "crash":
			want = errProcessUnavailable
			if err := p.cmd.Process.Kill(); err != nil {
				cancel()
				t.Fatal(err)
			}
			awaitIPC(t, p.done)
		}
		_, err = slow.Body.Read(buf)
		cancel()
		_ = slow.Body.Close()
		awaitIPC(t, stopped)
		if !errors.Is(err, want) {
			t.Fatalf("%s: got %v, want %v", mode, err, want)
		}
	}
	if hits.Load() != 3 {
		t.Fatal("stream was replayed")
	}
}
