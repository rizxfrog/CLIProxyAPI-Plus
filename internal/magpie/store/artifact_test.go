package store

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	artifactName     = "@magpie-community/demo"
	artifactVersion  = "1.2.3"
	artifactIdentity = `"name":"@magpie-community/demo","version":"1.2.3"`
	artifactManifest = `{` + artifactIdentity + `,"license":"MIT"}`
)

type artifactMember struct {
	name string
	body string
	kind byte
}

func artifactTGZ(t *testing.T, members ...artifactMember) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		h := &tar.Header{Name: m.name, Typeflag: m.kind, Mode: 0777, Size: int64(len(m.body))}
		switch m.kind {
		case tar.TypeLink, tar.TypeSymlink:
			h.Linkname, h.Size = m.body, 0
		case tar.TypeXGlobalHeader:
			h.PAXRecords = map[string]string{"comment": strings.Repeat("a", 40)}
			h.Mode = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(m.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func artifactDownload(origin string, data []byte) Download {
	return Download{Data: data, Origin: origin, Integrity: archiveIntegrity(data)}
}

func TestMaterializeArchiveSources(t *testing.T) {
	for _, origin := range []string{"npm", "dist", "github", "local"} {
		t.Run(origin, func(t *testing.T) {
			prefix, subdir := "package/", ""
			var members []artifactMember
			if origin == "github" {
				subdir = "packages/demo"
				prefix = "owner-repo-sha/" + subdir + "/"
				members = append(members, artifactMember{"pax_global_header", "", tar.TypeXGlobalHeader},
					artifactMember{"owner-repo-sha/", "", tar.TypeDir},
					artifactMember{"owner-repo-sha/package.json", `{"name":"repository"}`, tar.TypeReg},
					artifactMember{"owner-repo-sha/packages/demo-2/other.js", "sibling", tar.TypeReg})
			}
			members = append(members, artifactMember{prefix, "", tar.TypeDir},
				artifactMember{prefix + "package.json", artifactManifest, tar.TypeReg},
				artifactMember{prefix + "index.mjs", "selected", tar.TypeReg})
			d := artifactDownload(origin, artifactTGZ(t, members...))
			d.Subdir = subdir
			if origin == "local" {
				if v, err := archiveVersion(t.Context(), d.Data, artifactName); err != nil || v != artifactVersion {
					t.Fatalf("offline catalog version = %q, %v", v, err)
				}
			}
			dest := t.TempDir()
			got, err := Materialize(t.Context(), d, artifactName, artifactVersion, dest, nil)
			if err != nil || got.Entry != "index.mjs" || got.License != "MIT" || len(got.Dependencies) != 0 {
				t.Fatalf("materialize: %+v, %v", got, err)
			}
			entry, err := os.ReadFile(filepath.Join(dest, got.Entry))
			if err != nil || string(entry) != "selected" {
				t.Fatalf("wrong package bytes: %v", err)
			}
			if files, err := os.ReadDir(dest); err != nil || len(files) != 2 {
				t.Fatalf("unexpected stage contents: %v, %v", files, err)
			}
		})
	}
}

func TestMaterializeDirectoryEntrySelection(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"exports":{"./server":{"default":"./main.js","import":" ./lib/server.mjs "}},"main":"./main.js"`, "lib/server.mjs"},
		{`"exports":{"./server":{"import":null,"default":"./lib/server.mjs"}},"main":"main.js"`, "lib/server.mjs"},
		{`"exports":{"./server":"./missing.js",".":"./lib/server.mjs"},"main":"./main.js"`, "main.js"},
		{`"exports":{".":{"default":"./main.js"}}`, "main.js"},
		{`"exports":"./main.js"`, "main.js"},
		{`"main":"./"`, "index.ts"},
		{`"main":"./lib/../main.js"`, ""},
		{`"main":"/main.js"`, ""},
		{`"exports":{"./server":"..\\outside.js"}`, ""},
		{`"exports":{"./server":"node_modules/foo/index.js"}`, ""},
		{`"main":"./native.node"`, ""},
	} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "lib"), 0700); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"package.json", "index.ts", "index.tsx", "index.js", "lib/server.mjs", "main.js", "native.node"} {
			var body string
			if file == "package.json" {
				body = "{" + artifactIdentity + "," + tc.fields + "}"
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := Materialize(t.Context(), Download{Origin: "local", Directory: dir}, artifactName, artifactVersion, dir, nil)
		if (err == nil) != (tc.want != "") || got.Entry != tc.want {
			t.Errorf("%s: selected %q, %v, want %q", tc.fields, got.Entry, err, tc.want)
		}
	}
}

func TestMaterializeRejectsBundledDirectoryDependencies(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(artifactManifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.js"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "lib", "node_modules", "undeclared"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Materialize(t.Context(), Download{Origin: "local", Directory: dir}, artifactName, artifactVersion, dir, nil); !errors.Is(err, errArchive) {
		t.Fatalf("bundled dependency: %v", err)
	}
}

func TestMaterializeRejectsUnsafeArchive(t *testing.T) {
	for _, m := range []artifactMember{
		{"package/../../escaped", "", tar.TypeReg}, {"package/lib/../x", "", tar.TypeReg},
		{"/package/x", "", tar.TypeReg}, {`package/..\escaped`, "", tar.TypeReg}, {"package/C:/x", "", tar.TypeReg},
		{"other/index.js", "", tar.TypeReg}, {"package/node_modules/a/file", "", tar.TypeReg},
		{"package/lib/Node_Modules/a", "", tar.TypeReg}, {"package/index.js", "replacement", tar.TypeReg},
		{"package/INDEX.js", "", tar.TypeReg}, {"package/index.js/nested", "", tar.TypeReg},
		{"package/lib", "", tar.TypeReg}, {"package/LIB/file", "", tar.TypeReg},
		{"package/link", "index.js", tar.TypeSymlink}, {"package/link", "package/index.js", tar.TypeLink},
		{"package/pipe", "", tar.TypeFifo}, {"package/" + strings.Repeat("a/", maxArtifactDepth) + "x", "", tar.TypeReg},
	} {
		data := artifactTGZ(t, artifactMember{"package/package.json", artifactManifest, tar.TypeReg},
			artifactMember{"package/index.js", "first", tar.TypeReg}, artifactMember{"package/lib/file.js", "", tar.TypeReg}, m)
		dest := t.TempDir()
		if _, err := Materialize(t.Context(), artifactDownload("npm", data), artifactName, artifactVersion, dest, nil); err == nil {
			t.Errorf("accepted unsafe member %q (type %c)", m.name, m.kind)
		}
		if b, err := os.ReadFile(filepath.Join(dest, "index.js")); err == nil && string(b) != "first" {
			t.Errorf("overwrote existing file with %q", b)
		}
	}
}

func TestMaterializeRejectsInvalidManifest(t *testing.T) {
	for _, manifest := range []string{
		`{"name":"wrong","version":"1.2.3"}`, `{"name":"@magpie-community/demo","version":"1.2.4"}`,
		`{"name":"wrong",` + artifactIdentity + `}`, `{` + artifactIdentity + `,"exports":{".":"a",".":"b"}}`,
		`{"NAME":"@magpie-community/demo","version":"1.2.3"}`, artifactManifest + ` {}`, `{`,
	} {
		data := artifactTGZ(t, artifactMember{"package/package.json", manifest, tar.TypeReg}, artifactMember{"package/index.js", "", tar.TypeReg})
		if _, err := Materialize(t.Context(), artifactDownload("dist", data), artifactName, artifactVersion, t.TempDir(), nil); err == nil {
			t.Errorf("accepted manifest %q", manifest)
		}
	}
	data := artifactTGZ(t, artifactMember{"package/package.json", `{` + artifactIdentity + `,"main":"dist/build.js"}`, tar.TypeReg})
	if _, err := Materialize(t.Context(), artifactDownload("github", data), artifactName, artifactVersion, t.TempDir(), nil); !errors.Is(err, errEntry) {
		t.Errorf("missing build output: %v", err)
	}
}

func TestMaterializeArchiveIntegrityAndLimits(t *testing.T) {
	good := artifactTGZ(t, artifactMember{"package/package.json", artifactManifest, tar.TypeReg}, artifactMember{"package/index.js", "", tar.TypeReg})
	badCRC := bytes.Clone(good)
	badCRC[len(badCRC)-8] ^= 1
	for _, d := range []Download{
		{Origin: "npm", Data: good, Integrity: archiveIntegrity(nil)}, artifactDownload("local", badCRC),
		artifactDownload("github", good[:len(good)-3]), artifactDownload("dist", bytes.Join([][]byte{good, good}, nil)),
		{Origin: "github", Data: good, Integrity: archiveIntegrity(good), Subdir: "a/.."},
	} {
		if _, err := Materialize(t.Context(), d, artifactName, artifactVersion, t.TempDir(), nil); err == nil {
			t.Error("accepted corrupt or misidentified archive")
		}
	}
	// A malicious declared size must fail before copying any payload. Do not
	// generate or inflate a real compression bomb in the test.
	for _, test := range []struct {
		name string
		size int64
	}{{"package/x", maxArtifactBytes + 1}, {"package/package.json", maxMetadataBytes + 1}} {
		var data bytes.Buffer
		gz := gzip.NewWriter(&data)
		if err := tar.NewWriter(gz).WriteHeader(&tar.Header{Name: test.name, Size: test.size, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Materialize(t.Context(), artifactDownload("npm", data.Bytes()), artifactName, artifactVersion, t.TempDir(), nil); !errors.Is(err, errSize) {
			t.Errorf("oversized %q: %v", test.name, err)
		}
	}
}
