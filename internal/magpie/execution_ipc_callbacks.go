package magpie

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// A nil pipe denotes a commit rather than an HTTP stream. The dispatcher
// owns the child table and validates the exact upload length before EOF.
type executionChild struct {
	cancel    context.CancelFunc
	pipe      *executionPipe
	remaining int
}

func (x *executionCall) endChild(seq uint64) {
	x.children[seq].cancel()
	delete(x.children, seq)
}

func (x *executionCall) callback(r controlReply) ([]byte, bool) {
	if r.Method == "http.open" || r.Method == "auth.set" {
		if r.Seq != x.lastSeq+1 || r.Seq > executionSequence || len(x.children) >= executionChildren {
			return nil, false
		}
		x.lastSeq = r.Seq
		return x.openChild(r)
	}
	if r.Seq > x.lastSeq {
		return nil, false
	}
	c := x.children[r.Seq]
	if c == nil {
		// A terminal reply can cross a final credit or abort, and a rejected
		// open can cross request bytes already sent under the initial window.
		return nil, r.Method == "credit" || r.Method == "http.cancel" || r.Method == "upload" || r.Method == "upload.end"
	}
	if c.pipe == nil {
		return nil, false
	}
	switch r.Method {
	case "http.cancel":
		x.endChild(r.Seq)
	case "upload":
		data := r.chunk()
		if c.pipe.uploaded || len(data) > c.remaining || !c.pipe.receive(data) {
			return nil, false
		}
		c.remaining -= len(data)
	case "upload.end":
		if c.pipe.uploaded || c.remaining != 0 {
			return nil, false
		}
		c.pipe.uploaded = true
		close(c.pipe.data)
	case "credit":
		return nil, c.pipe.credit()
	default:
		return nil, false
	}
	return nil, true
}

func (x *executionCall) openChild(r controlReply) ([]byte, bool) {
	cost := int64(1 << 20)
	code := "auth"
	if f := r.Fetch; f != nil {
		if f.Method == "" || f.URL == "" || f.Body != nil || !validIPCHeaders(f.Headers) ||
			*r.Size < 0 || *r.Size > executionUploadLimit {
			return nil, false
		}
		switch r.Redirect {
		case "error", "follow", "manual":
		default:
			return nil, false
		}
		cost += int64(*r.Size)
		code = "network"
	} else if !bytes.HasPrefix(r.Auth, []byte("{")) {
		return nil, false
	}
	budget := x.p.streams.callbacks
	if !budget.TryAcquire(cost) {
		x.p.metrics.denied.Add(1)
		return x.encode("error", executionPacket{Seq: r.Seq, Error: code}), true
	}
	ctx, cancel := context.WithCancel(x.ctx)
	c := &executionChild{cancel: cancel}
	if r.Fetch != nil {
		p := newExecutionPipe()
		c.pipe, c.remaining = &p, *r.Size
	}
	x.children[r.Seq] = c
	x.p.metrics.callbacks.Add(1)
	go func() {
		defer x.p.metrics.callbacks.Add(-1)
		defer budget.Release(cost)
		if ctx.Err() != nil {
			return
		}
		if r.Fetch != nil {
			code = x.forward(ctx, r, c.pipe)
		} else if x.update != nil && x.update(ctx, r.Auth) == nil {
			code = ""
		}
		method := "result"
		if code != "" {
			method = "error"
		}
		_ = x.send(ctx, method, executionPacket{Seq: r.Seq, Error: code})
	}()
	return nil, true
}

func (x *executionCall) forward(ctx context.Context, r controlReply, p *executionPipe) string {
	// HostHTTPClient accepts a buffered upload. Allocate exactly its declared
	// size under the process budget and return credits only after each copy.
	body := make([]byte, 0, *r.Size)
	for {
		select {
		case <-ctx.Done():
			return "network"
		case chunk, ok := <-p.data:
			if !ok {
				if ctx.Err() != nil || x.fetch == nil {
					return "network"
				}
				return x.download(ctx, r, p, body)
			}
			body = append(body, chunk...)
			if x.send(ctx, "upload.credit", executionPacket{Seq: r.Seq}) != nil {
				return "network"
			}
		}
	}
}

func (x *executionCall) download(ctx context.Context, r controlReply, p *executionPipe, body []byte) string {
	f := r.Fetch
	resp, err := x.fetch(ctx, pluginapi.HTTPRequest{
		Method: f.Method, URL: f.URL, Headers: f.Headers, Body: body,
	}, r.Redirect)
	if err != nil {
		if errors.Is(err, errAccountOversized) {
			return "oversized"
		}
		return "network"
	}
	// Cancel must also unblock a body currently inside Read, not just the
	// goroutine waiting for credit. The transport owns the final URL.
	closeBody := sync.OnceFunc(func() { closeSourceBody(resp.Body) })
	stop := context.AfterFunc(ctx, closeBody)
	defer func() {
		stop()
		closeBody()
	}()
	if resp.Request == nil || resp.Request.URL == nil {
		return "network"
	}
	head := &executionHead{Status: resp.StatusCode, Headers: resp.Header, URL: resp.Request.URL.String()}
	if err := x.send(ctx, "head", executionPacket{Seq: r.Seq, Head: head}); err != nil {
		return "oversized"
	}
	buf := make([]byte, executionChunk)
	for {
		if !x.waitCredit(ctx, p) {
			return "network"
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 && x.send(ctx, "chunk", executionPacket{Seq: r.Seq, Data: buf[:n]}) != nil {
			return "network"
		}
		if readErr == io.EOF {
			return ""
		}
		if readErr != nil || n == 0 {
			return "network"
		}
	}
}
