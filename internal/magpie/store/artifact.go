package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
)

// Keep these within the runtime's snapshot limits. The whole dependency tree
// shares one budget, including archive members outside a selected subdirectory.
const (
	maxArtifactEntries = 4096
	maxArtifactDepth   = 32
	maxArtifactBytes   = 64 << 20
	maxMetadataBytes   = 1 << 20
)

var (
	errMetadata = errors.New("invalid Magpie package metadata")
	errEntry    = errors.New("invalid or missing Magpie package entry")
	errSize     = errors.New("Magpie package exceeds size limits")
)

type artifactStage struct {
	root     *os.Root
	files    map[string]bool // actual, case-sensitive slash paths, not filesystem aliases
	entries  int
	size     int64
	wire     int
	inflated int64
	copyBuf  []byte
}

// Materialize writes only to a private staging directory owned by the caller.
// A directory source has already been copied there by the rooted snapshot scan.
// The caller must discard the entire stage on any error. No package code runs.
func Materialize(ctx context.Context, d Download, name, version, dest string, fetch func(context.Context, Dependency) ([]byte, error)) (result Artifact, err error) {
	if err = ctx.Err(); err != nil {
		return Artifact{}, err
	}
	if !ValidPackage(name) || !ValidVersion(version) || (d.Subdir != "" && d.Origin != "github") {
		return Artifact{}, errMetadata
	}
	switch d.Origin {
	case "npm", "dist", "github":
	case "local":
		fetch = nil // Offline sources never authorize registry access.
	default:
		return Artifact{}, errMetadata
	}
	info, err := os.Lstat(dest)
	if err != nil || !info.IsDir() {
		return Artifact{}, errors.New("invalid Magpie staging directory")
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return Artifact{}, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	stage := artifactStage{root: root, files: make(map[string]bool)}
	if d.Directory != "" {
		if d.Origin != "local" || d.Directory != dest || len(d.Data) != 0 || d.Integrity != "" {
			return Artifact{}, errMetadata
		}
		err = stage.indexDirectory(ctx)
	} else {
		_, err = stage.unpack(ctx, d, "")
	}
	if err != nil {
		return Artifact{}, err
	}
	manifest, err := stage.metadata("package.json")
	if err != nil || manifest["name"].Str != name || manifest["version"].Str != version {
		return Artifact{}, errMetadata
	}
	entry, err := stage.entry(manifest)
	if err != nil {
		return Artifact{}, err
	}
	license := strings.TrimSpace(manifest["license"].Str)
	if len(license) > 256 || strings.IndexFunc(license, unicode.IsControl) >= 0 {
		return Artifact{}, errMetadata
	}
	deps, err := stage.dependencies(ctx, manifest, fetch)
	if err != nil {
		return Artifact{}, err
	}
	return Artifact{Entry: entry, License: strings.Clone(license), Dependencies: deps}, ctx.Err()
}

func (s *artifactStage) indexDirectory(ctx context.Context) error {
	names := make(archiveNames)
	return fs.WalkDir(s.root.FS(), ".", func(name string, de fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if !validMemberPath(name) || !names.add(name, de.IsDir()) || (!de.IsDir() && !de.Type().IsRegular()) {
			return errArchive
		}
		if len(names) > maxArtifactEntries {
			return errSize
		}
		if de.IsDir() {
			return nil
		}
		info, err := de.Info()
		if err != nil {
			return err
		}
		if err = s.accountFile(name, info.Size()); err != nil {
			return err
		}
		s.files[name] = true
		return nil
	})
}

// Use exact keys, including in conditional exports and lockfiles. Ambiguous
// duplicate keys must not produce different plans for different JSON readers.
type metadataFields map[string]ojson.Result

func fieldsOf(value ojson.Result) (metadataFields, error) {
	if !value.IsObject() {
		return nil, errMetadata
	}
	fields := make(metadataFields)
	value.ForEach(func(k, v ojson.Result) bool {
		if _, exists := fields[k.Str]; exists || len(fields) >= maxArtifactEntries {
			fields = nil
			return false
		}
		fields[k.Str] = v
		return true
	})
	if fields == nil {
		return nil, errMetadata
	}
	return fields, nil
}

func parseMetadata(data []byte) (metadataFields, error) {
	if !utf8.Valid(data) || !ojson.ValidBytes(data) {
		return nil, errMetadata
	}
	return fieldsOf(ojson.ParseBytes(data))
}

func (s *artifactStage) metadata(name string) (metadataFields, error) {
	if !s.files[name] {
		return nil, errMetadata
	}
	data, err := s.root.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return parseMetadata(data)
}

func exportTarget(target ojson.Result) (string, error) {
	if !target.IsObject() {
		return target.Str, nil
	}
	conditions, err := fieldsOf(target)
	if err != nil {
		return "", err
	}
	if value := conditions["import"]; value.Type != ojson.Null {
		return value.Str, nil
	}
	return conditions["default"].Str, nil
}

// Match supervisor.mjs entry(): test files in order, never evaluate a candidate
// to decide whether to fall back. Do not let installing node_modules change it.
func (s *artifactStage) entry(manifest metadataFields) (string, error) {
	var exports metadataFields
	if value := manifest["exports"]; value.IsObject() {
		var err error
		if exports, err = fieldsOf(value); err != nil {
			return "", err
		}
	}
	server, err := exportTarget(exports["./server"])
	if err != nil {
		return "", err
	}
	primary, err := exportTarget(exports["."])
	if err != nil {
		return "", err
	}
	for _, target := range [...]string{server, manifest["main"].Str, primary, manifest["exports"].Str,
		"index.ts", "index.tsx", "index.js", "index.mjs", "index.cjs"} {
		name := strings.TrimFunc(target, func(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) })
		if name == "" {
			continue
		}
		for part := range strings.SplitSeq(name, "/") {
			if part == ".." {
				return "", errEntry
			}
		}
		name = path.Clean(name)
		if name == "." {
			continue
		}
		if !validMemberPath(name) {
			return "", errEntry
		}
		if !s.files[name] {
			// A filesystem alias (case folding or Unicode normalization) must
			// not silently select a different file when Bun stats the path.
			if info, err := s.root.Stat(name); err == nil && info.Mode().IsRegular() {
				return "", errEntry
			}
			continue
		}
		switch path.Ext(name) {
		case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx", ".json":
			return strings.Clone(name), nil
		default:
			return "", errEntry
		}
	}
	return "", errEntry
}
