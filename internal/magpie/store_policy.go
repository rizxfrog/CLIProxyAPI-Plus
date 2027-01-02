package magpie

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"gopkg.in/yaml.v3"
)

// Store authority comes from local policy or built-in reviews enabled at startup. A registry, a package
// manifest and the remotely editable runtime configuration cannot grant code
// execution. Each installation is isolated in a separate worker group.
type storePolicy struct {
	Root            string         `yaml:"root"`
	Sources         []store.Source `yaml:"sources"`
	Grants          []StoreGrant   `yaml:"grants"`
	ManagedProfiles *[]string      `yaml:"managed-profiles,omitempty"`
	profiles        []managedProfile
}

type StoreGrant struct {
	Instance  string                       `yaml:"instance" json:"instance"`
	Source    string                       `yaml:"source" json:"source"`
	Package   string                       `yaml:"package" json:"package"`
	Providers map[string]string            `yaml:"providers" json:"providers"`
	Digests   []string                     `yaml:"digests" json:"-"`
	Accounts  bool                         `yaml:"accounts" json:"-"`
	Origins   []string                     `yaml:"origins" json:"-"`
	Execution map[string]executionApproval `yaml:"execution" json:"-"`
}

func (g StoreGrant) approved(r Release) approval {
	return approval{Package: r.Digest, Version: r.Version, SHA256: r.Digest, Group: "store:" + g.Instance, Providers: g.Providers, Accounts: g.Accounts, Origins: g.Origins, Execution: g.Execution}
}

func (g StoreGrant) permissions() []string {
	out := []string{"trusted_code", "catalog"}
	if g.Accounts {
		out = append(out, "accounts")
	}
	for _, origin := range g.Origins {
		out = append(out, "origin:"+origin)
	}
	for js, x := range g.Execution {
		for model, format := range x.Models {
			out = append(out, fmt.Sprintf("model:%s:%s:%s", js, format, model))
		}
		for _, target := range x.Targets {
			out = append(out, "target:"+js+":"+target)
		}
		for _, control := range x.Controls {
			out = append(out, "control:"+js+":"+control)
		}
		if x.Writeback {
			out = append(out, "writeback:"+js)
		}
	}
	slices.Sort(out)
	return out
}

func (p *storePolicy) validate(policy *policy) error {
	if !cleanAbsolute(p.Root) || p.Root == policy.PackageRoot || len(p.Sources) > 32 || len(p.Grants) > 512 {
		return errors.New("invalid Magpie store policy")
	}
	ids := make(map[string]bool)
	for _, s := range p.Sources {
		if !policyID.MatchString(s.ID) || ids[s.ID] || s.Validate() != nil {
			return errors.New("invalid or duplicate Magpie source")
		}
		ids[s.ID] = true
	}
	seen := make(map[[3]string]bool)
	for _, g := range p.Grants {
		s, ok := p.source(g.Source)
		key := [3]string{g.Instance, g.Source, g.Package}
		_, local := policy.Instances[g.Instance]
		if !ok || local || seen[key] || !policyID.MatchString(g.Instance) || !store.ValidPackage(g.Package) || len(g.Providers) == 0 || (s.Type != "community" && s.Package != g.Package) || validateRights(g.Instance, g.approved(Release{})) != nil {
			return errors.New("invalid Magpie store grant")
		}
		seen[key] = true
		if s.Type != "community" && len(g.Providers) != len(s.Providers) {
			return errors.New("source provider set does not match grant")
		}
		for _, js := range s.Providers {
			if g.Providers[js] == "" {
				return errors.New("unmapped store source provider")
			}
		}
		for _, x := range g.Execution {
			for _, targets := range [][]string{x.Targets, x.Controls} {
				for _, target := range targets {
					if strings.Contains(target, "?") {
						return errors.New("store endpoints cannot contain a query string")
					}
				}
			}
		}
		for _, digest := range g.Digests {
			if !policyDigest.MatchString(digest) {
				return errors.New("invalid store tree digest")
			}
		}
		for js, target := range g.Providers {
			if !strings.HasPrefix(target, "magpie-") || !pluginhost.ValidatePluginID(g.logicalID(js)) {
				return errors.New("invalid store provider mapping")
			}
		}
	}
	return nil
}

func (g StoreGrant) logicalID(js string) string {
	return (instance{id: g.Instance, approved: approval{Providers: g.Providers}}).logicalID(js)
}

func (p *storePolicy) source(id string) (store.Source, bool) {
	for _, s := range p.Sources {
		if s.ID == id {
			return s, true
		}
	}
	return store.Source{}, false
}

func (p *storePolicy) grant(id, source, name string) (StoreGrant, bool) {
	for _, g := range p.Grants {
		if g.Instance == id && g.Source == source && g.Package == name {
			return g, true
		}
	}
	return StoreGrant{}, false
}

