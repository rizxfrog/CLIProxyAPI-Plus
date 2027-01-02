package store

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommunityCatalogConditionalReadsAndOfflineRestart(t *testing.T) {
	root := t.TempDir()
	s := testCommunitySource()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	calls := 0
	online := sourceTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		var tag, body string
		switch req.URL.String() {
		case registryURL:
			tag, body = `"registry-1"`, testRegistry
		case distURL:
			tag, body = `"dist-1"`, testDist("2.0.0", "tgz/current.tgz", testSRI("data"))
		default:
			t.Fatalf("unexpected catalog request %s", req.URL)
		}
		if calls > 2 {
			if req.Header.Get("If-None-Match") != tag {
				t.Fatalf("missing validator for %s", req.URL)
			}
			return sourceResponse(304, ""), nil
		}
		resp := sourceResponse(200, body)
		resp.Header.Set("ETag", tag)
		return resp, nil
	})
	c := NewClient(root, online)
	c.now = clock
	cat := c.Catalog(t.Context(), s, false)
	if cat.Stale || !cat.CheckedAt.Equal(now) || len(cat.Entries) != 1 {
		t.Fatalf("first catalog: %+v", cat)
	}
	entry := cat.Entries[0]
	if entry.Package != testPackage || entry.Name != "Loomy" || entry.Kind != "provider" || entry.Latest != "2.0.0" || len(entry.Providers) != 1 || entry.Providers[0] != "loomy" || entry.Summary["en"] != "Test" || entry.Summary["zh"] != "测试" || len(entry.Summary) != 2 {
		t.Fatalf("bad discovery metadata: %+v", entry)
	}
	cat.Entries[0].Package = "unauthorized"
	cat.Entries[0].Providers[0] = "changed"
	cat.Entries[0].Summary["en"] = "changed"
	now = now.Add(time.Minute)
	cached := c.Catalog(t.Context(), s, false)
	if calls != 2 || cached.Entries[0].Package != testPackage || cached.Entries[0].Providers[0] != "loomy" || cached.Entries[0].Summary["en"] != "Test" {
		t.Fatalf("cache aliased caller data or refreshed early: %+v", cached)
	}
	checked := c.Catalog(t.Context(), s, true)
	if calls != 4 || checked.Stale || checked.Entries[0].Latest != "2.0.0" || !checked.CheckedAt.Equal(now) {
		t.Fatalf("conditional refresh: %+v", checked)
	}
	now = now.Add(time.Hour)
	offline := NewClient(root, sourceTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != `"registry-1"` {
			t.Fatal("restart lost the registry ETag")
		}
		return nil, errors.New("proxy error: " + testToken)
	}))
	offline.now = clock
	stale := offline.Catalog(t.Context(), s, false)
	if !stale.Stale || stale.Error != "source_unavailable" || !stale.CheckedAt.Equal(checked.CheckedAt) || len(stale.Entries) != 1 || stale.Entries[0].Latest != "2.0.0" {
		t.Fatalf("lost the last successful catalog: %+v", stale)
	}
	if _, err := offline.Resolve(t.Context(), s, testPackage, "2.0.0"); err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatal("stale entries authorized installation or leaked request details")
	}
	restarted := NewClient(root, online)
	restarted.now = clock
	recovered := restarted.Catalog(t.Context(), s, false)
	if calls != 6 || recovered.Stale || recovered.Error != "" || !recovered.CheckedAt.Equal(now) || recovered.Entries[0].Latest != "2.0.0" {
		t.Fatalf("failed to revalidate persisted catalog: %+v", recovered)
	}
}

