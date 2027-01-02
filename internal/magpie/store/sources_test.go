package store

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
)

const (
	testPackage  = "@magpie-community/opencode-loomy-auth"
	testRegistry = `{"version":1,"plugins":[{"package":"` + testPackage + `","name":"Loomy","providers":["loomy"],"community":true,"summary":{"en":"Test","zh":"测试","other":"ignored"},"latest":"9.9.9"}]}`
	testTarball  = "https://registry.npmjs.org/@magpie-community/opencode-loomy-auth/-/opencode-loomy-auth-1.0.0.tgz"
	testToken    = "example-private-credential"
)

type sourceTransport func(*http.Request) (*http.Response, error)

func (f sourceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func sourceResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func testSRI(data string) string {
	sum := sha512.Sum512([]byte(data))
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

func testCommunitySource() Source {
	return Source{ID: "magpie-community", Type: "community"}
}

func testGitHubSource() Source {
	return Source{ID: "private", Type: "github", Repository: "org/plugin", Ref: "release/one", Subdir: "packages/client", Package: "@org/client", Providers: []string{"client"}, TokenEnv: "MAGPIE_TEST_STORE_TOKEN"}
}

func testDist(version, file, integrity string) string {
	return fmt.Sprintf(`{"version":1,"packages":{"%s":{"latest":"2.0.0","versions":{"%s":{"file":%q,"integrity":%q,"manifest":{"main":"dist/index.js"}}}}}}`, testPackage, version, file, integrity)
}

func testNPM(version, address, integrity string) string {
	return fmt.Sprintf(`{"name":"%s","version":%q,"dist":{"tarball":%q,"integrity":%q}}`, testPackage, version, address, integrity)
}

func TestSourcePolicyRejectsDynamicEndpoints(t *testing.T) {
	community := testCommunitySource()
	community.Repository, community.Ref = "magpie-community/plugins", "main"
	if err := community.Validate(); err != nil {
		t.Fatal(err)
	}
	private := testGitHubSource()
	local := Source{ID: "offline", Type: "local", Path: t.TempDir(), Package: "pkg", Providers: []string{"js"}}
	for _, edit := range []func(*Source){
		func(s *Source) { s.Repository = "org/../plugin" },
		func(s *Source) { s.Repository = "https://github.com/org/plugin" },
		func(s *Source) { s.Repository = "org/.." },
		func(s *Source) { s.Ref = "ref?token=secret" },
		func(s *Source) { s.Ref = "refs/../main" },
		func(s *Source) { s.Subdir = "packages/%2e%2e" },
		func(s *Source) { s.Subdir = "../packages" },
		func(s *Source) { s.Subdir = "/absolute" },
		func(s *Source) { s.TokenEnv = "secret=value" },
		func(s *Source) { s.Providers = []string{"duplicate", "duplicate"} },
		func(s *Source) { s.ID = "../source" },
		func(s *Source) { s.Package = "pkg@latest" },
	} {
		s := private
		edit(&s)
		if s.Validate() == nil {
			t.Errorf("accepted invalid private source: %+v", s)
		}
	}
	community.Repository = "another/registry"
	local.Path = "relative.tgz"
	if community.Validate() == nil || local.Validate() == nil {
		t.Fatal("accepted a remote registry override or relative deployment path")
	}
}

func TestCommunityExactNPMAndValidationFailures(t *testing.T) {
	good := testNPM("1.0.0", testTarball, testSRI("archive"))
	for _, tc := range []struct {
		name              string
		status            int
		metadata, archive string
		wantErr           bool
	}{
		{"exact npm", 200, good, "archive", false},
		{"forbidden", 403, "", "", true},
		{"redirect", 302, "", "", true},
		{"malformed metadata", 200, "not json", "", true},
		{"wrong version", 200, testNPM("1.0.1", testTarball, testSRI("archive")), "", true},
		{"wrong package", 200, strings.Replace(good, testPackage, "other", 1), "", true},
		{"external archive", 200, testNPM("1.0.0", "https://untrusted.invalid/p.tgz", testSRI("archive")), "", true},
		{"signed npm URL", 200, testNPM("1.0.0", testTarball+"?key=secret", testSRI("archive")), "", true},
		{"missing integrity", 200, testNPM("1.0.0", testTarball, ""), "", true},
		{"tampered archive", 200, good, "altered", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Authorization") != "" {
					t.Fatal("credential sent to public registry")
				}
				switch req.URL.String() {
				case registryURL:
					return sourceResponse(200, testRegistry), nil
				case "https://registry.npmjs.org/@magpie-community%2Fopencode-loomy-auth/1.0.0":
					return sourceResponse(tc.status, tc.metadata), nil
				case testTarball:
					if tc.archive != "" {
						return sourceResponse(200, tc.archive), nil
					}
				}
				t.Fatalf("unexpected request or fallback: %s", req.URL)
				return nil, errDenied
			}))
			d, err := c.Resolve(t.Context(), testCommunitySource(), testPackage, "1.0.0")
			if (err != nil) != tc.wantErr || (err == nil && (d.Origin != "npm" || d.Integrity != testSRI("archive") || string(d.Data) != "archive")) {
				t.Fatalf("download = %+v, err = %v", d, err)
			}
		})
	}
}

