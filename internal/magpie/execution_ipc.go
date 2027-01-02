package magpie

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/sync/semaphore"
)

const (
	executionLimit       = 16
	executionUploadLimit = 8 << 20
	executionChunk       = 32 << 10
	executionWindow      = 4
	executionChildren    = 4
	executionSequence    = 64
)

// Inference never borrows a control slot. A callback has its own admission
// budget, charged until the goroutine actually returns, including after abort.
type executionIPC struct {
	slots     chan struct{}
	writes    chan executionWrite
	callbacks *semaphore.Weighted
}

func newExecutionIPC() executionIPC {
	return executionIPC{
		slots: make(chan struct{}, executionLimit), writes: make(chan executionWrite),
		callbacks: semaphore.NewWeighted(64 << 20),
	}
}

type executionHead struct {
	Status  int         `json:"status"`
	Headers http.Header `json:"headers"`
	URL     string      `json:"url,omitempty"`
}

type executionPacket struct {
	controlRequest
	Seq     uint64            `json:"seq,omitempty"`
	Execute *executionRequest `json:"execute,omitempty"`
	Size    *int              `json:"size,omitempty"`
	Head    *executionHead    `json:"head,omitempty"`
	Data    []byte            `json:"data,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// Only the encoded line and the dispatch key enter the writer queue. In
// particular it never holds a reference to the producer's reusable read buffer.
type executionWrite struct {
	id, method string
	seq        uint64
	line       []byte
}

// Each leg charges a whole frame even for one byte. Only process.control
// mutates the counters. A credit acknowledges a frame already queued for the
// peer, never an outstanding upstream Read or a partial downstream Read.
type executionPipe struct {
	data     chan []byte
	permits  chan struct{}
	unread   int
	unacked  int
	uploaded bool
}

func newExecutionPipe() executionPipe {
	p := executionPipe{data: make(chan []byte, executionWindow), permits: make(chan struct{}, executionWindow)}
	for range executionWindow {
		p.permits <- struct{}{}
	}
	return p
}

func (p *executionPipe) credit() bool {
	if p.unacked == 0 {
		return false
	}
	p.unacked--
	p.permits <- struct{}{}
	return true
}

func (p *executionPipe) receive(data []byte) bool {
	if p.unread == executionWindow || len(data) == 0 {
		return false
	}
	p.unread++
	p.data <- data
	return true
}

type executionCall struct {
	p      *process
	req    controlRequest
	ctx    context.Context
	cancel context.CancelFunc
	fetch  func(context.Context, pluginapi.HTTPRequest, string) (*http.Response, error)
	update func(context.Context, json.RawMessage) error

	pipe executionPipe
	head chan *executionHead
	done chan struct{}
	// Dispatcher-owned. Readers observe terminal only after channel close.
	terminal error
	headed   bool
	lastSeq  uint64
	children map[uint64]*executionChild

	// Owned by the downstream reader.
	tail    []byte
	readErr error
}

func (p *process) execute(ctx context.Context, instance string, request executionRequest,
	fetch func(context.Context, pluginapi.HTTPRequest, string) (*http.Response, error),
	update func(context.Context, json.RawMessage) error,
) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := len(request.Body)
	if size > executionUploadLimit {
		return nil, errAccountOversized
	}
	slots := p.streams.slots
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, errProcessUnavailable
	}
	req := controlRequest{Protocol: controlProtocol, ID: rand.Text(), Instance: instance, Method: "execute"}
	line, err := json.Marshal(executionPacket{controlRequest: req, Execute: &request, Size: &size})
	if err != nil || len(line) >= controlLimit {
		<-slots
		if err != nil {
			return nil, errAccountInvalidInput
		}
		return nil, errAccountOversized
	}
	ctx, cancel := context.WithCancel(ctx)
	x := &executionCall{
		p: p, req: req, ctx: ctx, cancel: cancel, fetch: fetch, update: update,
		pipe: newExecutionPipe(), head: make(chan *executionHead, 1), done: make(chan struct{}),
		children: make(map[uint64]*executionChild),
	}
	call := &controlCall{request: req, ctx: ctx, slots: slots, line: append(line, '\n'), execution: x}
	select {
	case p.calls <- call:
	case <-ctx.Done():
		<-slots
		cancel()
		return nil, ctx.Err()
	case <-p.done:
		<-slots
		cancel()
		return nil, errProcessUnavailable
	}
	// Register cancellation only after execute. Keep the slot until the caller
	// has drained or closed the body, even if Bun finished before the first Read.
	context.AfterFunc(ctx, func() {
		select {
		case p.cancels <- req.ID:
		case <-p.done:
		}
	})
	h, err := x.start(request.Body)
	if err != nil {
		if canceled := ctx.Err(); canceled != nil {
			err = canceled
		}
		cancel()
		return nil, err
	}
	return &http.Response{StatusCode: h.Status, Header: h.Headers, Body: x, ContentLength: -1}, nil
}

// Avoid the clock on the normal fast path. Only charge stalls seen by a
// Go sender, not idle upstream reads or time waiting for a response head.
func (x *executionCall) waitCredit(ctx context.Context, pipe *executionPipe) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-pipe.permits:
		return true
	default:
	}
	start := time.Now()
	defer func() { x.p.metrics.creditNanos.Add(uint64(time.Since(start))) }()
	select {
	case <-ctx.Done():
	case <-x.done:
	case <-pipe.permits:
		return true
	}
	return false
}

func (x *executionCall) start(body []byte) (*executionHead, error) {
	for len(body) != 0 {
		if !x.waitCredit(x.ctx, &x.pipe) {
			if err := x.ctx.Err(); err != nil {
				return nil, err
			}
			return nil, x.terminal
		}
		n := min(len(body), executionChunk)
		if err := x.send(x.ctx, "upload", executionPacket{Data: body[:n]}); err != nil {
			return nil, err
		}
		body = body[n:]
	}
	if err := x.send(x.ctx, "upload.end", executionPacket{}); err != nil {
		return nil, err
	}
	select {
	case <-x.ctx.Done():
		return nil, x.ctx.Err()
	case h, ok := <-x.head:
		if err := x.ctx.Err(); err != nil {
			return nil, err
		}
		if !ok {
			return nil, x.terminal
		}
		return h, nil
	}
}

func (x *executionCall) Read(b []byte) (int, error) {
	if x.readErr != nil || len(b) == 0 {
		return 0, x.readErr
	}
	if err := x.ctx.Err(); err != nil {
		return 0, err
	}
	if len(x.tail) == 0 {
		select {
		case <-x.ctx.Done():
			return 0, x.ctx.Err()
		case data, ok := <-x.pipe.data:
			if err := x.ctx.Err(); err != nil {
				return 0, err
			}
			if !ok {
				x.readErr = x.terminal
				x.cancel()
				return 0, x.readErr
			}
			x.tail = data
		}
	}
	n := copy(b, x.tail)
	x.tail = x.tail[n:]
	if len(x.tail) == 0 {
		x.tail = nil
		// Completion can race credit; already buffered bytes still precede
		// the terminal EOF or error.
		_ = x.send(x.ctx, "credit", executionPacket{})
	}
	return n, nil
}

func (x *executionCall) Close() error {
	x.cancel()
	return nil
}

func (x *executionCall) complete(err error) {
	x.terminal = err
	for _, c := range x.children {
		c.cancel()
	}
	close(x.done)
	close(x.head)
	close(x.pipe.data)
}

func (x *executionCall) encode(method string, f executionPacket) []byte {
	f.controlRequest = x.req
	f.Method = method
	b, err := json.Marshal(f)
	if err != nil || len(b) >= controlLimit {
		return nil
	}
	return append(b, '\n')
}

func (x *executionCall) send(ctx context.Context, method string, f executionPacket) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-x.done:
		return x.terminal
	default:
	}
	line := x.encode(method, f)
	if line == nil {
		return errAccountOversized
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-x.done:
		return x.terminal
	case x.p.streams.writes <- executionWrite{id: x.req.ID, seq: f.Seq, method: method, line: line}:
		return nil
	}
}

// Outbound and inbound run on the dispatcher. No writer, HTTP, storage or
// consumer operation may run here. A retired child can have a pending send.
func (x *executionCall) outbound(e executionWrite) bool {
	if x.terminal != nil {
		return false
	}
	p := &x.pipe
	if e.seq != 0 {
		c := x.children[e.seq]
		if c == nil {
			return false
		}
		if e.method == "result" || e.method == "error" {
			x.endChild(e.seq)
			return true
		}
		p = c.pipe
	}
	switch e.method {
	case "upload", "chunk":
		p.unacked++
	case "credit", "upload.credit":
		p.unread--
	case "upload.end":
		p.uploaded = true
	}
	return true
}

func (r *controlReply) executionMethod() bool {
	switch r.Method {
	case "head", "chunk", "result", "error", "upload.credit", "http.open", "http.cancel", "auth.set", "upload", "upload.end", "credit":
		return true
	}
	return false
}

func (r *controlReply) validExecutionFrame() bool {
	open := r.Method == "http.open"
	return r.Account == nil && r.Result == nil && r.Hello == nil &&
		(r.Fetch != nil) == open && (r.Size != nil) == open && (r.Redirect != "") == open &&
		(r.Head != nil) == (r.Method == "head") && (r.Auth != nil) == (r.Method == "auth.set") &&
		(r.Data != nil) == (r.Method == "chunk" || r.Method == "upload") && (r.Error != "") == (r.Method == "error")
}

func (r *controlReply) chunk() []byte {
	d := r.Data
	if len(d) <= 2 || len(d) > base64.StdEncoding.EncodedLen(executionChunk)+2 || d[0] != '"' || d[len(d)-1] != '"' {
		return nil
	}
	d = d[1 : len(d)-1]
	data := make([]byte, base64.StdEncoding.DecodedLen(len(d)))
	n, err := base64.StdEncoding.Decode(data, d)
	if err != nil || n > executionChunk {
		return nil
	}
	return data[:n]
}

func validIPCHeaders(h http.Header) bool {
	if h == nil || !canonicalHeaders(h) {
		return false
	}
	for name, values := range h {
		if !httpguts.ValidHeaderFieldName(name) || len(values) == 0 {
			return false
		}
		for _, v := range values {
			if !httpguts.ValidHeaderFieldValue(v) {
				return false
			}
		}
	}
	return true
}

var (
	errExecutionFailed = errors.New("magpie: execution failed")
	errExecutionAuth   = errors.New("magpie: credential update failed")
)

func executionRPCError(code string) error {
	switch code {
	case "network", "invalid_input", "unsupported", "oversized":
		return accountRPCError(code)
	case "auth":
		return errExecutionAuth
	case "execute":
		return errExecutionFailed
	}
	return nil
}

func (x *executionCall) inbound(r controlReply) ([]byte, bool) {
	if r.Instance != x.req.Instance || !r.validExecutionFrame() {
		return nil, false
	}
	if x.terminal != nil {
		return nil, r.Seq != 0 && r.Seq <= x.lastSeq && (r.Method == "http.cancel" || r.Method == "credit")
	}
	if r.Method == "upload.credit" && r.Seq == 0 {
		return nil, x.pipe.credit()
	}
	if r.Method == "error" && r.Seq == 0 {
		err := executionRPCError(r.Error)
		if err == nil {
			return nil, false
		}
		x.complete(err)
		return nil, true
	}
	if !x.pipe.uploaded {
		return nil, false
	}
	if r.Seq != 0 {
		return x.callback(r)
	}
	switch r.Method {
	case "head":
		h := r.Head
		if x.headed || h.Status < 200 || h.Status > 599 || h.URL != "" || !validIPCHeaders(h.Headers) {
			return nil, false
		}
		x.headed = true
		x.head <- h
	case "chunk":
		return nil, x.headed && x.pipe.receive(r.chunk())
	case "result":
		if !x.headed {
			return nil, false
		}
		for _, c := range x.children {
			if c.pipe == nil { // auth.set may not be detached from its parent
				return nil, false
			}
		}
		x.complete(io.EOF)
	default:
		return nil, false
	}
	return nil, true
}
