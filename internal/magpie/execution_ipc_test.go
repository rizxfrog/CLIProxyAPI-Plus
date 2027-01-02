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

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type ipcExecutionResult struct {
	resp *http.Response
	err  error
}

func ipcRequest(body []byte) executionRequest {
	return executionRequest{Provider: "a", Account: "one", Revision: "1", Session: "fixture",
		Format: translator.FormatOpenAI.String(), Model: "m", Auth: json.RawMessage(`{"type":"api","key":"fixture"}`), Body: body}
}

func (peer *ipcPeer) execute(ctx context.Context, body []byte,
	fetch func(context.Context, pluginapi.HTTPRequest, string) (*http.Response, error),
	update func(context.Context, json.RawMessage) error,
) (controlReply, <-chan ipcExecutionResult) {
	peer.Helper()
	result := make(chan ipcExecutionResult, 1)
	go func() {
		r, err := peer.p.execute(ctx, "fixture", ipcRequest(body), fetch, update)
		result <- ipcExecutionResult{r, err}
	}()
	var open executionPacket
	peer.read(&open)
	if open.Method != "execute" || open.ID == "" || open.Size == nil || *open.Size != len(body) || open.Execute == nil {
		peer.Fatal("invalid execution envelope")
	}
	if len(body) == 0 {
		var end controlReply
		peer.read(&end)
		if end.Method != "upload.end" || end.ID != open.ID {
			peer.Fatal("missing empty upload end")
		}
	}
	return controlReply{ID: open.ID, Instance: open.Instance}, result
}

