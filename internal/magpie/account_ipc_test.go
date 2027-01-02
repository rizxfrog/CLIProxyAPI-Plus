package magpie

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Exercise the real framing and dispatch loops with a peer that can produce
// out-of-order replies and packets a well-behaved supervisor would never send.
type ipcPeer struct {
	*testing.T
	net.Conn
	in *bufio.Scanner
	p  *process
}

func newIPCPeer(t *testing.T) *ipcPeer {
	t.Helper()
	host, peer := net.Pipe()
	p := &process{done: make(chan struct{})}
	p.kill = sync.OnceFunc(func() {
		_ = host.Close()
		close(p.done)
	})
	p.startControl(host, host)
	t.Cleanup(func() { p.stop(); _ = peer.Close() })
	if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	in := bufio.NewScanner(peer)
	in.Buffer(nil, controlLimit)
	return &ipcPeer{T: t, Conn: peer, in: in, p: p}
}

func (peer *ipcPeer) send(r controlReply) {
	peer.Helper()
	r.Protocol = controlProtocol
	if err := json.NewEncoder(peer).Encode(r); err != nil {
		peer.Fatal(err)
	}
}

func (peer *ipcPeer) read(dst any) {
	peer.Helper()
	if !peer.in.Scan() || json.Unmarshal(peer.in.Bytes(), dst) != nil {
		peer.Fatalf("missing or malformed control frame: %v", peer.in.Err())
	}
}

type ipcOutcome struct {
	reply accountReply
	err   error
}

func (peer *ipcPeer) begin(ctx context.Context, op string, client pluginapi.HostHTTPClient, origins ...string) (controlRequest, <-chan ipcOutcome) {
	peer.Helper()
	result := make(chan ipcOutcome, 1)
	go func() {
		reply, err := peer.p.account(ctx, "fixture", accountRequest{Op: op, Provider: "vendor"}, client, origins)
		result <- ipcOutcome{reply: reply, err: err}
	}()
	var req controlRequest
	peer.read(&req)
	if req.Method != "account" || req.Account == nil || req.Account.Op != op {
		peer.Fatal("unexpected dispatch while starting account RPC")
	}
	return req, result
}

func awaitIPC[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("blocked IPC operation")
		var zero T
		return zero
	}
}

func TestAccountIPCNestedCancellation(t *testing.T) {
	started, stopped := make(chan string, 2), make(chan string, 2)
	payload := []byte{0, 1, 255, '\n'}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/one", "/two":
			started <- r.URL.Path
			<-r.Context().Done()
			stopped <- r.URL.Path
		case "/binary":
			b, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPost || !bytes.Equal(b, payload) || r.Header.Get("X-Fixture") != "test" {
				t.Error("callback lost request data")
			}
			w.Header().Add("X-Result", "one")
			w.Header().Add("X-Result", "two")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(payload)
		default:
			t.Error("unexpected or replayed request")
		}
	}))
	t.Cleanup(server.Close)
	h := pluginhost.New()
	t.Cleanup(h.ShutdownAll)
	peer := newIPCPeer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	slow, result := peer.begin(ctx, "continue", h.AccountHTTPClient(nil), server.URL)
	fetch := controlReply{ID: slow.ID, Instance: slow.Instance, Method: "fetch"}
	for i, path := range []string{"/one", "/two"} {
		fetch.Seq = uint64(i + 1)
		fetch.Fetch = &accountFetch{Method: "GET", URL: server.URL + path}
		peer.send(fetch)
		if awaitIPC(t, started) != path {
			t.Fatal("callback routed to another request")
		}
	}
	peer.send(controlReply{ID: slow.ID, Instance: slow.Instance, Method: "abort", Seq: 1})
	if awaitIPC(t, stopped) != "/one" {
		t.Fatal("individual abort canceled a sibling")
	}
	// Replaying a completed sequence must not trigger another upstream call.
	fetch.Seq = 1
	fetch.Fetch = &accountFetch{Method: "GET", URL: server.URL + "/replay"}
	peer.send(fetch)
	fetch.Seq = 3
	fetch.Fetch = &accountFetch{Method: "POST", URL: server.URL + "/binary", Headers: http.Header{"x-fixture": {"test"}}, Body: payload}
	peer.send(fetch)
	var got accountFetchReply
	peer.read(&got)
	if got.ID != slow.ID || got.Instance != slow.Instance || got.Seq != 3 || got.Fetch == nil ||
		got.Fetch.Status != http.StatusCreated || !bytes.Equal(got.Fetch.Body, payload) ||
		!slices.Equal(got.Fetch.Headers.Values("X-Result"), []string{"one", "two"}) {
		t.Fatal("out-of-order callback lost routing or response data")
	}

	fast, other := peer.begin(t.Context(), "models", nil)
	peer.send(controlReply{ID: fast.ID, Instance: "foreign", Method: "account", Account: &accountReply{Models: []string{"foreign"}}})
	peer.send(controlReply{ID: fast.ID, Instance: fast.Instance, Method: "account", Account: &accountReply{Models: []string{"right"}}})
	if out := awaitIPC(t, other); out.err != nil || !slices.Equal(out.reply.Models, []string{"right"}) {
		t.Fatal("pending authorization blocked or contaminated another RPC")
	}
	cancel()
	var abort controlRequest
	peer.read(&abort)
	if abort.Method != "cancel" || abort.ID != slow.ID || abort.Instance != slow.Instance || abort.Account != nil {
		t.Fatal("cancellation did not target the original operation")
	}
	if !errors.Is(awaitIPC(t, result).err, context.Canceled) || awaitIPC(t, stopped) != "/two" {
		t.Fatal("parent cancellation did not stop the remaining HTTP request")
	}
	// The supervisor can race cancellation. Neither its late response nor a
	// fetch naming the retired call can be delivered to a replacement call.
	fresh, next := peer.begin(t.Context(), "refresh", nil)
	fetch.Seq = 4
	fetch.Fetch = &accountFetch{Method: "GET", URL: server.URL + "/replay"}
	peer.send(fetch)
	peer.send(controlReply{ID: slow.ID, Instance: slow.Instance, Method: "account", Error: "session"})
	peer.send(controlReply{ID: fresh.ID, Instance: fresh.Instance, Method: "account", Error: "expired"})
	if !errors.Is(awaitIPC(t, next).err, errAccountExpired) {
		t.Fatal("late output changed the replacement call")
	}
}