func TestCatalogNPMOnlyWhenDistHasNoLatest(t *testing.T) {
	const registry = `{"version":1,"plugins":[{"name":"Tool","kind":"tools","package":"@magpie-community/tool"},{"package":"external","providers":["x"]}]}`
	var npmCalls atomic.Int32
	c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case registryURL:
			return sourceResponse(200, registry), nil
		case distURL:
			return sourceResponse(200, `{"packages":{"@magpie-community/tool":{"latest":"1.1.0"},"external":{"latest":"9.9.9"}}}`), nil
		case npmBase + "external/latest":
			npmCalls.Add(1)
			return sourceResponse(200, `{"name":"external","version":"1.2.0"}`), nil
		}
		t.Errorf("unexpected request %s", req.URL)
		return nil, errDenied
	}))
	cat := c.Catalog(t.Context(), testCommunitySource(), false)
	if cat.Stale || len(cat.Entries) != 2 || cat.Entries[0].Kind != "tools" || cat.Entries[0].Latest != "1.1.0" || cat.Entries[1].Latest != "1.2.0" || npmCalls.Load() != 1 {
		t.Fatalf("mixed catalog = %+v", cat)
	}
}

func TestCachedDistDigestCannotChange(t *testing.T) {
	archive := "approved"
	c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case registryURL:
			return sourceResponse(200, testRegistry), nil
		case distURL:
			return sourceResponse(200, testDist("2.0.0", "tgz/data.tgz", testSRI(archive))), nil
		case npmBase + "@magpie-community%2Fopencode-loomy-auth/2.0.0":
			return sourceResponse(404, ""), nil
		}
		t.Fatalf("downloaded a changed pin from %s", req.URL)
		return nil, errDenied
	}))
	s := testCommunitySource()
	first := c.Catalog(t.Context(), s, false)
	archive = "replacement"
	cat := c.Catalog(t.Context(), s, true)
	if first.Stale || !cat.Stale || cat.Error != "integrity_mismatch" || !cat.CheckedAt.Equal(first.CheckedAt) {
		t.Fatalf("replaced immutable digest: %+v", cat)
	}
	if _, err := c.Resolve(t.Context(), s, testPackage, "2.0.0"); err != errIntegrity {
		t.Fatalf("accepted changed digest: %v", err)
	}
}

func TestGitHubCatalogDoesNotCacheSecretsOrPrivateManifest(t *testing.T) {
	root := t.TempDir()
	s := testGitHubSource()
	t.Setenv(s.TokenEnv, testToken)
	c := NewClient(root, sourceTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != githubBase+"org/plugin/contents/packages/client/package.json?ref=release%2Fone" || req.Header.Get("Authorization") != "Bearer "+testToken || req.Header.Get("Accept") != "application/vnd.github.raw+json" {
			t.Fatal("manifest request was not scoped to the configured ref and subdirectory")
		}
		resp := sourceResponse(200, `{"name":"@org/client","version":"2.4.0","scripts":{"install":"private-script"}}`)
		resp.Header.Set("ETag", `"`+testToken+`"`)
		return resp, nil
	}))
	cat := c.Catalog(t.Context(), s, false)
	if cat.Stale || len(cat.Entries) != 1 || cat.Entries[0].Latest != "2.4.0" || cat.Entries[0].Package != s.Package {
		t.Fatalf("private catalog: %+v", cat)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 1 {
		t.Fatalf("private cache unavailable: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, files[0].Name()))
	if err != nil || strings.Contains(string(data), testToken) || strings.Contains(string(data), s.TokenEnv) || strings.Contains(string(data), "private-script") {
		t.Fatal("persisted private metadata or token material")
	}
	s.Ref = "different"
	t.Setenv(s.TokenEnv, "")
	if changed := c.Catalog(t.Context(), s, false); !changed.Stale || changed.Error != "source_denied" || len(changed.Entries) != 0 {
		t.Fatalf("catalog crossed source identity: %+v", changed)
	}
}

func TestCatalogConcurrentColdReadsShareOneFetch(t *testing.T) {
	var calls atomic.Int32
	c := NewClient("", sourceTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch req.URL.String() {
		case registryURL:
			return sourceResponse(200, testRegistry), nil
		case distURL:
			return sourceResponse(200, testDist("2.0.0", "tgz/data.tgz", testSRI("archive"))), nil
		}
		t.Errorf("unexpected request %s", req.URL)
		return nil, errDenied
	}))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			cat := c.Catalog(t.Context(), testCommunitySource(), false)
			if cat.Stale || len(cat.Entries) != 1 || cat.Entries[0].Latest != "2.0.0" {
				t.Errorf("concurrent catalog = %+v", cat)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("cold readers caused %d requests", calls.Load())
	}
}
