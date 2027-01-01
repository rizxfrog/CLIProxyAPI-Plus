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
	cmd   *exec.Cmd
	kill  func()
	done  chan struct{}
	calls chan controlCall
}

type controlRequest struct {
	Protocol string       `json:"protocol"`
	ID       string       `json:"id"`
	Method   string       `json:"method"`
	Instance string       `json:"instance"`
	Spec     *packageSpec `json:"spec,omitempty"`
}

type controlReply struct {
	Protocol string      `json:"protocol"`
	ID       string      `json:"id"`
	Method   string      `json:"method"`
	Instance string      `json:"instance"`
	Hello    *bunHello   `json:"hello,omitempty"`
	Result   *descriptor `json:"result,omitempty"`
	Error    string      `json:"error,omitempty"`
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
	request controlRequest
	line    []byte
	reply   chan controlReply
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
	p := &process{cmd: cmd, kill: sync.OnceFunc(kill), done: make(chan struct{}), calls: make(chan controlCall)}
	go func() {
		_ = cmd.Wait()
		p.kill()
		_ = stdin.Close()
		_ = stdout.Close()
		_ = os.RemoveAll(cmd.Dir)
		close(p.done)
	}()
	out := make(chan controlReply)
	go p.readReplies(stdout, out)
	go p.control(stdin, out)
	return p, nil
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
	if err := ctx.Err(); err != nil {
		return controlReply{}, err
	}
	req := controlRequest{Protocol: controlProtocol, ID: rand.Text(), Method: method, Instance: instance, Spec: spec}
	line, err := json.Marshal(req)
	if err != nil || len(line) >= controlLimit {
		return controlReply{}, errors.New("magpie: invalid or oversized control request")
	}
	call := controlCall{request: req, line: append(line, '\n'), reply: make(chan controlReply, 1)}
	select {
	case <-ctx.Done():
		return controlReply{}, ctx.Err()
	case <-p.done:
		return controlReply{}, errProcessUnavailable
	case p.calls <- call:
	}
	select {
	case <-ctx.Done():
		return controlReply{}, ctx.Err()
	case <-p.done:
		return controlReply{}, errProcessUnavailable
	case res := <-call.reply:
		if res.Error != "" {
			return controlReply{}, fmt.Errorf("magpie: %s failed", res.Error)
		}
		return res, nil
	}
}

// P1 has only local, serial control operations. A caller can abandon its
// buffered result without losing framing or canceling another instance.
func (p *process) control(stdin io.Writer, out <-chan controlReply) {
	defer p.kill()
	for {
		select {
		case <-p.done:
			return
		case <-out: // EOF or unsolicited output between calls
			return
		case call := <-p.calls:
			req := call.request
			// Startup is already bounded by launch. This watchdog also covers
			// a blocked write if a plugin has stopped reading the pipe.
			var watchdog *time.Timer
			if req.Method == "describe" {
				watchdog = time.AfterFunc(describeLimit, p.kill)
			}
			var res controlReply
			if _, err := stdin.Write(call.line); err == nil {
				res = <-out
			}
			if watchdog != nil {
				watchdog.Stop()
			}
			if !res.matches(req) {
				return
			}
			call.reply <- res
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
		var res controlReply
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if !utf8.Valid(line) || decoder.Decode(&res) != nil || decoder.Decode(new(any)) != io.EOF {
			return
		}
		select {
		case out <- res:
		case <-p.done:
			return
		}
	}
}
