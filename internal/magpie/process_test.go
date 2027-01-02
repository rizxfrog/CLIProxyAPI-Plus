package magpie

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func processBun(t *testing.T) string {
	t.Helper()
	if !bunPlatformSupported {
		t.Skip("unsupported Bun platform")
	}
	path, err := exec.LookPath("bun")
	if err != nil {
		if os.Getenv("MAGPIE_PACKAGES") != "" {
			t.Fatal("local package tests require Bun")
		}
		t.Skip("Bun not installed")
	}
	return path
}

func processFixture(t *testing.T, manifest, source string) packageSpec {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"package.json": manifest, "index.mjs": source} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return packageSpec{ID: "test", Dir: dir, Version: "1", Providers: map[string]string{"a": "cpa-a"}}
}

func TestProcessDiscovery(t *testing.T) {
	bun := processBun(t)
	t.Setenv("CPA_TEST_SECRET", "not-for-plugins")
	first := processFixture(t, `{"version":"1","main":"broken.mjs","exports":{"./server":{"import":"./index.mjs"}}}`, `
const captured = fetch
let n = 0
export const _internal = () => { throw Error() }
export const alpha = async ({directory, worktree, project, client}, opts) => {
  if (process.env.CPA_TEST_SECRET || worktree !== directory || project.worktree !== directory ||
      opts.model !== 'z' || Object.keys(opts).length !== 1 || n++) throw Error()
  await captured('data:text/plain,denied').then(() => { throw Error() }, () => {})
  await client.auth.set({body:{}}).then(() => { throw Error() }, () => {})
  await client.app.log({body:{message:'private'}})
  await client.tui.showToast({body:{message:'private'}})
  console.log('private')
  const {data} = await client.config.get()
  data.provider.other = {}
  return {auth:{provider:'a'}, config(c) {
    if (Object.keys(c.provider).length) throw Error()
    c.provider.a = { get models() { return {[opts.model]:{}, ['m' + n++]:{}} } }
  }}
}
export {alpha as alias}
export const beta = {server:async () => ({auth:{provider:'b'}, config(c) {
  if (!c.provider.a) throw Error()
  c.provider.b = {models:{}}
}})}
`)
	if err := os.WriteFile(filepath.Join(first.Dir, "broken.mjs"), []byte(`throw Error()`), 0600); err != nil {
		t.Fatal(err)
	}
	first.Providers["b"] = "cpa-b"
	first.Options = map[string]any{"model": "z"}
	second := processFixture(t, `{"version":"1"}`, `
export const extra = () => { throw Error() }
export default { id:'only', async server(input, opts) {
  if (Object.keys(opts).length) throw Error()
  return {auth:{provider:'a'}, config(c) {
    if (Object.keys(c.provider).length) throw Error()
    c.provider.a = {models:{other:{}}}
  }}
}}
`)
	second.ID = "other"
	work := t.TempDir()
	p, got, err := launch(t.Context(), bun, work, []packageSpec{first, second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.stop)
	if len(got) != 2 || !slices.Equal(got[0].Providers["a"], []string{"m1", "z"}) ||
		got[0].Providers["b"] == nil || len(got[0].Providers["b"]) != 0 || !slices.Equal(got[1].Providers["a"], []string{"other"}) {
		t.Fatalf("unexpected discovery: %+v", got)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.describe(canceled, first.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled describe: %v", err)
	}
	if _, err := p.describe(t.Context(), "missing"); err == nil {
		t.Fatal("queried a different instance")
	}
	res, err := p.describe(t.Context(), first.ID)
	if err != nil || !slices.Equal(res.Providers["a"], []string{"m2", "z"}) {
		t.Fatalf("expected a live read without reinitialization: %+v, %v", res, err)
	}
	p.stop()
	if _, err := p.describe(t.Context(), first.ID); !errors.Is(err, errProcessUnavailable) {
		t.Fatalf("retired worker accepted a call: %v", err)
	}
	if _, err := os.Stat(p.cmd.Dir); !os.IsNotExist(err) {
		t.Fatalf("retained retired worker home: %v", err)
	}
	restarted, loaded, err := launch(t.Context(), bun, work, []packageSpec{first})
	if err != nil {
		t.Fatal(err)
	}
	restarted.stop()
	if !slices.Equal(loaded[0].Providers["a"], []string{"m1", "z"}) {
		t.Fatalf("old module state survived restart: %+v", loaded)
	}
}

func TestProcessRejectsInvalidPackage(t *testing.T) {
	bun := processBun(t)
	for _, tc := range []struct{ name, source, stage string }{
		{"escape", `import '../outside.mjs'`, "dependencies"},
		{"unapproved", `import 'node:child_process'`, "dependencies"},
		{"no install", `import 'nonexistent-cpa-package'`, "dependencies"},
		{"no retry", `throw Error('sensitive')`, "import"},
		{"foreign config", `export default async () => ({config(c){c.provider.foreign = {}}})`, "describe"},
		{"config error", `export default async () => ({config(){throw Error('sensitive')}})`, "config"},
		{"ambiguous", `export const A = () => ({auth:{provider:'a'}}), B = () => ({auth:{provider:'a'}})`, "describe"},
		{"oversized response", `export default () => ({config(c){c.provider.a = {models:{['x'.repeat(1<<20)]:{}}}}})`, "oversized"},
		{"invalid output", `process.stdout.write('sensitive\n'); export default () => ({auth:{provider:'a'}})`, "runtime_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := processFixture(t, `{"version":"1","main":"./fallback.mjs","exports":{"./server":"./index.mjs"}}`, tc.source)
			if err := os.WriteFile(filepath.Join(spec.Dir, "fallback.mjs"), []byte(`export default () => ({auth:{provider:'a'}})`), 0600); err != nil {
				t.Fatal(err)
			}
			p, _, err := launch(t.Context(), bun, t.TempDir(), []packageSpec{spec})
			if p != nil {
				p.stop()
			}
			if err == nil || !strings.Contains(err.Error(), tc.stage) || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("expected redacted %s failure, got %v", tc.stage, err)
			}
		})
	}
}

