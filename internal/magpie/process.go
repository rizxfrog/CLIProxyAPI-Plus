package magpie

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed supervisor.mjs
var supervisorScript []byte

const (
	controlProtocol = "cpa-bun/1"
	controlLimit    = 1 << 20 // including the terminating newline
	startupLimit    = 15 * time.Second
	describeLimit   = 5 * time.Second
)

var errProcessUnavailable = errors.New("magpie: runtime_unavailable")

type process struct {
	version string
	metrics processMetrics
	cmd     *exec.Cmd
	kill    func()
	done    chan struct{}
	calls   chan *controlCall
	cancels chan string

	// Reserve admission for local control and session cleanup even when
	// every account slot is occupied by an interactive authorization.
	local    chan struct{}
	accounts chan struct{}
	cleanup  chan struct{}
	streams  executionIPC
}

type controlRequest struct {
	Protocol string          `json:"protocol"`
	ID       string          `json:"id"`
	Method   string          `json:"method"`
	Instance string          `json:"instance"`
	Spec     *packageSpec    `json:"spec,omitempty"`
	Account  *accountRequest `json:"account,omitempty"`
}

type controlReply struct {
	Protocol string          `json:"protocol"`
	ID       string          `json:"id"`
	Method   string          `json:"method"`
	Instance string          `json:"instance"`
	Hello    *bunHello       `json:"hello,omitempty"`
	Result   *descriptor     `json:"result,omitempty"`
	Account  *accountReply   `json:"account,omitempty"`
	Error    string          `json:"error,omitempty"`
	Seq      uint64          `json:"seq,omitempty"`
	Fetch    *accountFetch   `json:"fetch,omitempty"`
	Size     *int            `json:"size,omitempty"`
	Redirect string          `json:"redirect,omitempty"`
	Head     *executionHead  `json:"head,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Auth     json.RawMessage `json:"auth,omitempty"`
}

type bunHello struct {
	Bun    string `json:"bun"`
	SHA256 string `json:"sha256"`
	Limit  int    `json:"limit"`
	Static bool   `json:"static"`
}

func (r controlReply) matches(req controlRequest) bool {
	if r.Protocol != controlProtocol || r.ID != req.ID || r.Method != req.Method || r.Instance != req.Instance {
		return false
	}
	if r.Seq != 0 || r.Fetch != nil {
		return false
	}
	if req.Method == "account" {
		if r.Hello != nil || r.Result != nil {
			return false
		}
		if r.Error != "" {
			return r.Account == nil && accountRPCError(r.Error) != nil
		}
		return r.Account != nil
	}
	if r.Account != nil {
		return false
	}
	switch r.Error {
	case "entry", "dependencies", "import", "factory", "config", "describe", "oversized":
		return req.Method != "hello" && r.Hello == nil && r.Result == nil
	case "":
		if req.Method == "hello" {
			return r.Hello != nil && r.Result == nil
		}
		return r.Hello == nil && r.Result != nil && r.Result.ID == req.Instance && r.Result.Providers != nil
	default:
		return false
	}
}

type controlCall struct {
	request   controlRequest
	line      []byte
	reply     chan controlReply
	slots     chan struct{}
	ctx       context.Context
	client    pluginapi.HostHTTPClient
	origins   []string
	execution *executionCall

	// Owned by control, never by the HTTP callbacks.
	watchdog *time.Timer
	lastSeq  uint64
	fetches  map[uint64]context.CancelFunc
}

func (c *controlCall) finish() {
	if x := c.execution; x != nil && x.terminal == nil {
		x.complete(errProcessUnavailable)
	}
	if c.watchdog != nil {
		c.watchdog.Stop()
	}
	for _, cancel := range c.fetches {
		cancel()
	}
	<-c.slots
}

// A group can restart in the same work directory. Never overwrite an existing
// file or follow a link left by the previous worker.
func installSupervisor(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
	if errors.Is(err, os.ErrExist) {
		info, errStat := os.Lstat(path)
		if errStat != nil || !info.Mode().IsRegular() || info.Size() != int64(len(supervisorScript)) {
			return errors.New("invalid supervisor file")
		}
		data, errRead := os.ReadFile(path)
		if errRead != nil || !bytes.Equal(data, supervisorScript) {
			return errors.New("supervisor integrity check failed")
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(supervisorScript)
	return errors.Join(err, f.Close())
}

func launch(ctx context.Context, executable, work string, specs []packageSpec) (*process, []descriptor, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !filepath.IsAbs(executable) || !filepath.IsAbs(work) || len(specs) == 0 {
		return nil, nil, errors.New("magpie: invalid launch parameters")
	}
	ctx, cancel := context.WithTimeout(ctx, startupLimit)
	defer cancel()
	script := filepath.Join(work, "supervisor.mjs")
	if err := installSupervisor(script); err != nil {
		return nil, nil, fmt.Errorf("magpie: installing supervisor: %w", err)
	}
	// Never reuse a previous worker's HOME, cwd or Bun configuration.
	dir, err := os.MkdirTemp(work, "run-")
	if err != nil {
		return nil, nil, fmt.Errorf("magpie: creating worker directory: %w", err)
	}
	cmd := exec.Command(executable, "--no-install", "--no-env-file", "--no-macros", "--no-addons", script)
	cmd.Dir = dir
	cmd.Env = []string{
		"HOME=" + dir, "USERPROFILE=" + dir, "XDG_CONFIG_HOME=" + dir,
		"TMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir,
		"BUN_INSTALL_AUTO=disable", "BUN_RUNTIME_TRANSPILER_CACHE_PATH=0", "DO_NOT_TRACK=1",
	}
	// Leave stderr disconnected. Plugin exceptions and diagnostic output may
	// contain credentials; the control pipe only carries typed results.
	p, err := startProcess(cmd)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, fmt.Errorf("magpie: starting Bun: %w", err)
	}
	ready := false
	defer func() {
		if !ready {
			p.stop()
		}
	}()
	hello, err := p.call(ctx, "hello", "", nil)
	if err != nil {
		return nil, nil, err
	}
	h := hello.Hello
	if !compatibleBun(h.Bun) || !h.Static || h.Limit != controlLimit || h.SHA256 != fmt.Sprintf("%x", sha256.Sum256(supervisorScript)) {
		return nil, nil, errors.New("magpie: incompatible Bun version or supervisor handshake")
	}
	p.version = h.Bun
	loaded := make([]descriptor, 0, len(specs))
	for i := range specs {
		res, errLoad := p.call(ctx, "load", specs[i].ID, &specs[i])
		if errLoad != nil {
			return nil, nil, fmt.Errorf("magpie: loading %s: %w", specs[i].ID, errLoad)
		}
		loaded = append(loaded, *res.Result)
	}
	ready = true
	return p, loaded, nil
}

// Require a stable 1.x release with the runtime plugin and CLI controls used here.
func compatibleBun(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 || parts[0] != "1" {
		return false
	}
	minor, errMinor := strconv.ParseUint(parts[1], 10, 32)
	_, errPatch := strconv.ParseUint(parts[2], 10, 32)
	return errMinor == nil && errPatch == nil && minor >= 4
}

func startProcess(cmd *exec.Cmd) (*process, error) {
	// Own both pipes separately from Cmd.Wait: an inherited descriptor must
	// neither delay reaping a crashed worker nor keep its group alive.
	input, stdin, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer closeSource(input)
	stdout, output, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	defer closeSource(output)
	cmd.Stdin, cmd.Stdout = input, output
	kill, err := startGroup(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	p := &process{cmd: cmd, kill: sync.OnceFunc(kill), done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		p.kill()
		_ = stdin.Close()
		_ = stdout.Close()
		_ = os.RemoveAll(cmd.Dir)
		close(p.done)
	}()
	p.startControl(stdin, stdout)
	return p, nil
}

func (p *process) startControl(stdin io.Writer, stdout io.Reader) {
	p.calls = make(chan *controlCall)
	p.cancels = make(chan string, accountCallLimit+1+executionLimit)
	p.streams = newExecutionIPC()
	p.local = make(chan struct{}, 1)
	p.accounts = make(chan struct{}, accountCallLimit)
	p.cleanup = make(chan struct{}, 1)
	out := make(chan controlReply)
	go p.readReplies(stdout, out)
	go p.control(stdin, out)
}

func (p *process) stop() {
	p.kill()
	<-p.done
}

func (p *process) describe(ctx context.Context, id string) (descriptor, error) {
	res, err := p.call(ctx, "describe", id, nil)
	if err != nil {
		return descriptor{}, err
	}
	return *res.Result, nil
}

func (p *process) call(ctx context.Context, method, instance string, spec *packageSpec) (controlReply, error) {
	return p.invoke(ctx, controlRequest{Method: method, Instance: instance, Spec: spec}, nil, nil)
}

func (p *process) invoke(ctx context.Context, req controlRequest, client pluginapi.HostHTTPClient, origins []string) (controlReply, error) {
	if err := ctx.Err(); err != nil {
		return controlReply{}, err
	}
	slots := p.local
	if req.Account != nil {
		slots = p.accounts
		if req.Account.Op == "cancel" {
			slots = p.cleanup
		}
	}
	// Bound allocations before serializing potentially large imports.
	select {
	case <-ctx.Done():
		return controlReply{}, ctx.Err()
	case <-p.done:
		return controlReply{}, errProcessUnavailable
	case slots <- struct{}{}:
	}
	req.Protocol, req.ID = controlProtocol, rand.Text()
	line, err := json.Marshal(req)
	if err != nil || len(line) >= controlLimit {
		<-slots
		if req.Account != nil {
			if err != nil {
				return controlReply{}, errAccountInvalidInput
			}
			return controlReply{}, errAccountOversized
		}
		return controlReply{}, errors.New("magpie: invalid or oversized control request")
	}
	// Do not retain credentials or package options for the lifetime of a call.
	req.Account, req.Spec = nil, nil
	call := &controlCall{
		request: req, line: append(line, '\n'), reply: make(chan controlReply, 1),
		ctx: ctx, slots: slots, client: client, origins: origins,
	}
	select {
	case <-ctx.Done():
		<-slots
		return controlReply{}, ctx.Err()
	case <-p.done:
		<-slots
		return controlReply{}, errProcessUnavailable
	case p.calls <- call: // control now owns the slot
	}
	select {
	case <-ctx.Done():
		if req.Method == "account" {
			select {
			case p.cancels <- req.ID:
			case <-call.reply:
			case <-p.done:
			}
		}
		return controlReply{}, ctx.Err()
	case <-p.done:
		return controlReply{}, errProcessUnavailable
	case res := <-call.reply:
		if req.Method == "account" && ctx.Err() != nil {
			return controlReply{}, ctx.Err()
		}
		if res.Error != "" {
			if req.Method == "account" {
				return controlReply{}, accountRPCError(res.Error)
			}
			return controlReply{}, fmt.Errorf("magpie: %s failed", res.Error)
		}
		return res, nil
	}
}

// Only this loop owns the pending table. Neither a long-running hook nor its
// HTTP calls hold up dispatch of another account's result or cancellation.
func (p *process) control(stdin io.Writer, out <-chan controlReply) {
	defer p.kill()
	pending := make(map[string]*controlCall)
	defer func() {
		for _, call := range pending {
			call.finish()
		}
	}()
	writes := make(chan []byte)
	go p.writeFrames(stdin, writes)
	fetched := make(chan accountFetchResult)
	activeFetches := 0
	// Keep one ordered FIFO (cancel must never pass execute). Backpressure
	// stream producers, not the dispatcher. Reserve space for every control
	// call, callback and cancellation even while the pipe is full.
	var queue [executionLimit + 2*(accountCallLimit+2+executionLimit) + accountFetchLimit][]byte
	first, queued := 0, 0
	for {
		var writer chan []byte
		if queued != 0 {
			writer = writes
		}
		var streams <-chan executionWrite
		if queued < executionLimit {
			streams = p.streams.writes
		}
		var line []byte
		select {
		case <-p.done:
			return
		case writer <- queue[first]:
			queue[first] = nil
			first = (first + 1) % len(queue)
			queued--
			continue
		case event := <-streams:
			call := pending[event.id]
			if call == nil || call.ctx.Err() != nil || !call.execution.outbound(event) {
				continue
			}
			line = event.line
		case call := <-p.calls:
			if call.ctx.Err() != nil {
				call.finish()
				continue
			}
			if call.request.Method == "describe" {
				call.watchdog = time.AfterFunc(describeLimit, p.kill)
			}
			pending[call.request.ID] = call
			line, call.line = call.line, nil
		case id := <-p.cancels:
			call := pending[id]
			if call == nil {
				continue
			}
			delete(pending, id)
			completed := call.execution != nil && call.execution.terminal != nil
			call.finish()
			if completed {
				continue
			}
			p.metrics.canceled.Add(1)
			req := call.request
			req.Method = "cancel"
			line, _ = json.Marshal(req)
			line = append(line, '\n')
		case res, ok := <-out:
			if !ok {
				return
			}
			if res.Protocol != controlProtocol {
				p.metrics.rejected.Add(1)
				return
			}
			call := pending[res.ID]
			if call != nil && call.execution != nil {
				if call.ctx.Err() != nil {
					continue
				}
				line, ok = call.execution.inbound(res)
				if !ok {
					p.metrics.rejected.Add(1)
					return
				}
				if line == nil {
					continue
				}
				break
			}
			if call == nil && res.executionMethod() {
				// In-flight chunks and callbacks can race a parent's cancel.
				if res.Method == "auth.set" {
					p.metrics.rejectedWrites.Add(1)
				}
				if res.ID == "" || res.Instance == "" || !res.validExecutionFrame() {
					p.metrics.rejected.Add(1)
					return
				}
				continue
			}
			if res.Size != nil || res.Redirect != "" || res.Head != nil || res.Data != nil || res.Auth != nil {
				p.metrics.rejected.Add(1)
				return
			}
			switch res.Method {
			case "account", "fetch", "abort":
				// A canceled call may have already queued output. Never grant
				// callbacks by instance alone or deliver a late result elsewhere.
				if call == nil || call.request.Method != "account" || call.request.Instance != res.Instance {
					continue
				}
			}
			if res.Method == "fetch" || res.Method == "abort" {
				if !res.validCallback() {
					p.metrics.rejected.Add(1)
					return
				}
				if res.Method == "abort" {
					call.endFetch(res.Seq)
					continue
				}
				if res.Seq <= call.lastSeq || call.ctx.Err() != nil {
					continue
				}
				call.lastSeq = res.Seq
				if activeFetches == accountFetchLimit || call.client == nil || len(call.origins) == 0 {
					p.metrics.denied.Add(1)
					line = fetchError(res, "network")
					break
				}
				activeFetches++
				p.metrics.callbacks.Add(1)
				call.beginFetch(res, fetched, p.done)
				continue
			}
			if call == nil || !res.matches(call.request) {
				p.metrics.rejected.Add(1)
				return
			}
			delete(pending, res.ID)
			call.finish()
			call.reply <- res
			continue
		case result := <-fetched:
			// Count callbacks until they have actually returned, even if
			// their parent ended or the plugin aborted just this fetch.
			activeFetches--
			p.metrics.callbacks.Add(-1)
			call := pending[result.id]
			if call == nil || !call.endFetch(result.seq) || call.ctx.Err() != nil {
				continue
			}
			line = result.line
		}
		if queued == len(queue) {
			return
		}
		queue[(first+queued)%len(queue)] = line
		queued++
		if uint64(queued) > p.metrics.queuePeak.Load() {
			p.metrics.queuePeak.Store(uint64(queued))
		}
	}
}

// Watch only the local pipe write. No deadline runs while waiting on an
// account operation or an upstream connection.
func (p *process) writeFrames(stdin io.Writer, writes <-chan []byte) {
	defer p.kill()
	for {
		select {
		case <-p.done:
			return
		case line := <-writes:
			watchdog := time.AfterFunc(startupLimit, p.kill)
			n, err := stdin.Write(line)
			watchdog.Stop()
			p.metrics.bytes.Add(uint64(n))
			p.metrics.frames.Add(1)
			if err != nil || n != len(line) {
				return
			}
		}
	}
}

func (p *process) readReplies(stdout io.Reader, out chan<- controlReply) {
	defer close(out)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(nil, controlLimit)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		// An unterminated line at EOF is never a complete response.
		return 0, nil, nil
	})
	for scanner.Scan() {
		line := scanner.Bytes()
		p.metrics.frames.Add(1)
		p.metrics.bytes.Add(uint64(len(line) + 1))
		var res controlReply
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if !utf8.Valid(line) || decoder.Decode(&res) != nil || decoder.Decode(new(any)) != io.EOF {
			p.metrics.rejected.Add(1)
			return
		}
		select {
		case out <- res:
		case <-p.done:
			return
		}
	}
	if scanner.Err() != nil {
		p.metrics.rejected.Add(1)
	}
}
