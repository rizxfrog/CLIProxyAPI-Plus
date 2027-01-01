// Package magpie exercises the optional Bun bridge against loopback fixtures only.
package magpie

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	frameLimit   = 8 << 20
	chunkSize    = 16 << 10
	maxCalls     = 16
	maxCallbacks = 8
)

var errStopped = errors.New("magpie: worker stopped")

type frame struct {
	Op      string         `json:"op"`
	ID      uint64         `json:"id"`
	Sub     uint64         `json:"sub,omitempty"`
	Input   map[string]any `json:"input,omitempty"`
	URL     string         `json:"url,omitempty"`
	Method  string         `json:"method,omitempty"`
	Headers [][2]string    `json:"headers,omitempty"`
	Status  int            `json:"status,omitempty"`
	Body    []byte         `json:"body,omitempty"`
}

func (f frame) header() http.Header {
	h := make(http.Header, len(f.Headers))
	for _, pair := range f.Headers {
		h.Add(pair[0], pair[1])
	}
	return h
}

type worker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	done   chan struct{}
	writes sync.Mutex
	calls  sync.Map
	active atomic.Int32
	seq    atomic.Uint64
}

type exchange struct {
	w         *worker
	id        uint64
	ctx       context.Context
	stop      context.CancelCauseFunc
	inbox     chan frame
	requests  sync.Map
	callbacks atomic.Int32
	reads     atomic.Int64
	server    *httptest.Server
	remaining []byte
	once      sync.Once
}

type download struct {
	credit chan struct{}
	cancel context.CancelFunc
}

func start(t *testing.T) *worker {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		if os.Getenv("MAGPIE_PACKAGES") != "" {
			t.Fatal("P0 requested but Bun is unavailable")
		}
		t.Skip("P0 needs Bun")
	}
	script, err := filepath.Abs("worker.mjs")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bun, "--no-install", script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"HOME=" + cmd.Dir, "TMPDIR=" + cmd.Dir, "BUN_INSTALL_AUTO=disable"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w := &worker{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go w.read(stdout)
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-w.done })
	return w
}

func (w *worker) send(f frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(b) >= frameLimit {
		return errors.New("magpie: oversized frame")
	}
	w.writes.Lock()
	defer w.writes.Unlock()
	_, err = w.stdin.Write(append(b, '\n'))
	return err
}

func (w *worker) read(r io.Reader) {
	defer func() {
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
		w.calls.Range(func(_, v any) bool { v.(*exchange).stop(errStopped); return true })
		close(w.done)
	}()
	scan := bufio.NewScanner(r)
	scan.Buffer(nil, frameLimit)
	for scan.Scan() {
		var f frame
		if json.Unmarshal(scan.Bytes(), &f) != nil {
			return
		}
		value, ok := w.calls.Load(f.ID)
		if !ok {
			continue
		}
		x := value.(*exchange)
		switch f.Op {
		case "http":
			if f.Sub == 0 || x.callbacks.Add(1) > maxCallbacks {
				return
			}
			ctx, cancel := context.WithCancel(x.ctx)
			d := &download{make(chan struct{}, 1), cancel}
			if _, exists := x.requests.LoadOrStore(f.Sub, d); exists {
				cancel()
				return
			}
			go x.forward(ctx, f, d)
		case "credit", "cancel":
			if v, ok := x.requests.Load(f.Sub); ok {
				d := v.(*download)
				if f.Op == "cancel" {
					d.cancel()
				} else {
					select {
					case d.credit <- struct{}{}:
					default:
						return
					}
				}
			}
		case "head", "data", "end", "error":
			if f.Sub != 0 || (f.Op == "data" && (len(f.Body) == 0 || len(f.Body) > chunkSize)) {
				return
			}
			select {
			case x.inbox <- f:
			default:
				return
			}
		default:
			return
		}
	}
}

func (x *exchange) forward(ctx context.Context, f frame, d *download) {
	defer x.callbacks.Add(-1)
	defer d.cancel()
	defer x.requests.Delete(f.Sub)
	msg := frame{ID: x.id, Sub: f.Sub, Op: "error"}
	defer func() {
		if ctx.Err() == nil {
			_ = x.w.send(msg)
		}
	}()
	u, err := url.Parse(f.URL)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return
	}
	// The plugin can select a path but never a dial target, proxy or redirect.
	body := f.Body
	if f.Method == "POST" && reqTarget(ctx, u) {
		doc := ojson.NewDoc(body)
		helps.FinalizePayloadDoc(ctx, doc)
		body = doc.Bytes()
	}
	req, err := http.NewRequestWithContext(ctx, f.Method, x.server.URL+u.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header = f.header()
	req.Header.Del("Content-Length")
	req.Header.Del("Connection")
	req.Header.Del("Proxy-Authorization")
	res, err := x.roundTrip(req, body)
	if err != nil {
		return
	}
	defer func() { _ = res.Body.Close() }()
	head := frame{ID: x.id, Sub: f.Sub, Op: "head", Status: res.StatusCode}
	for k, vs := range res.Header {
		for _, v := range vs {
			head.Headers = append(head.Headers, [2]string{k, v})
		}
	}
	if x.w.send(head) != nil {
		return
	}
	buf := make([]byte, chunkSize)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.credit:
		}
		x.reads.Add(1)
		n, err := res.Body.Read(buf)
		if n > 0 && x.w.send(frame{ID: x.id, Sub: f.Sub, Op: "data", Body: buf[:n]}) != nil {
			return
		}
		if err != nil {
			if err == io.EOF {
				msg.Op = "end"
			}
			return
		}
	}
}

