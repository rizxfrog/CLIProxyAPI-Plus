package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"golang.org/x/sync/errgroup"
)

const (
	registryURL  = communityBase + "/main/registry.json"
	distURL      = distBase + "index.json"
	catalogTTL   = time.Hour
	catalogLimit = 2 << 20
	indexLimit   = 16 << 20
)

type distPin struct {
	File      string `json:"file"`
	Integrity string `json:"integrity"`
}

type distPackage struct {
	Latest   string             `json:"latest"`
	Versions map[string]distPin `json:"versions"`
}

// Cache only the projected discovery fields and distribution pins. Never
// persist raw manifests, private repository responses or signed asset URLs.
type catalogSnapshot struct {
	Catalog
	ETag     string                 `json:"etag,omitempty"`
	DistETag string                 `json:"dist_etag,omitempty"`
	Dist     map[string]distPackage `json:"dist,omitempty"`
}

func (r catalogSnapshot) fresh(now time.Time) bool {
	age := now.Sub(r.CheckedAt)
	return !r.Stale && !r.CheckedAt.IsZero() && age >= 0 && age < catalogTTL
}

func (r catalogSnapshot) result() Catalog {
	out := r.Catalog
	out.Entries = slices.Clone(r.Entries)
	for i := range out.Entries {
		out.Entries[i].Summary = maps.Clone(out.Entries[i].Summary)
		out.Entries[i].Providers = slices.Clone(out.Entries[i].Providers)
	}
	return out
}

type catalogSlot struct {
	gate     chan struct{}
	filename string
	snapshot catalogSnapshot
}