func TestProcessStopsDescendants(t *testing.T) {
	bun := processBun(t)
	for _, mode := range []string{"shutdown", "crash"} {
		t.Run(mode, func(t *testing.T) {
			// Hold the output pipe in a grandchild. Killing only the supervisor
			// would let the grandchild emit a second line instead of closing it.
			cmd := exec.Command(bun, "--no-install", "--no-env-file", "-e", `
await Bun.stdin.text()
const code = 'console.log("ready"); setTimeout(() => console.log("orphan"), 5000)'
const child = Bun.spawn([process.execPath, '--no-install', '--no-env-file', '-e', code], {stdout:'inherit'})
await child.exited
`)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + cmd.Dir, "TMPDIR=" + cmd.Dir, "BUN_INSTALL_AUTO=disable"}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			// Own the read end: Cmd.Wait closes a StdoutPipe even if a descendant
			// survived the worker, which would invalidate the crash check.
			stdout, output, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
			cmd.Stdout = output
			kill, err := startGroup(cmd)
			_ = output.Close()
			if err != nil {
				t.Fatal(err)
			}
			stop := sync.OnceFunc(kill)
			defer func() {
				stop()
				if cmd.ProcessState == nil {
					_ = cmd.Wait()
				}
			}()
			if err := stdin.Close(); err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(stdout)
			if !scanner.Scan() || scanner.Text() != "ready" {
				t.Fatalf("child failed to start: %v", scanner.Err())
			}
			if mode == "crash" {
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Wait(); err == nil {
					t.Fatal("worker exited successfully despite crash")
				}
			}
			stop()
			if scanner.Scan() || scanner.Err() != nil {
				t.Fatalf("descendant outlived group: %q, %v", scanner.Text(), scanner.Err())
			}
		})
	}
}

func TestProcessRejectsChangedSupervisor(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "supervisor.mjs")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", len(supervisorScript))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installSupervisor(path); err == nil {
		t.Fatal("reused a modified supervisor of the same length")
	}
}

func TestProcessOriginalPackages(t *testing.T) {
	root := packagePath(t, "")
	specs := []packageSpec{
		{ID: "zen-free", Version: "0.1.42", Providers: map[string]string{"opencode-zen-free": "zen"}},
		{ID: "loomy", Version: "0.1.27", Providers: map[string]string{"loomy": "loomy"}},
		{ID: "deveco", Version: "0.1.11", Providers: map[string]string{"deveco": "deveco"}},
		{ID: "minimax", Version: "0.2.30", Providers: map[string]string{"minimax-code": "cn", "minimax-code-global": "global"}},
	}
	for i := range specs {
		specs[i].Dir = filepath.Join(root, specs[i].ID)
	}
	p, loaded, err := launch(t.Context(), processBun(t), t.TempDir(), specs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.stop)
	for i, spec := range specs {
		d, err := p.describe(t.Context(), spec.ID)
		if err != nil || d.ID != spec.ID || len(d.Providers) != len(spec.Providers) {
			t.Fatalf("%s: unexpected descriptor: %+v, %v", spec.ID, d, err)
		}
		for id := range spec.Providers {
			models, ok := d.Providers[id]
			if !ok || !slices.IsSorted(models) || !slices.Equal(models, loaded[i].Providers[id]) {
				t.Fatalf("%s: missing or unstable static catalog", id)
			}
			if (spec.ID == "deveco") != (len(models) == 0) {
				t.Fatalf("%s: unexpected static model count %d", id, len(models))
			}
			t.Logf("%s@%s: %s (%d static models)", spec.ID, spec.Version, id, len(models))
		}
	}
}
