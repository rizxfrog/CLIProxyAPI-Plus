package store

import (
	"context"
	"crypto/sha512"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/regexp"
)

const (
	communityRepo  = "magpie-community/plugins"
	communityScope = "@magpie-community/"
	communityBase  = "https://raw.githubusercontent.com/" + communityRepo
	distBase       = communityBase + "/dist/"
	npmBase        = "https://registry.npmjs.org/"
	githubBase     = "https://api.github.com/repos/"
)

// Only these errors cross the source boundary. Network, filesystem and parsing
// errors may contain signed URLs, local paths or even credential material.
var (
	errSource         = errors.New("invalid_source")
	errDenied         = errors.New("source_denied")
	errUnavailable    = errors.New("source_unavailable")
	errNotFound       = errors.New("package_not_found")
	errSourceMetadata = errors.New("invalid_metadata")
	errIntegrity      = errors.New("integrity_mismatch")
	errSourceSize     = errors.New("source_too_large")

	sourceLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	repoPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_.-]{1,100}$`)
	gitPath     = regexp.MustCompile(`^[a-zA-Z0-9_@.+/-]+$`)
	gitCommit   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	envPattern  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)
	distFile    = regexp.MustCompile(`^tgz/[a-zA-Z0-9._-]+\.tgz$`)
)

func validLabels(labels []string) bool {
	if len(labels) > 128 {
		return false
	}
	for i, label := range labels {
		if !sourceLabel.MatchString(label) || slices.Contains(labels[:i], label) {
			return false
		}
	}
	return true
}

func validGitPath(value string) bool {
	return len(value) <= 512 && fs.ValidPath(value) && value != "." && gitPath.MatchString(value)
}

// Validate checks deployment settings without reading credentials or requiring
// a mounted offline source at startup.
func (s Source) Validate() error {
	if !sourceLabel.MatchString(s.ID) {
		return errSource
	}
	if s.Type == "community" {
		if (s.Repository != "" && s.Repository != communityRepo) || (s.Ref != "" && s.Ref != "main") ||
			s.Subdir != "" || s.TokenEnv != "" || s.Path != "" || s.Package != "" || len(s.Providers) != 0 {
			return errSource
		}
		return nil
	}
	if !ValidPackage(s.Package) || len(s.Providers) == 0 || !validLabels(s.Providers) {
		return errSource
	}
	switch s.Type {
	case "github":
		if s.Path != "" || !repoPattern.MatchString(s.Repository) || !fs.ValidPath(s.Repository) ||
			!validGitPath(s.Ref) || strings.Contains(s.Ref, "..") || strings.HasSuffix(s.Ref, ".") ||
			(s.Subdir != "" && !validGitPath(s.Subdir)) || (s.TokenEnv != "" && !envPattern.MatchString(s.TokenEnv)) {
			return errSource
		}
	case "local":
		if s.Repository != "" || s.Ref != "" || s.Subdir != "" || s.TokenEnv != "" ||
			!filepath.IsAbs(s.Path) || filepath.Clean(s.Path) != s.Path || filepath.Dir(s.Path) == s.Path || strings.ContainsAny(s.Path, "\x00\r\n") {
			return errSource
		}
	default:
		return errSource
	}
	return nil
}

type Client struct {
	cacheRoot string
	transport http.RoundTripper
	now       func() time.Time
	catalogs  sync.Map // source fingerprint -> *catalogSlot
}

func NewClient(cacheRoot string, transport http.RoundTripper) *Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &Client{cacheRoot: cacheRoot, transport: transport, now: time.Now}
}

type sourceRequest struct {
	address string
	limit   int64
	etag    string
	github  *Source
	commit  string // only GitHub tarballs may redirect
	raw     bool
}

// RoundTrip deliberately bypasses automatic redirect and Referer handling.
// No authenticated request may leave the configured GitHub repository.
func (c *Client) get(ctx context.Context, q sourceRequest) ([]byte, string, error) {
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.address, nil)
	if err != nil {
		return nil, "", errSourceMetadata
	}
	var token string
	if q.github != nil {
		if !strings.HasPrefix(q.address, githubBase+q.github.Repository+"/") {
			return nil, "", errDenied
		}
		if q.github.TokenEnv != "" {
			token = os.Getenv(q.github.TokenEnv)
			if token == "" || strings.ContainsAny(token, " \t\r\n\x00") {
				return nil, "", errDenied
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if q.raw {
			req.Header.Set("Accept", "application/vnd.github.raw+json")
		}
	}
	if q.etag != "" {
		req.Header.Set("If-None-Match", q.etag)
	}
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		var invalidCert *tls.CertificateVerificationError
		if errors.As(err, &invalidCert) {
			return nil, "", errDenied
		}
		return nil, "", errUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		if q.etag != "" {
			return nil, q.etag, nil
		}
		return nil, "", errSourceMetadata
	case http.StatusFound:
		if q.github == nil || q.commit == "" {
			return nil, "", errDenied
		}
		target, errURL := url.Parse(resp.Header.Get("Location"))
		if errURL != nil || target.Scheme != "https" || target.Host != "codeload.github.com" || target.User != nil || target.Fragment != "" ||
			!strings.EqualFold(target.EscapedPath(), "/"+q.github.Repository+"/legacy.tar.gz/"+q.commit) {
			return nil, "", errDenied
		}
		// GitHub signs private repository downloads in the query string.
		// Use the URL once, with neither the API token nor a redirect budget.
		return c.get(ctx, sourceRequest{address: target.String(), limit: q.limit})
	case http.StatusNotFound:
		return nil, "", errNotFound
	default:
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests {
			return nil, "", errUnavailable
		}
		return nil, "", errDenied
	}
	if resp.ContentLength > q.limit {
		return nil, "", errSourceSize
	}
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, q.limit+1))
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if errRead != nil || len(data) == 0 {
		return nil, "", errSourceMetadata
	}
	if int64(len(data)) > q.limit {
		return nil, "", errSourceSize
	}
	etag := resp.Header.Get("ETag")
	if len(etag) > 256 || strings.ContainsAny(etag, "\r\n\x00") || (token != "" && strings.Contains(etag, token)) {
		etag = ""
	}
	return data, etag, nil
}

func validIntegrity(value string) bool {
	encoded, ok := strings.CutPrefix(value, "sha512-")
	if !ok || len(encoded) != base64.StdEncoding.EncodedLen(sha512.Size) {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	return err == nil && len(decoded) == sha512.Size && base64.StdEncoding.EncodeToString(decoded) == encoded
}

func archiveIntegrity(data []byte) string {
	digest := sha512.Sum512(data)
	return "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
}

func (c *Client) verified(ctx context.Context, address, integrity string) ([]byte, error) {
	if !validIntegrity(integrity) {
		return nil, errIntegrity
	}
	data, _, err := c.get(ctx, sourceRequest{address: address, limit: MaxArchiveBytes})
	if err != nil {
		return nil, err
	}
	if archiveIntegrity(data) != integrity {
		return nil, errIntegrity
	}
	return data, nil
}

func npmArchive(name, version string) string {
	return npmBase + name + "/-/" + path.Base(name) + "-" + version + ".tgz"
}

// Dependency never follows a URL from a lockfile. Its coordinates and SHA-512
// are sufficient to retrieve the exact bytes from the public npm registry.
func (c *Client) Dependency(ctx context.Context, d Dependency) ([]byte, error) {
	if !ValidPackage(d.Package) || !ValidVersion(d.Version) {
		return nil, errSourceMetadata
	}
	return c.verified(ctx, npmArchive(d.Package, d.Version), d.Integrity)
}

func (c *Client) npmMetadata(ctx context.Context, name, version string) (Dependency, error) {
	address := npmBase + url.PathEscape(name) + "/" + version
	data, _, err := c.get(ctx, sourceRequest{address: address, limit: maxMetadataBytes})
	if err != nil {
		return Dependency{}, err
	}
	meta, err := parseMetadata(data)
	resolved := meta["version"].Str
	if err != nil || meta["name"].Str != name || !ValidVersion(resolved) || (version != "latest" && resolved != version) {
		return Dependency{}, errSourceMetadata
	}
	dep := Dependency{Package: name, Version: strings.Clone(resolved)}
	if version != "latest" {
		dist, errDist := fieldsOf(meta["dist"])
		if errDist != nil || dist["tarball"].Str != npmArchive(name, version) {
			return Dependency{}, errSourceMetadata
		}
		dep.Integrity = strings.Clone(dist["integrity"].Str)
	}
	return dep, nil
}

func (c *Client) resolveCommunity(ctx context.Context, s Source, name, version string) (Download, error) {
	cached, err := c.communityMember(ctx, s, name)
	if err != nil {
		return Download{}, err
	}
	meta, err := c.npmMetadata(ctx, name, version)
	if err == nil {
		data, errFetch := c.Dependency(ctx, meta)
		if errFetch != nil {
			return Download{}, errFetch
		}
		return Download{Origin: "npm", Integrity: meta.Integrity, Data: data}, nil
	}
	// Once npm supplied a version, errors (including a broken tarball or an
	// invalid digest) cannot change its authority. No tags or range resolution.
	if (err != errNotFound && err != errUnavailable) || !strings.HasPrefix(name, communityScope) {
		return Download{}, err
	}
	pin, ok := cached.Dist[name].Versions[version]
	if !ok || !cached.fresh(c.now()) {
		index, _, errIndex := c.distIndex(ctx, "", cached.Dist)
		if errIndex != nil {
			return Download{}, errIndex
		}
		pin, ok = index[name].Versions[version]
	}
	if !ok {
		return Download{}, errNotFound
	}
	if !distFile.MatchString(pin.File) {
		return Download{}, errSourceMetadata
	}
	data, errFetch := c.verified(ctx, distBase+pin.File, pin.Integrity)
	if errFetch != nil {
		return Download{}, errFetch
	}
	return Download{Origin: "dist", Integrity: pin.Integrity, Data: data}, nil
}

func (c *Client) resolveGitHub(ctx context.Context, s Source) (Download, error) {
	base := githubBase + s.Repository + "/"
	data, _, err := c.get(ctx, sourceRequest{address: base + "commits/" + url.PathEscape(s.Ref), github: &s, limit: 4 << 20})
	if err != nil {
		return Download{}, err
	}
	meta, err := parseMetadata(data)
	commit := strings.Clone(meta["sha"].Str)
	if err != nil || !gitCommit.MatchString(commit) || (gitCommit.MatchString(s.Ref) && s.Ref != commit) {
		return Download{}, errSourceMetadata
	}
	archive, _, err := c.get(ctx, sourceRequest{address: base + "tarball/" + commit, github: &s, commit: commit, limit: MaxArchiveBytes})
	if err != nil {
		return Download{}, err
	}
	return Download{Origin: "github", Commit: commit, Subdir: s.Subdir, Integrity: archiveIntegrity(archive), Data: archive}, nil
}

// readSourceFile rejects links and concurrent replacement even when reading
// only metadata. The deployment, not an API parameter, chooses the root.
func readSourceFile(filename string, limit int64) ([]byte, error) {
	before, err := os.Lstat(filename)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errUnavailable
	}
	if before.Size() > limit {
		return nil, errSourceSize
	}
	f, err := os.Open(filename)
	if err != nil {
		return nil, errUnavailable
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, errUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(f, before.Size()+1))
	after, errStat := os.Lstat(filename)
	if err != nil || errStat != nil || !os.SameFile(before, after) || int64(len(data)) != before.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, errUnavailable
	}
	return data, nil
}

func localDownload(s Source) (Download, error) {
	info, err := os.Lstat(s.Path)
	if err != nil {
		return Download{}, errUnavailable
	}
	if info.IsDir() {
		return Download{Origin: "local", Directory: s.Path}, nil
	}
	if !info.Mode().IsRegular() || filepath.Ext(s.Path) != ".tgz" {
		return Download{}, errSource
	}
	data, err := readSourceFile(s.Path, MaxArchiveBytes)
	if err != nil {
		return Download{}, err
	}
	return Download{Origin: "local", Integrity: archiveIntegrity(data), Data: data}, nil
}

// Resolve selects immutable bytes. Materialize still has to validate the
// actual package name and version, including GitHub and offline snapshots.
func (c *Client) Resolve(ctx context.Context, s Source, name, version string) (Download, error) {
	if err := s.Validate(); err != nil || !ValidPackage(name) || !ValidVersion(version) {
		return Download{}, errSource
	}
	if ctx.Err() != nil {
		return Download{}, ctx.Err()
	}
	if s.Type == "community" {
		return c.resolveCommunity(ctx, s, name, version)
	}
	if name != s.Package {
		return Download{}, errDenied
	}
	if s.Type == "github" {
		return c.resolveGitHub(ctx, s)
	}
	return localDownload(s)
}
