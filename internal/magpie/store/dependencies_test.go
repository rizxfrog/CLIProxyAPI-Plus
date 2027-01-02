package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func dependencyTGZ(t *testing.T, manifest string) []byte {
	t.Helper()
	return artifactTGZ(t, artifactMember{"package/package.json", manifest, 0}, artifactMember{"package/index.js", "verified", 0})
}

func lockedArtifact(t *testing.T, manifest, lockName, lock string) Download {
	t.Helper()
	members := []artifactMember{{"package/package.json", manifest, 0}, {"package/index.js", "plugin", 0}}
	if lock != "" {
		members = append(members, artifactMember{"package/" + lockName, lock, 0})
	}
	return artifactDownload("npm", artifactTGZ(t, members...))
}

func TestMaterializeLockedDependencyTree(t *testing.T) {
	const root = `{` + artifactIdentity + `,"dependencies":{"a":"^1.0.0"},"scripts":{"preinstall":"exit 17"}}`
	const a = `{"name":"a","version":"1.2.0","dependencies":{"@demo/b":"~2.1.0","c":"1.0.0"},"scripts":{"postinstall":"exit 17"}}`
	const b = `{"name":"@demo/b","version":"2.1.2"}`
	const c = `{"name":"c","version":"1.0.0","peerDependencies":{"@demo/b":"2.1.2"}}`
	payloads := map[string][]byte{"a": dependencyTGZ(t, a), "@demo/b": dependencyTGZ(t, b), "c": dependencyTGZ(t, c)}
	want := []Dependency{
		{Package: "@demo/b", Version: "2.1.2", Integrity: archiveIntegrity(payloads["@demo/b"])},
		{Package: "a", Version: "1.2.0", Integrity: archiveIntegrity(payloads["a"])},
		{Package: "c", Version: "1.0.0", Integrity: archiveIntegrity(payloads["c"])},
	}
	for _, lockName := range []string{"package-lock.json", "npm-shrinkwrap.json"} {
		t.Run(lockName, func(t *testing.T) {
			version := 3
			if lockName == "npm-shrinkwrap.json" {
				version = 2
			}
			lock := fmt.Sprintf(`{%s,"lockfileVersion":%d,"packages":{"":%s,
				"node_modules/a":{"version":"1.2.0","integrity":%q,"hasInstallScript":true,"dependencies":{"@demo/b":"~2.1.0","c":"1.0.0"}},
				"node_modules/a/node_modules/c":{"version":"1.0.0","integrity":%q,"peerDependencies":{"@demo/b":"2.1.2"}},
				"node_modules/@demo/b":{"version":"2.1.2","integrity":%q,"resolved":"https://registry.npmjs.org/@demo/b/-/b-2.1.2.tgz"},
				"node_modules/build-tool":{"version":"0.0.1","dev":true}}}`, artifactIdentity, version, root, want[1].Integrity, want[2].Integrity, want[0].Integrity)
			var fetched []Dependency
			fetch := func(_ context.Context, d Dependency) ([]byte, error) {
				fetched = append(fetched, d)
				return payloads[d.Package], nil
			}
			dest := t.TempDir()
			got, err := Materialize(t.Context(), lockedArtifact(t, root, lockName, lock), artifactName, artifactVersion, dest, fetch)
			if err != nil || !slices.Equal(got.Dependencies, want) || !slices.Equal(fetched, want) {
				t.Fatalf("invalid pins: %+v, fetched %+v, err %v", got.Dependencies, fetched, err)
			}
			for _, dir := range []string{"node_modules/a", "node_modules/@demo/b", "node_modules/a/node_modules/c"} {
				data, err := os.ReadFile(filepath.Join(dest, dir, "index.js"))
				if err != nil || string(data) != "verified" {
					t.Errorf("invalid verified content in %s: %v", dir, err)
				}
			}
		})
	}
}

