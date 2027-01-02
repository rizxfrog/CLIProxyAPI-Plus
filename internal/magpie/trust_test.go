package magpie

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadPolicy(t *testing.T) {
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "policy.yaml")
	digest := strings.Repeat("ab", 32)
	valid := fmt.Sprintf(`executable: %q
package-root: %q
instances:
  js-demo:
    package: demo
    version: "1.2.3"
    sha256: %s
    trust-group: reviewed
    providers: {demo: magpie-demo}
    options: {region: eu}
`, exe, root, digest)
	load := func(data string) (*policy, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return loadPolicy(path)
	}
	p, err := load(valid)
	if err != nil {
		t.Fatal(err)
	}
	a := p.Instances["js-demo"]
	if p.PackageRoot != root || a.Providers["demo"] != "magpie-demo" || a.SHA256 != digest || a.Options["region"] != "eu" {
		t.Fatal("deployment approval lost its provider or artifact binding")
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(root, "bun")
		if err := os.Symlink(exe, link); err != nil {
			t.Fatal(err)
		}
		linked, err := load(strings.Replace(valid, exe, link, 1))
		if err != nil || linked.requestedExecutable != link || linked.Executable != p.Executable {
			t.Fatalf("did not bind approved executable link to its target: %v", err)
		}
	}
	if _, err := loadPolicy("policy.yaml"); err == nil {
		t.Fatal("accepted relative policy path")
	}
	for _, tc := range []struct{ from, to string }{
		{fmt.Sprintf("%q", exe), "bun"},
		{fmt.Sprintf("%q", exe), fmt.Sprintf("%q", root)},
		{fmt.Sprintf("%q", root), "../packages"},
		{"js-demo:", "../demo:"},
		{"package: demo", "package: ../demo"},
		{"1.2.3", "latest"},
		{digest, strings.ToUpper(digest)},
		{digest, digest[:63]},
		{"reviewed", "../shared"},
		{"demo: magpie-demo", "bad/id: demo"},
		{"magpie-demo", "bad/id"},
		{"magpie-demo", "same, other: same"},
		{"{demo: magpie-demo}", "{}"},
		{"package: demo", "package: demo\n    package: other"},
		{"package: demo", "package: demo\n    preload: arbitrary"},
		{"instances:", "---\ninstances:"},
	} {
		if _, err := load(strings.Replace(valid, tc.from, tc.to, 1)); err == nil {
			t.Errorf("accepted policy with %q replaced by %q", tc.from, tc.to)
		}
	}
	if _, err := load(valid + "---\n{}\n"); err == nil {
		t.Fatal("accepted trailing YAML document")
	}
}

func snapshotFixture(t *testing.T) (string, string, approval) {
	t.Helper()
	root, work := t.TempDir(), t.TempDir()
	t.Cleanup(func() {
		if err := removeWork(work); err != nil {
			t.Error(err)
		}
	})
	dir := filepath.Join(root, "demo")
	if err := os.MkdirAll(filepath.Join(dir, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"package.json": `{"version":"1.2.3"}`,
		"lib/a.mjs":    "export default 1",
		"lib.mjs":      "export default 2",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root, work, approval{Package: "demo", Version: "1.2.3", SHA256: packageDigest(t, dir)}
}

func TestSnapshotPinsApprovedBytes(t *testing.T) {
	root, work, a := snapshotFixture(t)
	dir, err := snapshot(root, work, a)
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(work, a.SHA256) || packageDigest(t, dir) != a.SHA256 {
		t.Fatal("copy does not match pinned package")
	}
	file := filepath.Join(dir, "lib", "a.mjs")
	for _, path := range []string{dir, filepath.Dir(file), file} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0277 != 0 {
			t.Errorf("snapshot not private and read-only: %s %v", path, info.Mode())
		}
	}
	if err := os.WriteFile(filepath.Join(root, a.Package, "lib", "a.mjs"), []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if again, err := snapshot(root, work, a); err != nil || again != dir || packageDigest(t, again) != a.SHA256 {
		t.Fatalf("approved snapshot was not reused independently of the source: %v", err)
	}
	a.Version = "2.0.0"
	if _, err := snapshot(root, work, a); err == nil {
		t.Fatal("reused snapshot with a different approved version")
	}
	if err := removeWork(work); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatal("read-only snapshot not reclaimed")
	}
}

func TestSnapshotRejectsModifiedCopy(t *testing.T) {
	root, work, a := snapshotFixture(t)
	dir, err := snapshot(root, work, a)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lib.mjs")
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot(root, work, a); err == nil {
		t.Fatal("reused modified copy under approved digest")
	}
}

func TestSnapshotRejectsHardLinks(t *testing.T) {
	root, work, a := snapshotFixture(t)
	if err := os.Link(filepath.Join(root, a.Package, "lib.mjs"), filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot(root, work, a); err == nil {
		t.Fatal("accepted a hard link with approved bytes outside the package")
	}
}

func TestSnapshotRejectsUnsafePackages(t *testing.T) {
	root, work, a := snapshotFixture(t)
	for _, change := range []func(*approval){
		func(a *approval) { a.Package = "../" + filepath.Base(root) + "/demo" },
		func(a *approval) { a.SHA256 = "../outside" },
		func(a *approval) { a.SHA256 = strings.Repeat("0", 64) },
		func(a *approval) { a.Version = "1.2.4" },
	} {
		bad := a
		change(&bad)
		if _, err := snapshot(root, work, bad); err == nil {
			t.Errorf("accepted invalid artifact: %+v", bad)
		}
	}
	if entries, err := os.ReadDir(work); err != nil || len(entries) != 0 {
		t.Fatalf("failed snapshots leaked private files: %v %v", entries, err)
	}
	if runtime.GOOS == "windows" {
		return // Symlink creation requires additional privileges.
	}
	if err := os.Symlink("demo", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	alias := a
	alias.Package = "alias"
	if _, err := snapshot(root, work, alias); err == nil {
		t.Fatal("accepted symlink package directory")
	}
	module := filepath.Join(root, a.Package, "lib.mjs")
	if err := os.Rename(module, filepath.Join(root, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../original", module); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot(root, work, a); err == nil {
		t.Fatal("accepted symlink with approved bytes outside the package")
	}
}
