package magpie

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSnapshotRejectsDirectoryJunction(t *testing.T) {
	root, work, a := snapshotFixture(t)
	// Unlike symlinks, creating a local NTFS junction needs no elevation.
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "mklink", "/J", "alias", "demo")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating junction: %v: %s", err, out)
	}
	a.Package = "alias"
	if _, err := snapshot(root, work, a); err == nil {
		t.Fatal("accepted an NTFS junction to an approved package")
	}
}