func TestCommunityDistFallbackIsScopedExactAndPinned(t *testing.T) {
	const file = "tgz/loomy-1.0.0.tgz"
	good := testDist("1.0.0", file, testSRI("dist archive"))
	for _, tc := range []struct {
		name               string
		status             int
		index              string
		wantFetch, wantErr bool
	}{
		{"missing", 404, good, true, false},
		{"unavailable", 503, good, true, false},
		{"offline npm", 0, good, true, false},
		{"latest is not exact", 404, testDist("2.0.0", "tgz/new.tgz", testSRI("new")), false, true},
		{"nested", 404, testDist("1.0.0", "tgz/a/b.tgz", testSRI("archive")), false, true},
		{"traversal", 404, testDist("1.0.0", "tgz/../a.tgz", testSRI("archive")), false, true},
		{"encoded URL", 404, testDist("1.0.0", "tgz/a%2fb.tgz", testSRI("archive")), false, true},
		{"invalid pin", 404, testDist("1.0.0", file, "sha512-not-base64"), false, true},
		{"incorrect digest", 404, testDist("1.0.0", file, testSRI("other")), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetched := false
			c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case registryURL:
					return sourceResponse(200, testRegistry), nil
				case "https://registry.npmjs.org/@magpie-community%2Fopencode-loomy-auth/1.0.0":
					if tc.status == 0 {
						return nil, errors.New("connection failed")
					}
					return sourceResponse(tc.status, ""), nil
				case distURL:
					return sourceResponse(200, tc.index), nil
				case distBase + file:
					fetched = true
					return sourceResponse(200, "dist archive"), nil
				}
				t.Fatalf("unexpected request: %s", req.URL)
				return nil, errDenied
			}))
			d, err := c.Resolve(t.Context(), testCommunitySource(), testPackage, "1.0.0")
			if (err != nil) != tc.wantErr || fetched != tc.wantFetch || (err == nil && (d.Origin != "dist" || d.Integrity != testSRI("dist archive") || string(d.Data) != "dist archive")) {
				t.Fatalf("download = %+v, fetched = %t, err = %v", d, fetched, err)
			}
		})
	}
}

func TestCommunityNonProviderIsDiscoveryOnly(t *testing.T) {
	c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != registryURL {
			t.Fatal("fetched non-provider package")
		}
		return sourceResponse(200, strings.Replace(testRegistry, `"name":"Loomy"`, `"name":"Loomy","kind":"middleware"`, 1)), nil
	}))
	if _, err := c.Resolve(t.Context(), testCommunitySource(), testPackage, "1.0.0"); err != errDenied {
		t.Fatalf("non-provider resolved: %v", err)
	}
}

func TestCommunityMembershipAndDependencyBoundary(t *testing.T) {
	c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case registryURL:
			return sourceResponse(200, `{"plugins":[{"package":"third-party"}]}`), nil
		case npmBase + "third-party/1.0.0":
			return sourceResponse(404, ""), nil
		case npmBase + "@lib/helper/-/helper-1.2.3.tgz":
			if req.Header.Get("Authorization") != "" {
				t.Fatal("dependency received a credential")
			}
			return sourceResponse(200, "dependency"), nil
		}
		t.Fatalf("unapproved request %s", req.URL)
		return nil, errDenied
	}))
	for _, pkg := range []string{testPackage, "third-party"} {
		if _, err := c.Resolve(t.Context(), testCommunitySource(), pkg, "1.0.0"); err == nil {
			t.Fatalf("resolved unauthorized package %s", pkg)
		}
	}
	dep := Dependency{Package: "@lib/helper", Version: "1.2.3", Integrity: testSRI("dependency")}
	if data, err := c.Dependency(t.Context(), dep); err != nil || string(data) != "dependency" {
		t.Fatalf("dependency = %q, err = %v", data, err)
	}
	dep.Integrity = testSRI("tampered")
	if _, err := c.Dependency(t.Context(), dep); err != errIntegrity {
		t.Fatalf("accepted changed dependency: %v", err)
	}
	dep.Version = "latest"
	if _, err := c.Dependency(t.Context(), dep); err == nil {
		t.Fatal("accepted mutable dependency")
	}
}

