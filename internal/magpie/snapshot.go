package magpie

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	maxPackageEntries = 4096
	maxPackageDepth   = 32
	maxPackageBytes   = 64 << 20
	maxManifestBytes  = 1 << 20
)

func closeSource(f io.Closer) {
	if err := f.Close(); err != nil {
		log.WithError(err).Warn("magpie: closing local source")
	}
}

func sameSource(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func unchanged(path string, before os.FileInfo) bool {
	after, err := os.Lstat(path)
	return err == nil && sameSource(before, after)
}

// The bridge owns work exclusively until every package in the group is ready.
// Never publish a partial copy, even when a later instance shares its digest.
func snapshot(root, work string, a approval) (string, error) {
	if !a.validArtifact() || !cleanAbsolute(root) || !cleanAbsolute(work) {
		return "", errors.New("invalid package snapshot parameters")
	}
	private, err := os.Lstat(work)
	if err != nil || !private.IsDir() {
		return "", errors.New("invalid snapshot workspace")
	}
	dest := filepath.Join(work, a.SHA256)
	if _, err := os.Lstat(dest); err == nil {
		// Recheck the approved version and digest without copying a second time.
		if err := verifyPackage(work, a.SHA256, "", a); err != nil {
			return "", err
		}
		return dest, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	stage, err := os.MkdirTemp(work, ".package-")
	if err != nil {
		return "", err
	}
	if err = verifyPackage(root, a.Package, stage, a); err == nil {
		err = os.Rename(stage, dest)
	}
	if err != nil {
		return "", errors.Join(err, removeWork(stage))
	}
	return dest, nil
}

type packageScan struct {
	src      *os.Root
	dest     string // empty when verifying an existing read-only snapshot
	digest   hash.Hash
	manifest bytes.Buffer
	entries  int
	bytes    int64
	buf      []byte
}

func verifyPackage(root, name, dest string, a approval) error {
	scan := packageScan{}
	if err := scan.tree(root, name, dest); err != nil {
		return err
	}
	if fmt.Sprintf("%x", scan.digest.Sum(nil)) != a.SHA256 {
		return errors.New("package SHA-256 mismatch")
	}
	var manifest map[string]json.RawMessage
	var version string
	if json.Unmarshal(scan.manifest.Bytes(), &manifest) != nil || json.Unmarshal(manifest["version"], &version) != nil || version != a.Version {
		return errors.New("invalid package.json or unapproved version")
	}
	return nil
}

// Copy and hash the same opened files, even when a preview does not yet have a pin.
func (scan *packageScan) tree(root, name, dest string) error {
	info, err := os.Lstat(root)
	if err != nil || info.Mode().Type() != os.ModeDir {
		return errors.New("invalid package root")
	}
	src, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer closeSource(src)
	opened, err := src.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("package root changed during open")
	}
	*scan = packageScan{src: src, dest: dest, digest: sha256.New(), buf: make([]byte, 32<<10)}
	if err := scan.visit(name, ".", 0); err != nil {
		return err
	}
	current, err := os.Lstat(root)
	if err != nil || !os.SameFile(info, current) {
		return errors.New("package root replaced")
	}
	return nil
}

func (s *packageScan) visit(name, rel string, depth int) error {
	before, err := s.src.Lstat(name)
	if err != nil {
		return err
	}
	if before.Mode().Type() != os.ModeDir && (depth == 0 || !before.Mode().IsRegular()) {
		return errors.New("invalid package entry type")
	}
	if s.dest == "" && before.Mode().Perm()&0222 != 0 && (runtime.GOOS != "windows" || !before.IsDir()) {
		return errors.New("writable package snapshot")
	}
	f, err := s.src.OpenFile(name, sourceFlags, 0)
	if err != nil {
		return err
	}
	defer closeSource(f)
	opened, err := f.Stat()
	if err != nil || !sameSource(before, opened) {
		return errors.New("package entry changed during open")
	}
	if !validPackageEntry(f, opened) {
		return errors.New("invalid package link or reparse point")
	}
	if opened.IsDir() {
		err = s.directory(f, name, rel, depth)
	} else {
		err = s.file(f, rel, opened.Size())
	}
	if err != nil {
		return err
	}
	after, err := s.src.Lstat(name)
	if err != nil || !sameSource(before, after) {
		return errors.New("package entry changed during snapshot")
	}
	return nil
}

func (s *packageScan) directory(f *os.File, name, rel string, depth int) error {
	// Match fs.WalkDir's per-directory order, but cap enumeration before sorting.
	var names []string
	for {
		batch, err := f.Readdirnames(min(128, maxPackageEntries-s.entries+1))
		s.entries += len(batch)
		if s.entries > maxPackageEntries || depth > maxPackageDepth {
			return errors.New("package tree exceeds limits")
		}
		if names == nil {
			names = batch
		} else {
			names = append(names, batch...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if s.dest != "" && depth > 0 {
		if err := os.Mkdir(filepath.Join(s.dest, rel), 0700); err != nil {
			return err
		}
	}
	slices.Sort(names)
	for _, child := range names {
		if !fs.ValidPath(child) || child == "." || strings.ContainsAny(child, "/\\:\r\n") {
			return errors.New("invalid package filename")
		}
		if err := s.visit(filepath.Join(name, child), filepath.Join(rel, child), depth+1); err != nil {
			return err
		}
	}
	if s.dest != "" {
		return os.Chmod(filepath.Join(s.dest, rel), 0500)
	}
	return nil
}

func (s *packageScan) file(f *os.File, rel string, size int64) error {
	if size < 0 || size > maxPackageBytes-s.bytes || (rel == "package.json" && size > maxManifestBytes) {
		return errors.New("package exceeds size limit")
	}
	s.bytes += size
	digest := sha256.New()
	var w io.Writer = digest
	if rel == "package.json" {
		w = io.MultiWriter(w, &s.manifest)
	}
	var out *os.File
	if s.dest != "" {
		var err error
		out, err = os.OpenFile(filepath.Join(s.dest, rel), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
		if err != nil {
			return err
		}
		w = io.MultiWriter(w, out)
	}
	n, err := io.CopyBuffer(w, io.LimitReader(f, size+1), s.buf)
	if out != nil {
		err = errors.Join(err, out.Close())
	}
	if err != nil {
		return err
	}
	if n != size {
		return errors.New("package file size changed")
	}
	fmt.Fprintf(s.digest, "%s\x00%x\n", filepath.ToSlash(rel), digest.Sum(nil))
	return nil
}

// Called only after the group has stopped. Never chmod through a symlink.
func removeWork(work string) error {
	err := filepath.WalkDir(work, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(path, 0700)
		}
		if runtime.GOOS == "windows" && d.Type().IsRegular() {
			return os.Chmod(path, 0600)
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errors.Join(err, os.RemoveAll(work))
}
