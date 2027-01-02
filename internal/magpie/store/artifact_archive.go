package store

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var errArchive = errors.New("invalid Magpie package archive")

// Include metadata, alignment, ignored members and trailing padding, not just
// the sum of regular file sizes. This also bounds PAX and GNU long headers.
const maxInflatedBytes = maxArtifactBytes + 16<<20

func validMemberPath(name string) bool {
	if name == "." || len(name) > 4096 || !fs.ValidPath(name) || strings.Count(name, "/") >= maxArtifactDepth ||
		strings.ContainsAny(name, "\\:") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if len(part) > 255 || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || strings.EqualFold(part, "node_modules") {
			return false
		}
	}
	return true
}

type archiveMember struct {
	name string
	dir  bool
	seen bool
}

// Track implicit parents too: a/b followed by a or A/c is a collision, but
// a/b followed by one directory header for a is legal.
type archiveNames map[string]archiveMember

func (names archiveNames) add(name string, dir bool) bool {
	for current := name; current != "."; current = path.Dir(current) {
		key := strings.ToLower(norm.NFC.String(current))
		old, found := names[key]
		if found {
			if old.name != current || !old.dir || (current == name && (!dir || old.seen)) {
				return false
			}
			if current == name {
				old.seen = true
				names[key] = old
			}
			break
		}
		names[key] = archiveMember{name: current, dir: current != name || dir, seen: current == name}
	}
	return true
}

func (s *artifactStage) accountFile(name string, size int64) error {
	if size < 0 || size > maxArtifactBytes-s.size {
		return errSize
	}
	switch path.Base(name) {
	case "package.json", "npm-shrinkwrap.json", "package-lock.json":
		if size > maxMetadataBytes {
			return errSize
		}
	}
	s.size += size
	return nil
}

// Catalog inspection uses the same archive rules without creating any files.
func archiveVersion(ctx context.Context, data []byte, name string) (string, error) {
	var stage artifactStage
	manifest, err := stage.unpack(ctx, Download{Origin: "local", Data: data}, "")
	if err != nil {
		return "", err
	}
	meta, err := parseMetadata(manifest)
	if err != nil || meta["name"].Str != name || !ValidVersion(meta["version"].Str) {
		return "", errMetadata
	}
	return strings.Clone(meta["version"].Str), nil
}

type archiveStream struct {
	ctx context.Context
	io.Reader
}

func (r archiveStream) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (s *artifactStage) unpack(ctx context.Context, d Download, prefix string) (manifest []byte, err error) {
	if len(d.Data) > MaxArchiveBytes || len(d.Data) > maxArtifactBytes-s.wire {
		return nil, errSize
	}
	s.wire += len(d.Data)
	if s.root != nil && archiveIntegrity(d.Data) != d.Integrity {
		return nil, errors.New("Magpie package integrity mismatch")
	}
	if d.Subdir != "" && !validMemberPath(d.Subdir) {
		return nil, errArchive
	}
	input := bytes.NewReader(d.Data)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, errArchive
	}
	defer func() { err = errors.Join(err, gz.Close()) }()
	gz.Multistream(false)
	limit := &io.LimitedReader{R: archiveStream{ctx, gz}, N: maxInflatedBytes - s.inflated + 1}
	tr := tar.NewReader(limit)
	names := make(archiveNames)
	// Dependency directories are not present in their own archive. Include
	// their synthetic parent directories in the snapshot entry bound.
	s.entries += strings.Count(prefix, "/")
	var top string
	var afterMember int64
	for i := 0; ; i++ {
		h, errNext := tr.Next()
		if errNext == io.EOF {
			// tar.Reader also permits EOF without the two zero end blocks.
			if afterMember-limit.N < 1024 {
				return nil, errArchive
			}
			break
		}
		if errNext != nil {
			return nil, errArchive
		}
		// GitHub's git archive includes an initial global commit comment.
		if i == 0 && d.Origin == "github" && h.Typeflag == tar.TypeXGlobalHeader && len(h.PAXRecords) == 1 && h.PAXRecords["comment"] != "" {
			continue
		}
		dir := h.Typeflag == tar.TypeDir
		if h.Linkname != "" || (dir && h.Size != 0) || (!dir && h.Typeflag != tar.TypeReg) {
			return nil, errArchive
		}
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return nil, errArchive
			}
		}
		name := h.Name
		if dir {
			name = strings.TrimSuffix(name, "/")
		}
		if !validMemberPath(name) || !names.add(name, dir) {
			return nil, errArchive
		}
		if s.entries+len(names) > maxArtifactEntries {
			return nil, errSize
		}
		first, rel, _ := strings.Cut(name, "/")
		if top == "" {
			top = first
		}
		if top != first || (rel == "" && !dir) {
			return nil, errArchive
		}
		if !dir {
			if err = s.accountFile(rel, h.Size); err != nil {
				return nil, err
			}
		}
		afterMember = limit.N - (h.Size+511)/512*512
		if d.Subdir != "" {
			var selected bool
			rel, selected = strings.CutPrefix(rel, d.Subdir+"/")
			if !selected {
				continue
			}
		}
		if rel == "" {
			continue
		}
		if s.root == nil {
			if !dir && rel == "package.json" {
				manifest = make([]byte, h.Size)
				if _, err = io.ReadFull(tr, manifest); err != nil {
					return nil, errArchive
				}
			}
			continue
		}
		target := path.Join(prefix, rel)
		if strings.Count(target, "/") >= maxArtifactDepth {
			return nil, errSize
		}
		if dir {
			err = s.root.MkdirAll(target, 0700)
		} else {
			err = s.writeMember(target, tr, h.Size)
		}
		if err != nil {
			return nil, err
		}
	}
	// Consume through the gzip checksum. Only tar's zero padding may follow
	// the end marker; reject another gzip stream or a hidden second tar.
	var padding [4096]byte
	for {
		n, errRead := limit.Read(padding[:])
		if len(bytes.Trim(padding[:n], "\x00")) != 0 {
			return nil, errArchive
		}
		if errRead == io.EOF {
			break
		}
		if errRead != nil {
			return nil, errArchive
		}
	}
	if limit.N == 0 || input.Len() != 0 || top == "" {
		return nil, errArchive
	}
	s.inflated = maxInflatedBytes + 1 - limit.N
	s.entries += len(names)
	return manifest, nil
}

func (s *artifactStage) writeMember(name string, r io.Reader, size int64) error {
	if err := s.root.MkdirAll(path.Dir(name), 0700); err != nil {
		return err
	}
	file, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if s.copyBuf == nil {
		s.copyBuf = make([]byte, 32<<10)
	}
	// Avoid os.File.ReadFrom allocating a fresh fallback buffer per member.
	n, errCopy := io.CopyBuffer(struct{ io.Writer }{file}, r, s.copyBuf)
	if err = errors.Join(errCopy, file.Close()); err != nil {
		return err
	}
	if n != size {
		return errArchive
	}
	s.files[name] = true
	return nil
}
