package magpie

import (
	"maps"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/magpie/store"
)

// These are release-time trust decisions, never parsed from the community
// registry. Versions sharing a profile must have identical reviewed rights.
type reviewedTree struct{ Version, Digest string }

type managedProfile struct {
	ID, Package     string
	Providers       map[string]string
	Accounts        bool
	Origins         []string
	ProviderOrigins map[string][]string
	Execution       map[string]executionApproval
	Reserved        []string
	Operations      []string
	Releases        []reviewedTree
}

func builtInProfiles() []managedProfile {
	return []managedProfile{zenFreeProfile(), loomyProfile(), devEcoProfile(), miniMaxProfile()}
}

func (m managedProfile) instance() string { return "js-" + m.ID }

func (m managedProfile) grant() StoreGrant {
	return StoreGrant{Instance: m.instance(), Source: communityID, Package: m.Package, Providers: m.Providers, Accounts: m.Accounts, Origins: m.Origins, Execution: m.Execution}
}

// A local grant takes precedence over automation, including an empty digest
// list. Never widen an existing explicit grant through a second instance.
func (p *storePolicy) attachProfiles(local map[string]approval, profiles []managedProfile) {
	s, ok := p.source(communityID)
	if !ok || s.Type != "community" {
		return
	}
	for _, profile := range profiles {
		if p.ManagedProfiles != nil && !slices.Contains(*p.ManagedProfiles, profile.ID) {
			continue
		}
		if _, used := local[profile.instance()]; used {
			continue
		}
		if slices.ContainsFunc(p.Grants, func(g StoreGrant) bool {
			return g.Instance == profile.instance() || g.Package == profile.Package && g.Source == communityID
		}) {
			continue
		}
		p.profiles = append(p.profiles, profile)
	}
}

func (p *storePolicy) profile(source, name string) *managedProfile {
	if source == communityID {
		for i := range p.profiles {
			if p.profiles[i].Package == name {
				return &p.profiles[i]
			}
		}
	}
	return nil
}

type profileInfo struct {
	Instance   string            `json:"instance"`
	Package    string            `json:"package"`
	Source     string            `json:"source"`
	Providers  map[string]string `json:"providers"`
	Versions   []string          `json:"versions"`
	Operations []string          `json:"operations"`
}

func (m managedProfile) info() profileInfo {
	i := profileInfo{Instance: m.instance(), Package: m.Package, Source: communityID, Providers: maps.Clone(m.Providers), Operations: slices.Clone(m.Operations)}
	for _, r := range m.Releases {
		i.Versions = append(i.Versions, r.Version)
	}
	return i
}

type managedApproval struct {
	Profile       string   `json:"profile"`
	ProfileDigest string   `json:"profile_digest"`
	Operations    []string `json:"operations"`
	ApprovedAt    string   `json:"approved_at,omitempty"`
	Actor         string   `json:"actor,omitempty"`
}

// Adding another version must not invalidate an installed release. Bind only
// this exact reviewed tree, its mapping and the complete operation policy.
func (m managedProfile) authorization(r Release) *managedApproval {
	if r.Package != m.Package || r.Source != communityID || (r.Origin != "npm" && r.Origin != "dist") {
		return nil
	}
	for _, tree := range m.Releases {
		if tree.Version == r.Version && tree.Digest == r.Digest {
			m.Releases = []reviewedTree{tree}
			// Bump the policy revision when host-side operation semantics change.
			digest := storeIdentity(struct {
				Revision int
				Profile  managedProfile
			}{1, m})
			return &managedApproval{Profile: m.ID, ProfileDigest: digest, Operations: slices.Clone(m.Operations)}
		}
	}
	return nil
}

// Never use the lock's operation list, targets or mapping as authority.
func (p *storePolicy) effectiveGrant(id string, r Release) (StoreGrant, bool) {
	a := r.Authorization
	if a == nil {
		g, ok := p.grant(id, r.Source, r.Package)
		return g, ok && slices.Contains(g.Digests, r.Digest)
	}
	m := p.profile(r.Source, r.Package)
	if m == nil || id != m.instance() {
		return StoreGrant{}, false
	}
	want := m.authorization(r)
	if want == nil || want.Profile != a.Profile || want.ProfileDigest == "" || want.ProfileDigest != a.ProfileDigest || !slices.Equal(want.Operations, a.Operations) {
		return StoreGrant{}, false
	}
	return m.grant(), true
}

// Resolve before downloading. Only a provider in the built-in community
// source can be inspected without a grant, and it receives no approval.
func (s *PluginStore) selection(p *storePolicy, req *StoreRequest) (StoreGrant, *managedProfile, error) {
	if req.Action == "rollback" {
		return StoreGrant{}, nil, nil
	}
	if req.Action != "install" && req.Action != "pin" && req.Action != "update" || !store.ValidVersion(req.Version) || !store.ValidPackage(req.Package) {
		return StoreGrant{}, nil, errStoreInvalid
	}
	if req.Instance != "" {
		if g, ok := p.grant(req.Instance, req.Source, req.Package); ok {
			return g, nil, nil
		}
	}
	src, ok := p.source(req.Source)
	if s.managed == nil || !ok || src.Type != "community" || src.ID != communityID {
		return StoreGrant{}, nil, errStoreDenied
	}
	if m := p.profile(req.Source, req.Package); m != nil {
		if req.Action == "install" && req.Instance == "" {
			req.Instance = m.instance()
		}
		if req.Instance != m.instance() {
			return StoreGrant{}, nil, errStoreDenied
		}
		return m.grant(), m, nil
	}
	if req.Action != "install" || req.Instance != "" {
		return StoreGrant{}, nil, errStoreDenied
	}
	return StoreGrant{}, nil, nil
}
