package magpie

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The loader-only path still uses the supervisor's managed fetch. The custom
// path deliberately delegates to the captured transport after changing a header.
// Sample the child through its own usage hook, never during a timed request.
const capacityPlugin = `
const send = fetch
let loads = 0, timer, lag = 0, ticks = 0
export default (_, {base}) => ({
  provider: {id:'a', async models(_, {auth}) {
    if (!auth.key) throw Error()
    return {m:{name:'Capacity'}}
  }},
  auth: {provider:'a',
    async loader(getAuth) {
      loads++
      const {key, custom} = await getAuth()
      const options = {baseURL:base, apiKey:key, headers:{'x-path':'loader'}}
      if (custom) options.fetch = (url, init) => {
        init.headers.set('x-path', 'custom')
        return send(url, init)
      }
      return options
    },
    async usage(getAuth) {
      clearInterval(timer)
      if ((await getAuth()).monitor) {
        let last = performance.now()
        lag = ticks = 0
        timer = setInterval(() => {
          const now = performance.now()
          lag = Math.max(lag, now - last - 5)
          last = now
          ticks++
        }, 5)
      }
      const {user, system} = process.cpuUsage()
      return {loads, lag, ticks, cpu:user+system, rss:process.memoryUsage().rss}
    },
  },
})`

func capacityPackage(t testing.TB, base string) (string, packageSpec) {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("Bun not installed")
	}
	dir := t.TempDir()
	for name, text := range map[string]string{"package.json": `{"version":"1"}`, "index.mjs": capacityPlugin} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return bun, packageSpec{ID: "capacity", Dir: dir, Version: "1", Providers: map[string]string{"a": "cpa-a"}, Options: map[string]any{"base": base}}
}

func capacityDiscover(t testing.TB, p *process) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), describeLimit)
	defer cancel()
	reply, err := p.account(ctx, "capacity", accountRequest{Op: "models", Provider: "a", Auth: ipcRequest(nil).Auth, Details: true}, nil, nil)
	if err != nil || reply.Fallback || !slices.Equal(reply.Models, []string{"m"}) {
		t.Fatalf("first account model discovery: %v, %v", reply.Models, err)
	}
}

func capacityStop(t testing.TB, p *process) {
	t.Helper()
	p.stop()
	if _, err := os.Stat(p.cmd.Dir); !os.IsNotExist(err) || p.cmd.ProcessState == nil {
		t.Fatalf("worker was not reaped or workspace survived shutdown: %v", err)
	}
}

// Cold includes handshake, import, factory and initial static description;
// account discovery and teardown are timed separately on every fresh worker.
func BenchmarkMagpieCapacityCold(b *testing.B) {
	bun, spec := capacityPackage(b, "")
	work := b.TempDir()
	var startup, discovery, shutdown time.Duration
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		p, _, err := launch(b.Context(), bun, work, []packageSpec{spec})
		if err != nil {
			b.Fatal(err)
		}
		startup += time.Since(start)
		func() {
			defer func() {
				start := time.Now()
				capacityStop(b, p)
				shutdown += time.Since(start)
			}()
			start := time.Now()
			capacityDiscover(b, p)
			discovery += time.Since(start)
		}()
	}
	b.ReportMetric(float64(startup)/float64(b.N), "startup-ns/op")
	b.ReportMetric(float64(discovery)/float64(b.N), "discovery-ns/op")
	b.ReportMetric(float64(shutdown)/float64(b.N), "reap-ns/op")
}

type capacityWork struct {
	body, reply  []byte
	events       int
	slow, abort  bool
	hits, active atomic.Int64
}