func TestMaterializeRejectsInvalidLocksBeforeFetch(t *testing.T) {
	const root = `{` + artifactIdentity + `,"dependencies":{"lib":"1.0.0"}}`
	const url = "https://registry.npmjs.org/lib/-/lib-1.0.0.tgz"
	integrity := archiveIntegrity([]byte("fixture"))
	lock := fmt.Sprintf(`{%s,"lockfileVersion":3,"packages":{"":%s,"node_modules/lib":{"version":"1.0.0","integrity":%q,"resolved":%q}}}`, artifactIdentity, root, integrity, url)
	fetch := func(context.Context, Dependency) ([]byte, error) {
		t.Fatal("invalid lock or offline package triggered a registry fetch")
		return nil, nil
	}
	for _, fields := range []struct{ from, to string }{
		{lock, ""}, {`"lockfileVersion":3`, `"lockfileVersion":1`}, {`"1.2.3"`, `"1.2.4"`},
		{root, artifactManifest}, {"node_modules/lib", "node_modules/../lib"}, {"node_modules/lib", "node_modules/other"},
		{`"version":"1.0.0"`, `"version":"2.0.0"`}, {`"version":"1.0.0"`, `"version":"latest"`},
		{integrity, "sha512-AAAA"}, {url, "https://example.invalid/lib/-/lib-1.0.0.tgz"},
		{`"integrity":`, `"link":true,"integrity":`}, {`"integrity":`, `"name":"alias","integrity":`},
		{`"integrity":`, `"dev":"false","integrity":`}, {`"integrity":`, `"inBundle":true,"integrity":`},
		{`"integrity":`, `"dependencies":{"missing":"1.0.0"},"integrity":`},
		{`"integrity":`, `"integrity":"duplicate","integrity":`},
		{`"node_modules/lib":`, `"node_modules/unused":{"version":"1.0.0","integrity":"` + integrity + `"},"node_modules/lib":`},
	} {
		d := lockedArtifact(t, root, "package-lock.json", strings.Replace(lock, fields.from, fields.to, 1))
		if _, err := Materialize(t.Context(), d, artifactName, artifactVersion, t.TempDir(), fetch); err == nil {
			t.Errorf("accepted invalid lock substitution %s", fields.to)
		}
	}
	d := lockedArtifact(t, root, "package-lock.json", lock)
	d.Origin = "local"
	if _, err := Materialize(t.Context(), d, artifactName, artifactVersion, t.TempDir(), fetch); err == nil {
		t.Error("offline package accepted missing dependencies")
	}
}

func TestMaterializeChecksFetchedDependencyManifestAndDigest(t *testing.T) {
	const root = `{` + artifactIdentity + `,"dependencies":{"lib":"1.0.0"}}`
	for _, test := range []struct {
		manifest string
		tamper   bool
	}{
		{`{"name":"other","version":"1.0.0"}`, false}, {`{"name":"lib","version":"2.0.0"}`, false},
		{`{"name":"lib","version":"1.0.0","dependencies":{"hidden":"1.0.0"}}`, false},
		{`{"name":"lib","version":"1.0.0"}`, true},
	} {
		data := dependencyTGZ(t, test.manifest)
		integrity := archiveIntegrity(data)
		if test.tamper {
			integrity = archiveIntegrity([]byte("mismatched content"))
		}
		lock := fmt.Sprintf(`{%s,"lockfileVersion":3,"packages":{"":%s,"node_modules/lib":{"version":"1.0.0","integrity":%q}}}`, artifactIdentity, root, integrity)
		fetched := false
		fetch := func(context.Context, Dependency) ([]byte, error) {
			fetched = true
			return data, nil
		}
		if _, err := Materialize(t.Context(), lockedArtifact(t, root, "package-lock.json", lock), artifactName, artifactVersion, t.TempDir(), fetch); err == nil || !fetched {
			t.Errorf("dependency verification failed for %s, tampered=%v: fetched=%v, err=%v", test.manifest, test.tamper, fetched, err)
		}
	}
}