func TestAccountIPCSaturatedControlAndCrash(t *testing.T) {
	peer := newIPCPeer(t)
	var pending [accountCallLimit]<-chan ipcOutcome
	for i := range pending {
		_, pending[i] = peer.begin(t.Context(), "continue", nil)
	}
	cleanup, result := peer.begin(t.Context(), "cancel", nil)
	peer.send(controlReply{ID: cleanup.ID, Instance: cleanup.Instance, Method: "account", Account: &accountReply{}})
	if err := awaitIPC(t, result).err; err != nil {
		t.Fatal(err)
	}
	described := make(chan error, 1)
	go func() {
		_, err := peer.p.describe(t.Context(), "fixture")
		described <- err
	}()
	var req controlRequest
	peer.read(&req)
	peer.send(controlReply{ID: req.ID, Instance: req.Instance, Method: "describe", Result: &descriptor{ID: req.Instance, Providers: map[string][]string{"vendor": {"model"}}}})
	if err := awaitIPC(t, described); err != nil {
		t.Fatal(err)
	}
	_ = peer.Close()
	for _, ch := range pending {
		if !errors.Is(awaitIPC(t, ch).err, errProcessUnavailable) {
			t.Fatal("EOF did not fail every pending authorization")
		}
	}
}

func TestAccountIPCFrameBoundaries(t *testing.T) {
	peer := newIPCPeer(t)
	if _, err := peer.p.account(t.Context(), "fixture", accountRequest{Op: "import", Texts: []string{strings.Repeat("x", controlLimit)}}, nil, nil); !errors.Is(err, errAccountOversized) {
		t.Fatal("oversized import was not rejected locally")
	}
	req, result := peer.begin(t.Context(), "models", nil)
	peer.send(controlReply{ID: req.ID, Instance: req.Instance, Method: "account", Error: "private exception text"})
	if !errors.Is(awaitIPC(t, result).err, errProcessUnavailable) {
		t.Fatal("an unrecognized worker error crossed the protocol boundary")
	}
	for _, tc := range []struct{ name, suffix string }{
		{"unterminated", `{"models":[]}}`},
		{"trailing object", "{\"models\":[]}}{}\n"},
		{"unknown field", "{\"models\":[],\"private\":true}}\n"},
		{"invalid UTF-8", "{\"models\":[\"\xff\"]}}\n"},
		{"oversized", `{"models":["` + strings.Repeat("x", controlLimit) + "\"]}}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newIPCPeer(t)
			req, result := peer.begin(t.Context(), "models", nil)
			line := `{"protocol":"` + controlProtocol + `","id":"` + req.ID + `","instance":"fixture","method":"account","account":` + tc.suffix
			_, _ = io.WriteString(peer, line)
			if !strings.HasSuffix(line, "\n") {
				_ = peer.Close()
			}
			if !errors.Is(awaitIPC(t, result).err, errProcessUnavailable) {
				t.Fatal("invalid frame accepted")
			}
		})
	}
}