func capacityWorkload(name string) *capacityWork {
	w := &capacityWork{}
	size := 0
	text := "ok"
	switch name {
	case "chat128KiB":
		size = 128 << 10
	case "input3MiB":
		// Include the JSON envelope in the size: sixteen uploads plus
		// their 1 MiB callback charges exactly fit the 64 MiB budget.
		size = 3 << 20
	case "sse":
		w.events = 128
	case "tool":
		w.events = 1
		w.reply = []byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"` + strings.Repeat("x", 256<<10) + `\"}"}}]}}]}` + "\n\n")
	case "slow":
		w.events, w.slow, text = 32, true, strings.Repeat("x", 16<<10)
	case "cancel":
		w.events, w.abort = 1, true
	}
	prefix := fmt.Sprintf(`{"model":"m","stream":%t,"messages":[{"role":"user","content":"`, w.events > 0)
	const suffix = `"}]}`
	w.body = []byte(prefix + strings.Repeat("x", max(2, size-len(prefix)-len(suffix))) + suffix)
	if w.events == 0 {
		w.reply = []byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	} else if w.reply == nil {
		w.reply = []byte(`data: {"choices":[{"delta":{"content":"` + text + `"}}]}` + "\n\n")
	}
	return w
}

func (w *capacityWork) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	w.hits.Add(1)
	w.active.Add(1)
	defer w.active.Add(-1)
	if n, err := io.Copy(io.Discard, r.Body); err != nil || n != int64(len(w.body)) || r.URL.Path != "/chat/completions" || r.Method != http.MethodPost {
		out.WriteHeader(http.StatusBadRequest)
		return
	}
	if w.events == 0 {
		out.Header().Set("Content-Type", "application/json")
		_, _ = out.Write(w.reply)
		return
	}
	out.Header().Set("Content-Type", "text/event-stream")
	flush := out.(http.Flusher).Flush
	_, _ = io.WriteString(out, ": heartbeat\n\n")
	flush()
	for range w.events {
		if _, err := out.Write(w.reply); err != nil {
			return
		}
		flush()
	}
	if w.abort {
		<-r.Context().Done()
		return
	}
	_, _ = io.WriteString(out, "data: [DONE]\n\n")
}

type capacityRun struct {
	work   *capacityWork
	server *httptest.Server
	p      *process
}

func newCapacityRun(t testing.TB, name string, bun bool) *capacityRun {
	t.Helper()
	r := &capacityRun{work: capacityWorkload(name)}
	r.server = httptest.NewServer(r.work)
	t.Cleanup(r.server.Close)
	t.Cleanup(r.server.CloseClientConnections)
	if bun {
		path, spec := capacityPackage(t, r.server.URL)
		p, _, err := launch(t.Context(), path, t.TempDir(), []packageSpec{spec})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { capacityStop(t, p) })
		r.p = p
		capacityDiscover(t, p)
	}
	return r
}

// Compare transport paths at the same boundary, with identical Go HTTP and
// production result framing. No downstream router or public upstream is involved.
func (r *capacityRun) opener(mode string, account int) func(context.Context) (*http.Response, error) {
	key := "account-" + strconv.Itoa(account)
	want := "Bearer " + key
	send := executionLoopback(r.server, "follow")
	if mode == "native" || mode == "idle" {
		return func(ctx context.Context) (*http.Response, error) {
			return send(ctx, pluginapi.HTTPRequest{Method: http.MethodPost, URL: r.server.URL + "/chat/completions", Body: r.work.body,
				Headers: http.Header{"Authorization": {want}, "Content-Type": {"application/json"}, "X-Path": {"native"}}}, "follow")
		}
	}
	req := ipcRequest(r.work.body)
	req.Account, req.Stream = key, r.work.events != 0
	req.Auth = json.RawMessage(fmt.Sprintf(`{"type":"api","key":%q,"custom":%t}`, key, mode == "custom"))
	fetch := func(ctx context.Context, in pluginapi.HTTPRequest, redirect string) (*http.Response, error) {
		if in.Headers.Get("Authorization") != want || in.Headers.Get("X-Path") != mode || !bytes.Equal(in.Body, req.Body) {
			return nil, errors.New("wrong account, loader path or upload")
		}
		return send(ctx, in, redirect)
	}
	return func(ctx context.Context) (*http.Response, error) {
		return r.p.execute(ctx, "capacity", req, fetch, nil)
	}
}

type capacityBody struct {
	io.ReadCloser
	start time.Time
	first time.Duration
}

func (b *capacityBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if n > 0 && b.first == 0 {
		b.first = time.Since(b.start)
	}
	return n, err
}

type capacityLatency struct{ first, token time.Duration }

func (w *capacityWork) run(ctx context.Context, open func(context.Context) (*http.Response, error)) (capacityLatency, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	resp, err := open(ctx)
	if err != nil {
		return capacityLatency{}, err
	}
	body := &capacityBody{ReadCloser: resp.Body, start: start}
	resp.Body = body
	if w.events == 0 {
		result, err := executionResponse(ctx, "openai", resp)
		if err == nil && !bytes.Equal(result.Payload, w.reply) {
			err = errors.New("changed JSON response")
		}
		return capacityLatency{body.first, time.Since(start)}, err
	}
	result, err := executionStream(ctx, "openai", resp)
	if err != nil {
		return capacityLatency{}, err
	}
	var token time.Duration
	count := 0
	for event := range result.Chunks {
		if event.Err != nil {
			return capacityLatency{}, event.Err
		}
		if count == 0 {
			token = time.Since(start)
		}
		if !bytes.Equal(event.Payload, w.reply) {
			return capacityLatency{}, errors.New("unexpected SSE event")
		}
		count++
		if w.abort {
			cancel()
		} else if w.slow && count%4 == 1 {
			time.Sleep(time.Millisecond)
		}
	}
	if count != w.events || ctx.Err() != nil && !w.abort {
		return capacityLatency{}, fmt.Errorf("received %d/%d events: %v", count, w.events, ctx.Err())
	}
	return capacityLatency{body.first, token}, nil
}