// Registered executors receive the real host client. Standalone probes and
// registrars, which have no such client, use the loopback server's transport.
type clientKey struct{}

func (x *exchange) roundTrip(req *http.Request, body []byte) (*http.Response, error) {
	ctx := req.Context()
	client, ok := ctx.Value(clientKey{}).(pluginapi.HostHTTPClient)
	if !ok {
		return x.server.Client().Transport.RoundTrip(req)
	}
	stream, err := client.DoStream(ctx, pluginapi.HTTPRequest{Method: req.Method, URL: req.URL.String(), Headers: req.Header, Body: body})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: stream.StatusCode, Header: stream.Headers, Body: io.NopCloser(&hostReader{ctx: ctx, chunks: stream.Chunks})}, nil
}

// DoStream produces up to 32 KiB per chunk, independently of IPC framing.
// Keep only the unread tail while awaiting the next credit.
type hostReader struct {
	ctx    context.Context
	chunks <-chan pluginapi.HTTPStreamChunk
	tail   []byte
}

func (r *hostReader) Read(p []byte) (int, error) {
	for len(r.tail) == 0 {
		select {
		case <-r.ctx.Done():
			return 0, context.Cause(r.ctx)
		case c, ok := <-r.chunks:
			if !ok {
				return 0, io.EOF
			}
			if c.Err != nil {
				return 0, c.Err
			}
			r.tail = c.Payload
		}
	}
	n := copy(p, r.tail)
	r.tail = r.tail[n:]
	return n, nil
}

// Only the host can classify the final business hop. Ancillary requests never
// inherit rules intended for inference.
type inferenceTarget struct{}

func reqTarget(ctx context.Context, u *url.URL) bool {
	target, ok := ctx.Value(inferenceTarget{}).(string)
	return ok && target == u.Scheme+"://"+u.Host+u.Path
}

func (w *worker) call(ctx context.Context, input map[string]any, upstream http.Handler) (*http.Response, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if w.active.Add(1) > maxCalls {
		w.active.Add(-1)
		return nil, errors.New("magpie: call capacity exhausted")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	x := &exchange{w: w, id: w.seq.Add(1), ctx: ctx, stop: cancel, inbox: make(chan frame, 2), server: httptest.NewServer(upstream)}
	w.calls.Store(x.id, x)
	if err := w.send(frame{ID: x.id, Op: "execute", Input: input}); err != nil {
		cancel(err)
		_ = x.Close()
		return nil, err
	}
	// Queue abort after execute even when the caller cancels during serialization.
	context.AfterFunc(ctx, func() { _ = x.Close() })
	select {
	case <-w.done:
		cancel(errStopped)
		return nil, errStopped
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case f := <-x.inbox:
		if f.Op != "head" {
			err := errors.New("magpie: plugin failed before headers")
			cancel(err)
			return nil, err
		}
		return &http.Response{StatusCode: f.Status, Header: f.header(), Body: x}, nil
	}
}

func (x *exchange) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(x.remaining) == 0 {
		if err := context.Cause(x.ctx); err != nil {
			return 0, err
		}
		if err := x.w.send(frame{ID: x.id, Op: "credit"}); err != nil {
			return 0, err
		}
		select {
		case <-x.ctx.Done():
			return 0, context.Cause(x.ctx)
		case f := <-x.inbox:
			switch f.Op {
			case "end":
				x.stop(io.EOF)
				return 0, io.EOF
			case "data":
				x.remaining = f.Body
			default:
				err := errors.New("magpie: failed response stream")
				x.stop(err)
				return 0, err
			}
		}
	}
	n := copy(p, x.remaining)
	x.remaining = x.remaining[n:]
	return n, nil
}

func (x *exchange) Close() error {
	x.once.Do(func() {
		x.stop(context.Canceled)
		x.w.calls.Delete(x.id)
		_ = x.w.send(frame{ID: x.id, Op: "abort"})
		x.server.Close()
		x.w.active.Add(-1)
	})
	return nil
}