func (c *Client) acquire(ctx context.Context, s Source) (*catalogSlot, error) {
	// The private selector and path are excluded by Source.MarshalJSON tags.
	// Bind them to the key, without storing either (or the token) on disk.
	config, _ := json.Marshal(s)
	h := sha256.New()
	h.Write(config)
	h.Write([]byte{0})
	h.Write([]byte(s.Path))
	h.Write([]byte{0})
	h.Write([]byte(s.TokenEnv))
	key := hex.EncodeToString(h.Sum(nil))
	v, ok := c.catalogs.Load(key)
	if !ok {
		entry := &catalogSlot{gate: make(chan struct{}, 1)}
		if c.cacheRoot != "" {
			entry.filename = filepath.Join(c.cacheRoot, key+".json")
			var cached catalogSnapshot
			data, err := readSourceFile(entry.filename, indexLimit+catalogLimit)
			if err == nil && json.Unmarshal(data, &cached) == nil && len(cached.Entries) > 0 && !cached.CheckedAt.IsZero() && !cached.CheckedAt.After(c.now()) {
				entry.snapshot = cached
			}
		}
		v, _ = c.catalogs.LoadOrStore(key, entry)
	}
	slot := v.(*catalogSlot)
	select {
	case slot.gate <- struct{}{}:
		return slot, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (slot *catalogSlot) release() { <-slot.gate }

// A cache write failure cannot invalidate a successfully checked catalog. A
// crash during replacement leaves the previous complete snapshot available.
func (slot *catalogSlot) save(snapshot catalogSnapshot) {
	slot.snapshot = snapshot
	if slot.filename == "" {
		return
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(slot.filename), ".catalog-*")
	if err != nil {
		return
	}
	_, errWrite := f.Write(data)
	errClose := f.Close()
	if errWrite != nil || errClose != nil || os.Rename(f.Name(), slot.filename) != nil {
		_ = os.Remove(f.Name())
	}
}

// Catalog serializes refreshes per source, not across unrelated stores. A bad
// refresh is not a delisting and never advances the last successful check.
func (c *Client) Catalog(ctx context.Context, s Source, refresh bool) Catalog {
	if err := s.Validate(); err != nil {
		return Catalog{Stale: true, Error: err.Error()}
	}
	slot, err := c.acquire(ctx, s)
	if err != nil {
		return Catalog{Stale: true, Error: err.Error()}
	}
	defer slot.release()
	old := slot.snapshot
	if !refresh && old.fresh(c.now()) {
		return old.result()
	}
	var next catalogSnapshot
	if s.Type == "community" {
		next, err = c.communityCatalog(ctx, old)
	} else {
		next, err = c.packageCatalog(ctx, s, old)
	}
	if err != nil {
		if len(old.Entries) != 0 {
			next = old
		}
		next.Stale = true
		next.Error = err.Error()
		if ctx.Err() == nil && !old.Stale && !old.CheckedAt.IsZero() {
			slot.save(next)
		}
		return next.result()
	}
	next.CheckedAt = c.now().UTC()
	next.Stale, next.Error = false, ""
	slot.save(next)
	return next.result()
}

func (c *Client) registry(ctx context.Context, old catalogSnapshot) ([]Entry, string, error) {
	data, etag, err := c.get(ctx, sourceRequest{address: registryURL, limit: catalogLimit, etag: old.ETag})
	if err != nil {
		return nil, "", err
	}
	if data == nil {
		return slices.Clone(old.Entries), etag, nil
	}
	var registry struct {
		Version int     `json:"version"`
		Plugins []Entry `json:"plugins"`
	}
	if json.Unmarshal(data, &registry) != nil || registry.Version > 1 || len(registry.Plugins) == 0 || len(registry.Plugins) > 2048 {
		return nil, "", errSourceMetadata
	}
	seen := make(map[string]bool, len(registry.Plugins))
	for i := range registry.Plugins {
		entry := &registry.Plugins[i]
		if !ValidPackage(entry.Package) || seen[entry.Package] || !validLabels(entry.Providers) {
			return nil, "", errSourceMetadata
		}
		seen[entry.Package] = true
		entry.Latest = "" // The discovery registry is not a version index.
		if entry.Name == "" {
			entry.Name = entry.Package
		}
		if entry.Kind == "" {
			entry.Kind = "provider"
		}
		for locale := range entry.Summary {
			if locale != "en" && locale != "zh" {
				delete(entry.Summary, locale)
			}
		}
	}
	return registry.Plugins, etag, nil
}

// Resolution needs membership even when there is no warm catalog. In that
// case check only the registry: inability to fetch the separate dist index
// must not block an exact npm install or cause speculative fallback downloads.
func (c *Client) communityMember(ctx context.Context, s Source, name string) (catalogSnapshot, error) {
	slot, err := c.acquire(ctx, s)
	if err != nil {
		return catalogSnapshot{}, err
	}
	cached := slot.snapshot
	slot.release()
	entries := cached.Entries
	if !cached.fresh(c.now()) {
		entries, _, err = c.registry(ctx, cached)
		if err != nil {
			return catalogSnapshot{}, err
		}
	}
	for _, entry := range entries {
		if entry.Package == name && entry.Kind == "provider" {
			return cached, nil
		}
	}
	return catalogSnapshot{}, errDenied
}

func (c *Client) distIndex(ctx context.Context, etag string, previous map[string]distPackage) (map[string]distPackage, string, error) {
	data, tag, err := c.get(ctx, sourceRequest{address: distURL, limit: indexLimit, etag: etag})
	if err != nil {
		return nil, "", err
	}
	if data == nil {
		return previous, tag, nil
	}
	var index struct {
		Version  int                    `json:"version"`
		Packages map[string]distPackage `json:"packages"`
	}
	if json.Unmarshal(data, &index) != nil || index.Version > 1 || index.Packages == nil {
		return nil, "", errSourceMetadata
	}
	for name, pkg := range index.Packages {
		if !strings.HasPrefix(name, communityScope) || !ValidPackage(name) {
			delete(index.Packages, name)
			continue
		}
		if pkg.Latest != "" && !ValidVersion(pkg.Latest) {
			return nil, "", errSourceMetadata
		}
		for version, pin := range pkg.Versions {
			if !ValidVersion(version) || !distFile.MatchString(pin.File) {
				return nil, "", errSourceMetadata
			}
			if prior, found := previous[name].Versions[version]; !validIntegrity(pin.Integrity) || (found && prior.Integrity != pin.Integrity) {
				return nil, "", errIntegrity
			}
		}
	}
	return index.Packages, tag, nil
}

func (c *Client) communityCatalog(ctx context.Context, old catalogSnapshot) (catalogSnapshot, error) {
	entries, tag, err := c.registry(ctx, old)
	if err != nil {
		return catalogSnapshot{}, err
	}
	next := catalogSnapshot{Catalog: Catalog{Entries: entries}, ETag: tag}
	if slices.ContainsFunc(entries, func(entry Entry) bool { return strings.HasPrefix(entry.Package, communityScope) }) {
		next.Dist, next.DistETag, err = c.distIndex(ctx, old.DistETag, old.Dist)
		if err != nil && (len(old.Dist) > 0 || (err != errNotFound && err != errUnavailable)) {
			return next, err
		}
	}
	// Most refreshes need just two conditional reads. Only packages absent
	// from dist need an npm lookup. Bound fan-out if the index is unavailable.
	group, lookupCtx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for i := range entries {
		entry := &entries[i]
		entry.Latest = next.Dist[entry.Package].Latest
		if entry.Latest != "" || lookupCtx.Err() != nil {
			continue
		}
		group.Go(func() error {
			meta, errLookup := c.npmMetadata(lookupCtx, entry.Package, "latest")
			if errLookup == errNotFound {
				return nil
			}
			if errLookup == nil {
				entry.Latest = meta.Version
			}
			return errLookup
		})
	}
	if errWait := group.Wait(); errWait != nil {
		return next, errWait
	}
	return next, ctx.Err()
}

func (c *Client) packageCatalog(ctx context.Context, s Source, old catalogSnapshot) (catalogSnapshot, error) {
	var data []byte
	var tag, version string
	var err error
	if s.Type == "github" {
		address := githubBase + s.Repository + "/contents/" + path.Join(s.Subdir, "package.json") + "?ref=" + url.QueryEscape(s.Ref)
		data, tag, err = c.get(ctx, sourceRequest{address: address, limit: maxMetadataBytes, github: &s, etag: old.ETag, raw: true})
		if err == nil && data == nil {
			return old, nil
		}
	} else {
		local, errLocal := localDownload(s)
		if errLocal != nil {
			return catalogSnapshot{}, errLocal
		}
		if local.Directory != "" {
			data, err = readSourceFile(filepath.Join(local.Directory, "package.json"), maxMetadataBytes)
		} else {
			version, err = archiveVersion(ctx, local.Data, s.Package)
			if err != nil {
				return catalogSnapshot{}, errSourceMetadata
			}
		}
	}
	if err != nil {
		return catalogSnapshot{}, err
	}
	if data != nil {
		manifest, errManifest := parseMetadata(data)
		if errManifest != nil || manifest["name"].Str != s.Package {
			return catalogSnapshot{}, errSourceMetadata
		}
		version = strings.Clone(manifest["version"].Str)
	}
	if !ValidVersion(version) {
		return catalogSnapshot{}, errSourceMetadata
	}
	entry := Entry{Package: s.Package, Name: s.Package, Latest: version, Kind: "provider", Providers: slices.Clone(s.Providers)}
	return catalogSnapshot{Catalog: Catalog{Entries: []Entry{entry}}, ETag: tag}, nil
}