// Check the *whole* weighted budget after the last consumer leaves: cancel
// may release the execution slot before the HTTP goroutine and socket exit.
const capacityCallbackBudget = 64 << 20

func (r *capacityRun) drain(t testing.TB, hits int64) {
	t.Helper()
	until := time.Now().Add(describeLimit)
	for {
		if r.work.active.Load() == 0 && (r.p == nil || len(r.p.streams.slots) == 0 && len(r.p.accounts) == 0 && r.p.streams.callbacks.TryAcquire(capacityCallbackBudget)) {
			if r.p != nil {
				r.p.streams.callbacks.Release(capacityCallbackBudget)
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("HTTP handler, RPC or callback budget leaked after drain")
		}
		time.Sleep(time.Millisecond)
	}
	if got := r.work.hits.Load(); got != hits {
		t.Fatalf("got %d HTTP attempts, want %d", got, hits)
	}
}

func TestMagpieCapacityRecovery(t *testing.T) {
	r := newCapacityRun(t, "cancel", true)
	ctx, cancel := context.WithTimeout(t.Context(), describeLimit)
	defer cancel()
	// Force a deterministic pre-network rejection without allocating 64 MiB.
	budget := r.p.streams.callbacks
	if !budget.TryAcquire(capacityCallbackBudget) {
		t.Fatal("initial callback capacity unavailable")
	}
	resp, err := r.opener("custom", 0)(ctx)
	budget.Release(capacityCallbackBudget)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, errAccountNetwork) {
		t.Fatalf("callback overload was not rejected: %v", err)
	}
	r.drain(t, 0)

	// Saturate all slots with real open-ended responses, keep discovery
	// serviceable, then cancel all accounts together and reuse the same child.
	for i := range executionLimit {
		resp, err := r.opener("custom", i)(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
	}
	capacityDiscover(t, r.p)
	if len(r.p.streams.slots) != executionLimit {
		t.Fatal("open streams lost their admission slots")
	}
	cancel()
	r.drain(t, executionLimit)
	for _, mode := range []string{"idle", "loader", "custom"} {
		if _, err := r.work.run(t.Context(), r.opener(mode, 0)); err != nil {
			t.Fatal(mode, err)
		}
	}
	r.drain(t, executionLimit+3)
}

type capacitySample struct {
	Loads, CPU, RSS, Ticks int64
	Lag                    float64
	frames, bytes, credit  uint64
}

func (r *capacityRun) sample(b *testing.B, start, monitor bool) capacitySample {
	b.Helper()
	var s capacitySample
	if r.p == nil {
		return s
	}
	// Snapshot after the opening probe and before the closing probe, so
	// the idle-host control must account for exactly zero IPC frames.
	wire := func() {
		s.frames = r.p.metrics.frames.Load()
		s.bytes = r.p.metrics.bytes.Load()
		s.credit = r.p.metrics.creditNanos.Load()
	}
	if !start {
		wire()
	}
	ctx, cancel := context.WithTimeout(b.Context(), describeLimit)
	defer cancel()
	auth := json.RawMessage(fmt.Sprintf(`{"type":"api","key":"fixture","monitor":%t}`, monitor))
	result, err := r.p.account(ctx, "capacity", accountRequest{Op: "usage", Provider: "a", Auth: auth}, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	if err := json.Unmarshal(result.Usage, &s); err != nil {
		b.Fatal(err)
	}
	if start {
		wire()
	}
	return s
}

func (s capacitySample) report(b *testing.B, initial capacitySample, idle bool) {
	want := int64(b.N)
	if idle {
		want = 0
		if s.frames != initial.frames || s.bytes != initial.bytes {
			b.Fatal("native request reached the idle Bun host")
		}
	}
	if s.Loads-initial.Loads != want {
		b.Fatalf("got %d loader invocations, want %d", s.Loads-initial.Loads, want)
	}
	n := float64(b.N)
	b.ReportMetric(float64(s.frames-initial.frames)/n, "ipc-frames/op")
	b.ReportMetric(float64(s.bytes-initial.bytes)/n, "ipc-B/op")
	b.ReportMetric(float64(s.credit-initial.credit)/n, "credit-ns/op")
	b.ReportMetric(float64(s.CPU-initial.CPU)/n, "bun-cpu-us/op")
	b.ReportMetric(float64(s.RSS)/(1<<20), "bun-drained-MiB")
	if s.Ticks > 0 {
		b.ReportMetric(s.Lag, "bun-max-lag-ms")
	}
}

func capacityPercentiles(b *testing.B, samples []capacityLatency, name string, value func(capacityLatency) time.Duration) {
	slices.SortFunc(samples, func(a, b capacityLatency) int { return cmp.Compare(value(a), value(b)) })
	for _, p := range []int{50, 95, 99} {
		n := (len(samples)*p + 99) / 100
		b.ReportMetric(float64(value(samples[n-1]))/1000, fmt.Sprintf("%s-p%d-us", name, p))
	}
}

// getrusage is platform-specific. Omit unavailable OS counters rather than
// treating heap size or CPU capacity as resident memory or consumed CPU.
var capacityGoCPU func() (time.Duration, error)

func capacityBench(b *testing.B, mode, name string, clients int) {
	b.StopTimer()
	r := newCapacityRun(b, name, mode != "native")
	if _, err := r.work.run(b.Context(), r.opener(mode, 0)); err != nil {
		b.Fatal("warmup:", err)
	}
	r.drain(b, 1)

	// A closed loop with at most 64 workers. Requests beyond the production
	// admission limit queue inside execute; their waiting time is included.
	// Never retry failures or count rejected attempts as throughput.
	workers := min(clients, b.N)
	samples := make([]capacityLatency, min(b.N, 65536))
	start := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(workers)
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	for worker := range workers {
		account := 0
		if name == "accounts" {
			account = worker
		}
		open := r.opener(mode, account)
		done.Go(func() {
			ready.Done()
			select {
			case <-start:
			case <-ctx.Done():
				return
			}
			for i := worker; i < b.N; i += workers {
				sample, err := r.work.run(ctx, open)
				if err != nil {
					if ctx.Err() == nil {
						b.Errorf("request %d failed: %v", i, err)
						cancel()
					}
					return
				}
				if i < len(samples) {
					samples[i] = sample
				}
			}
		})
	}
	ready.Wait()
	initial := r.sample(b, true, mode != "idle")
	var cpu time.Duration
	var cpuErr error
	if capacityGoCPU != nil {
		cpu, cpuErr = capacityGoCPU()
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.StartTimer()
	close(start)
	done.Wait()
	b.StopTimer()
	if b.Failed() {
		return
	}
	if capacityGoCPU != nil && cpuErr == nil {
		if end, err := capacityGoCPU(); err == nil {
			b.ReportMetric(float64(end-cpu)/1000/float64(b.N), "go-cpu-us/op")
		}
	}
	drain := time.Now()
	r.drain(b, int64(b.N)+1)
	b.ReportMetric(float64(time.Since(drain))/1000, "drain-us")
	if r.p != nil {
		r.sample(b, false, false).report(b, initial, mode == "idle")
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	b.ReportMetric(float64(mem.HeapAlloc)/(1<<20), "go-drained-heap-MiB")
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if out, err := exec.Command("/bin/ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output(); err == nil {
			if rss, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64); err == nil {
				b.ReportMetric(rss/1024, "go-drained-rss-MiB")
			}
		}
	}
	b.ReportMetric(float64(workers), "workers")
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
	capacityPercentiles(b, samples, "body", func(s capacityLatency) time.Duration { return s.first })
	capacityPercentiles(b, samples, "token", func(s capacityLatency) time.Duration { return s.token })
}

// One operation is one completed request (or intentional cancellation after
// the first useful event). Use -benchtime=64x or higher to exercise all widths.
func BenchmarkMagpieCapacity(b *testing.B) {
	for _, mode := range []string{"native", "idle", "loader", "custom"} {
		for _, name := range []string{"json", "chat128KiB", "input3MiB", "sse", "tool", "slow", "cancel", "accounts"} {
			for _, clients := range []int{1, 16, 64} {
				b.Run(fmt.Sprintf("%s/%s/c%d", mode, name, clients), func(b *testing.B) {
					capacityBench(b, mode, name, clients)
				})
			}
		}
	}
}