func TestPrivateGitHubUsesOnlyPinnedAPIAndSignedRedirect(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const signed = "https://codeload.github.com/org/plugin/legacy.tar.gz/" + sha + "?token=one-use"
	s := testGitHubSource()
	t.Setenv(s.TokenEnv, testToken)
	for _, target := range []string{signed, "https://other.invalid/org/plugin/legacy.tar.gz/" + sha, "https://codeload.github.com/org/other/legacy.tar.gz/" + sha, "https://codeload.github.com/org/plugin/legacy.tar.gz/main"} {
		c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == signed {
				if req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "" {
					t.Fatal("API credential forwarded to download host")
				}
				return sourceResponse(200, "tar"), nil
			}
			if req.Header.Get("Authorization") != "Bearer "+testToken {
				t.Fatal("missing API credential")
			}
			switch req.URL.String() {
			case githubBase + "org/plugin/commits/release%2Fone":
				return sourceResponse(200, `{"sha":"`+sha+`"}`), nil
			case githubBase + "org/plugin/tarball/" + sha:
				resp := sourceResponse(302, "")
				resp.Header.Set("Location", target)
				return resp, nil
			}
			t.Fatal("request left the selected repository or used a mutable ref")
			return nil, errDenied
		}))
		d, err := c.Resolve(t.Context(), s, s.Package, "1.2.3")
		if target != signed {
			if err == nil {
				t.Fatalf("accepted untrusted redirect %s", target)
			}
			continue
		}
		if err != nil || d.Origin != "github" || d.Commit != sha || d.Subdir != s.Subdir || d.Integrity != testSRI("tar") || string(d.Data) != "tar" {
			t.Fatalf("private download = %+v, err = %v", d, err)
		}
	}
}

func TestSourceRejectsUnpinnedAndOversizedResponses(t *testing.T) {
	s := testGitHubSource()
	t.Setenv(s.TokenEnv, "")
	requests := 0
	c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host == "registry.npmjs.org" {
			resp := sourceResponse(200, "data")
			resp.ContentLength = MaxArchiveBytes + 1
			return resp, nil
		}
		return sourceResponse(200, `{"sha":"12345"}`), nil
	}))
	if _, err := c.Resolve(t.Context(), s, s.Package, "1.0.0"); err == nil || requests != 0 {
		t.Fatal("missing GitHub secret was sent anonymously")
	}
	t.Setenv(s.TokenEnv, testToken)
	if _, err := c.Resolve(t.Context(), s, s.Package, "1.0.0"); err == nil || requests != 1 {
		t.Fatal("used a short SHA for the download")
	}
	if _, err := c.Dependency(t.Context(), Dependency{Package: "p", Version: "1.0.0", Integrity: testSRI("data")}); err != errSourceSize {
		t.Fatalf("oversized response accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Resolve(ctx, testCommunitySource(), testPackage, "1.0.0"); err != context.Canceled || requests != 2 {
		t.Fatal("cancelled request reached the network")
	}
}

func TestLocalCatalogAndResolutionStayOffline(t *testing.T) {
	const manifest = `{"name":"offline","version":"1.0.0","main":"index.js"}`
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	c := NewClient("", sourceTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("offline source made a network request")
		return nil, errDenied
	}))
	s := Source{ID: "offline", Type: "local", Package: "offline", Path: root, Providers: []string{"js"}}
	if cat := c.Catalog(t.Context(), s, false); cat.Stale || len(cat.Entries) != 1 || cat.Entries[0].Latest != "1.0.0" {
		t.Fatalf("directory catalog: %+v", cat)
	}
	if d, err := c.Resolve(t.Context(), s, s.Package, "1.0.0"); err != nil || d.Directory != root || d.Origin != "local" || d.Data != nil {
		t.Fatalf("directory download = %+v, err = %v", d, err)
	}
	if _, err := c.Resolve(t.Context(), s, "unapproved", "1.0.0"); err == nil {
		t.Fatal("local source accepted the wrong package")
	}
	archive := artifactTGZ(t, artifactMember{"package/package.json", manifest, 0}, artifactMember{"package/index.js", "throw new Error()", 0})
	s.Path = filepath.Join(root, "offline.tgz")
	if err := os.WriteFile(s.Path, archive, 0600); err != nil {
		t.Fatal(err)
	}
	if cat := c.Catalog(t.Context(), s, false); cat.Stale || len(cat.Entries) != 1 || cat.Entries[0].Latest != "1.0.0" {
		t.Fatalf("archive catalog: %+v", cat)
	}
	if d, err := c.Resolve(t.Context(), s, s.Package, "1.0.0"); err != nil || d.Integrity != testSRI(string(archive)) || !bytes.Equal(d.Data, archive) {
		t.Fatalf("offline archive failed integrity check: %v", err)
	}
	link := filepath.Join(root, "link.tgz")
	if err := os.Symlink(s.Path, link); err == nil {
		s.Path = link
		if _, err := c.Resolve(t.Context(), s, s.Package, "1.0.0"); err == nil {
			t.Fatal("accepted a symlinked offline archive")
		}
	}
}