func TestExecutionIPCUploadCreditAndControl(t *testing.T) {
	peer := newIPCPeer(t)
	if _, err := peer.p.execute(t.Context(), "fixture", ipcRequest(make([]byte, executionUploadLimit+1)), nil, nil); !errors.Is(err, errAccountOversized) {
		t.Fatal("accepted over-budget upload")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	part := bytes.Repeat([]byte{0, 255, '\n', 0x80}, executionChunk/4)
	parent, result := peer.execute(ctx, bytes.Repeat(part, executionWindow+2), nil, nil)
	readChunk := func() {
		t.Helper()
		var chunk controlReply
		peer.read(&chunk)
		if chunk.Method != "upload" || chunk.ID != parent.ID || !bytes.Equal(chunk.chunk(), part) {
			t.Fatal("corrupted request bytes")
		}
	}
	for range executionWindow {
		readChunk()
	}
	// This control must be the next frame. No credit is available to read
	// ahead into the next upload, but other calls must remain dispatchable.
	other, ch := peer.begin(t.Context(), "models", nil)
	peer.send(controlReply{Method: "account", ID: other.ID, Instance: other.Instance, Account: &accountReply{Models: []string{"ok"}}})
	if got := awaitIPC(t, ch); got.err != nil || len(got.reply.Models) != 1 || got.reply.Models[0] != "ok" {
		t.Fatal("upload stalled control messages")
	}
	parent.Method = "upload.credit"
	peer.send(parent)
	readChunk()
	cancel()
	var abort controlRequest
	peer.read(&abort)
	if abort.Method != "cancel" || abort.ID != parent.ID || !errors.Is(awaitIPC(t, result).err, context.Canceled) {
		t.Fatal("blocked uploader did not abort")
	}
	peer.send(parent) // a late credit cannot revive the upload
	var pending [executionLimit]<-chan ipcExecutionResult
	for i := range pending {
		_, pending[i] = peer.execute(t.Context(), nil, nil, nil)
	}
	cleanup, done := peer.begin(t.Context(), "cancel", nil)
	peer.send(controlReply{Method: "account", ID: cleanup.ID, Instance: cleanup.Instance, Account: &accountReply{}})
	if err := awaitIPC(t, done).err; err != nil {
		t.Fatal("execution admission consumed the cleanup slot", err)
	}
	_ = peer.Close()
	for _, pendingCall := range pending {
		if !errors.Is(awaitIPC(t, pendingCall).err, errProcessUnavailable) {
			t.Fatal("EOF did not fail pending executions")
		}
	}
}

type ipcPullBody struct {
	reads  atomic.Int32
	closed chan struct{}
}

func (b *ipcPullBody) Read(p []byte) (int, error) {
	p[0] = byte(b.reads.Add(1))
	return 1, nil
}

func (b *ipcPullBody) Close() error {
	close(b.closed)
	return nil
}

func TestExecutionIPCChildCreditAndCommit(t *testing.T) {
	peer := newIPCPeer(t)
	type marker struct{}
	ctx := context.WithValue(t.Context(), marker{}, "parent")
	body := &ipcPullBody{closed: make(chan struct{})}
	fetch := func(ctx context.Context, req pluginapi.HTTPRequest, redirect string) (*http.Response, error) {
		if ctx.Value(marker{}) != "parent" || redirect != "manual" || req.URL != "https://fixture.invalid/data" {
			t.Error("lost callback context")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: httptest.NewRequest("GET", req.URL, nil), Body: body}, nil
	}
	entered, release := make(chan struct{}), make(chan struct{})
	update := func(ctx context.Context, auth json.RawMessage) error {
		if ctx.Value(marker{}) != "parent" || string(auth) != `{"access":"new"}` {
			t.Error("commit lost scope or grant")
		}
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	parent, result := peer.execute(ctx, nil, fetch, update)
	child := parent
	child.Seq = 1
	open := child
	open.Method, open.Redirect, open.Size = "http.open", "manual", new(int)
	open.Fetch = &accountFetch{Method: "GET", URL: "https://fixture.invalid/data", Headers: http.Header{}}
	peer.send(open)
	child.Method = "upload.end"
	peer.send(child)
	var head controlReply
	peer.read(&head)
	if head.Method != "head" || head.Seq != 1 || head.Head == nil || head.Head.URL != open.Fetch.URL {
		t.Fatal("missing nested response URL")
	}
	readChunk := func(i int) {
		t.Helper()
		var frame controlReply
		peer.read(&frame)
		if frame.Method != "chunk" || frame.Seq != 1 || !bytes.Equal(frame.chunk(), []byte{byte(i)}) {
			t.Fatal("unexpected download or premature auth acknowledgement")
		}
	}
	for i := range executionWindow {
		readChunk(i + 1)
	}
	commit := parent
	commit.Method, commit.Seq, commit.Auth = "auth.set", 2, json.RawMessage(`{"access":"new"}`)
	peer.send(commit)
	awaitIPC(t, entered)
	if body.reads.Load() != executionWindow {
		t.Fatal("nested reader ran past its credit window")
	}
	child.Method = "credit"
	peer.send(child)
	readChunk(executionWindow + 1)
	child.Method = "http.cancel"
	peer.send(child)
	awaitIPC(t, body.closed)
	if body.reads.Load() != executionWindow+1 {
		t.Fatal("credit did not bound upstream pulls")
	}
	close(release)
	var ack controlReply
	peer.read(&ack)
	if ack.Method != "result" || ack.Seq != 2 || ack.ID != parent.ID {
		t.Fatal("missing credential acknowledgement")
	}
	parent.Method, parent.Head = "head", &executionHead{Status: 200, Headers: http.Header{}}
	peer.send(parent)
	parent.Method, parent.Head = "result", nil
	peer.send(parent)
	got := awaitIPC(t, result)
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer func() { _ = got.resp.Body.Close() }()
	if b, err := io.ReadAll(got.resp.Body); len(b) != 0 || err != nil {
		t.Fatal("child cancellation broke its parent")
	}
}

func TestExecutionIPCPartialReadAndStreamError(t *testing.T) {
	peer := newIPCPeer(t)
	parent, result := peer.execute(t.Context(), nil, nil, nil)
	frame := parent
	frame.Method, frame.Head = "head", &executionHead{Status: 200, Headers: http.Header{}}
	peer.send(frame)
	got := awaitIPC(t, result)
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer func() { _ = got.resp.Body.Close() }()
	frame.Method, frame.Head, frame.Data = "chunk", nil, json.RawMessage(`"AAH/"`)
	peer.send(frame)
	buf := make([]byte, 3)
	if _, err := io.ReadFull(got.resp.Body, buf[:1]); err != nil {
		t.Fatal(err)
	}
	// No credit can precede this control: the consumer still owns a tail.
	req, done := peer.begin(t.Context(), "models", nil)
	peer.send(controlReply{Method: "account", ID: req.ID, Instance: req.Instance, Account: &accountReply{}})
	if err := awaitIPC(t, done).err; err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(got.resp.Body, buf[1:]); err != nil || !bytes.Equal(buf, []byte{0, 1, 255}) {
		t.Fatal("partial read lost the remainder")
	}
	var ack controlReply
	peer.read(&ack)
	if ack.ID != parent.ID || ack.Method != "credit" || ack.Seq != 0 {
		t.Fatal("missing outer credit")
	}
	peer.send(frame)
	parent.Method, parent.Error = "error", "network"
	peer.send(parent)
	rest, err := io.ReadAll(got.resp.Body)
	if !errors.Is(err, errAccountNetwork) || !bytes.Equal(rest, buf) {
		t.Fatal("stream failure lost queued bytes or became a successful EOF")
	}
}

func TestExecutionIPCRejectsInvalidFrames(t *testing.T) {
	for _, tc := range []string{"credit before upload", "foreign", "bad error", "missing head", "mixed", "short upload", "oversized upload", "bad base64", "large chunk", "credit overrun"} {
		t.Run(tc, func(t *testing.T) {
			peer := newIPCPeer(t)
			r, result := peer.execute(t.Context(), nil, nil, nil)
			switch tc {
			case "credit before upload":
				r.Method = "upload.credit"
			case "foreign":
				r.Instance, r.Method, r.Error = "another", "error", "execute"
			case "bad error":
				r.Method, r.Error = "error", "private details"
			case "missing head":
				r.Method = "result"
			case "mixed":
				r.Method, r.Error, r.Account = "error", "network", &accountReply{}
			case "short upload", "oversized upload":
				r.Seq = 1
				open := r
				size := 1
				open.Method, open.Size, open.Redirect = "http.open", &size, "follow"
				open.Fetch = &accountFetch{Method: "POST", URL: "https://fixture.invalid/", Headers: http.Header{}}
				if tc == "oversized upload" {
					size = executionUploadLimit + 1
					r = open
				} else {
					peer.send(open)
					r.Method = "upload.end"
				}
			default:
				r.Method, r.Head = "head", &executionHead{Status: 200, Headers: http.Header{}}
				peer.send(r)
				r.Method, r.Head = "chunk", nil
				switch tc {
				case "bad base64":
					r.Data = json.RawMessage(`"?"`)
				case "large chunk":
					r.Data = json.RawMessage(`"` + strings.Repeat("AAAA", executionChunk/3+1) + `"`)
				case "credit overrun":
					r.Data = json.RawMessage(`"eA=="`)
					for range executionWindow {
						peer.send(r)
					}
				}
			}
			peer.send(r)
			awaitIPC(t, peer.p.done)
			got := awaitIPC(t, result)
			if got.resp != nil {
				_, got.err = io.Copy(io.Discard, got.resp.Body)
				_ = got.resp.Body.Close()
			}
			if !errors.Is(got.err, errProcessUnavailable) {
				t.Fatalf("protocol violation escaped: %v", got.err)
			}
		})
	}
}