// Freeze provenance separately from the download digest: reusing a source
// label for another repository must not silently inherit the old approval.
func storeIdentity(v any) string {
	data, err := yaml.Marshal(v)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (p *storePolicy) authorize(id string, r Release) (instance, bool) {
	g, ok := p.effectiveGrant(id, r)
	s, found := p.source(r.Source)
	if !ok || !found || !store.ValidVersion(r.Version) || r.SourceIdentity != storeIdentity(s) || !maps.Equal(g.Providers, r.Providers) || !slices.Equal(g.permissions(), r.Permissions) || r.Platform != storePlatform || r.CredentialFormat != 1 {
		return instance{}, false
	}
	a := g.approved(r)
	if r.Authorization != nil {
		profile := p.profile(r.Source, r.Package)
		a.profile = profile.ID
		a.providerOrigins = profile.ProviderOrigins
		a.operations = profile.Operations
		a.reserved = slices.Clone(profile.Reserved)
		for _, execution := range profile.Execution {
			a.reserved = append(a.reserved, execution.Targets...)
		}
		slices.Sort(a.reserved)
	}
	return instance{id: id, approved: a, storePackage: r.Package}, true
}

func IsStoreInstance(item config.PluginInstanceConfig) bool {
	var spec struct {
		Managed bool `yaml:"magpie-store"`
	}
	return item.ExternalRuntime() && item.Raw.Decode(&spec) == nil && spec.Managed
}

const storePlatform = runtime.GOOS + "/" + runtime.GOARCH

type Release struct {
	Source           string             `json:"source"`
	SourceIdentity   string             `json:"source_identity"`
	Package          string             `json:"package"`
	Version          string             `json:"version"`
	Origin           string             `json:"origin"`
	Commit           string             `json:"commit,omitempty"`
	Subdir           string             `json:"subdir,omitempty"`
	Integrity        string             `json:"integrity,omitempty"`
	Digest           string             `json:"digest"`
	Entry            string             `json:"entry"`
	License          string             `json:"license,omitempty"`
	Providers        map[string]string  `json:"providers"`
	Permissions      []string           `json:"permissions"`
	Dependencies     []store.Dependency `json:"dependencies"`
	Compatibility    string             `json:"compatibility"`
	Platform         string             `json:"platform"`
	CredentialFormat int                `json:"credential_format"`
	Authorization    *managedApproval   `json:"authorization,omitempty"`
}

type Installation struct {
	Instance string   `json:"instance"`
	Revision uint64   `json:"revision"`
	Current  Release  `json:"current"`
	Previous *Release `json:"previous,omitempty"`
	Enabled  bool     `json:"enabled"`
	Ready    bool     `json:"ready"`
}

// Pins deliberately survive removal and history rotation. The global revision
// prevents an old plan or delete request matching a reinstalled instance.
type storeState struct {
	Revision      uint64                  `json:"revision"`
	Installations map[string]Installation `json:"installations"`
	Pins          map[string]string       `json:"pins"`
	Seal          string                  `json:"seal,omitempty" yaml:"-"`
}

func (r Release) pinKey() string         { return r.Source + ":" + r.Package + "@" + r.Version }
func (r Release) pin() string            { return r.Digest + ":" + r.Integrity + ":" + r.Commit }
func (p *storePolicy) artifacts() string { return filepath.Join(p.Root, "artifacts") }
func (p *storePolicy) lockPath() string  { return filepath.Join(p.Root, "installations.json") }

func privateDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && (runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0)
}

func (p *storePolicy) init() error {
	if !privateDir(p.Root) {
		return errStoreUnavailable
	}
	for _, dir := range []string{p.artifacts(), filepath.Join(p.Root, "cache"), filepath.Join(p.Root, "staging")} {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return errStoreUnavailable
		}
		if !privateDir(dir) {
			return errStoreUnavailable
		}
	}
	return nil
}

const maxLockBytes = 16 << 20

func (p *storePolicy) read() (*storeState, error) {
	if !privateDir(p.Root) || !privateDir(p.artifacts()) {
		return nil, errStoreUnavailable
	}
	path := p.lockPath()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return &storeState{Installations: make(map[string]Installation), Pins: make(map[string]string)}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxLockBytes {
		return nil, errStoreUnavailable
	}
	f, err := os.OpenFile(path, sourceFlags, 0)
	if err != nil {
		return nil, errStoreUnavailable
	}
	defer closeSource(f)
	opened, err := f.Stat()
	if err != nil || !sameSource(info, opened) || !validPackageEntry(f, opened) {
		return nil, errStoreUnavailable
	}
	var state storeState
	data, err := io.ReadAll(io.LimitReader(f, maxLockBytes+1))
	if err != nil || len(data) > maxLockBytes || json.Unmarshal(data, &state) != nil || state.Installations == nil || state.Pins == nil {
		return nil, errStoreUnavailable
	}
	if !p.verifySeal(&state) {
		return nil, errStoreUnavailable
	}
	for id, rec := range state.Installations {
		if !policyID.MatchString(id) || id != rec.Instance || rec.Revision == 0 || rec.Revision > state.Revision {
			return nil, errStoreUnavailable
		}
		for _, r := range []*Release{&rec.Current, rec.Previous} {
			if r != nil && (!policyDigest.MatchString(r.Digest) || state.Pins[r.pinKey()] != r.pin() || r.Authorization != nil && (r.Authorization.ApprovedAt == "" || r.Authorization.Actor == "")) {
				return nil, errStoreUnavailable
			}
		}
	}
	return &state, nil
}

func (p *storePolicy) save(state *storeState) error {
	if state.Seal != "" || len(p.profiles) != 0 {
		seal, err := p.stateSeal(state, state.Seal == "")
		if err != nil {
			return err
		}
		state.Seal = seal
	}
	data, err := json.Marshal(state)
	if err != nil || len(data) > maxLockBytes || misc.WriteFileAtomic(p.lockPath(), data, 0600) != nil {
		return errStoreUnavailable
	}
	return nil
}
