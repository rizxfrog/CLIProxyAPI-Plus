package store

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

const maxLockedPackages = 128

var errLock = errors.New("invalid or incomplete Magpie dependency lock")

type requirement struct {
	kind string
	name string
}

type requirements map[requirement]string

type lockedPackage struct {
	dep    Dependency
	parent string
	needs  requirements
}

// Dev dependencies are never installed. Every runtime edge, including peers
// and optional dependencies, must be accounted for by the pinned graph.
func runtimeRequirements(meta metadataFields) (requirements, error) {
	for _, key := range [...]string{"bundledDependencies", "bundleDependencies"} {
		if value, ok := meta[key]; ok && value.Type != ojson.False && !(value.IsArray() && !value.Get("0").Exists()) {
			return nil, errLock
		}
	}
	var needs requirements
	for _, kind := range [...]string{"dependencies", "peerDependencies", "optionalDependencies"} {
		value, ok := meta[kind]
		if !ok {
			continue
		}
		fields, err := fieldsOf(value)
		if err != nil || len(fields) > maxLockedPackages {
			return nil, errLock
		}
		for name, spec := range fields {
			if !ValidPackage(name) || !validMemberPath(name) || spec.Type != ojson.String || spec.Str == "" {
				return nil, errLock
			}
			if needs == nil {
				needs = make(requirements)
			}
			needs[requirement{kind, name}] = spec.Str
		}
	}
	return needs, nil
}

// A manifest may use a caret or tilde on a complete release, but only a
// concrete matching lock version ever reaches the registry. Fail closed for
// unsupported ranges, aliases, URL, file, workspace, tag and git specifiers.
func satisfiesLock(spec, version string) bool {
	if spec == version {
		return true
	}
	if len(spec) < 2 || (spec[0] != '^' && spec[0] != '~') || !ValidVersion(spec[1:]) ||
		strings.ContainsAny(spec, "+-") || strings.ContainsAny(version, "+-") {
		return false
	}
	want, got := strings.Split(spec[1:], "."), strings.Split(version, ".")
	// The major is always fixed. Tilde also fixes the minor; caret fixes
	// all leading zeros and the first non-zero component.
	fixed := 1
	if spec[0] == '~' {
		fixed = 2
	} else if want[0] == "0" {
		fixed = 2
		if want[1] == "0" {
			fixed = 3
		}
	}
	if !slices.Equal(want[:fixed], got[:fixed]) {
		return false
	}
	for i := fixed; i < len(want); i++ {
		lo, errLo := strconv.ParseUint(want[i], 10, 64)
		hi, errHi := strconv.ParseUint(got[i], 10, 64)
		if errLo != nil || errHi != nil {
			return false
		}
		if lo != hi {
			return hi > lo
		}
	}
	return true
}

func (s *artifactStage) dependencies(ctx context.Context, manifest metadataFields, fetch func(context.Context, Dependency) ([]byte, error)) ([]Dependency, error) {
	needs, err := runtimeRequirements(manifest)
	if err != nil {
		return nil, err
	}
	lockfile := "package-lock.json"
	if s.files["npm-shrinkwrap.json"] {
		if s.files[lockfile] {
			return nil, errLock
		}
		lockfile = "npm-shrinkwrap.json"
	}
	if !s.files[lockfile] && len(needs) == 0 {
		return nil, nil
	}
	lock, err := s.metadata(lockfile)
	if err != nil {
		return nil, errLock
	}
	graph, err := dependencyGraph(lock, manifest, needs)
	if err != nil {
		return nil, err
	}
	if len(graph) > 1 && fetch == nil {
		return nil, errors.New("Magpie package requires online dependencies")
	}
	// Lexical order installs parents before children and produces stable
	// approval data even for graphs with cycles or shared dependencies.
	pinned := make([]Dependency, 0, len(graph)-1)
	for _, dir := range slices.Sorted(maps.Keys(graph)) {
		if dir == "" {
			continue
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		node := graph[dir]
		data, errFetch := fetch(ctx, node.dep)
		if errFetch != nil {
			return nil, errFetch
		}
		if _, err = s.unpack(ctx, Download{Origin: "npm", Data: data, Integrity: node.dep.Integrity}, dir); err != nil {
			return nil, err
		}
		meta, errMeta := s.metadata(dir + "/package.json")
		if errMeta != nil || meta["name"].Str != node.dep.Package || meta["version"].Str != node.dep.Version {
			return nil, errLock
		}
		actual, errNeeds := runtimeRequirements(meta)
		if errNeeds != nil || !maps.Equal(actual, node.needs) {
			return nil, errLock
		}
		pinned = append(pinned, node.dep)
	}
	return pinned, nil
}

// npm v2/v3 packages records describe the physical node_modules layout. Never
// treat an arbitrary lock key as a path or use resolved as a download URL.
func dependencyGraph(lock, manifest metadataFields, needs requirements) (map[string]lockedPackage, error) {
	identity := func(meta metadataFields) bool {
		return meta["name"].Str == manifest["name"].Str && meta["version"].Str == manifest["version"].Str
	}
	if v := lock["lockfileVersion"].Raw; (v != "2" && v != "3") || !identity(lock) {
		return nil, errLock
	}
	packages, err := fieldsOf(lock["packages"])
	if err != nil {
		return nil, errLock
	}
	root, err := fieldsOf(packages[""])
	if err != nil || !identity(root) {
		return nil, errLock
	}
	declared, err := runtimeRequirements(root)
	if err != nil || !maps.Equal(needs, declared) {
		return nil, errLock
	}
	graph := map[string]lockedPackage{"": {needs: needs}}
	digests := make(map[string]string)
	for dir, record := range packages {
		if dir == "" {
			continue
		}
		meta, errRecord := fieldsOf(record)
		if errRecord != nil || !strings.HasPrefix(dir, "node_modules/") || len(dir) > 4096 || strings.Count(dir, "/") >= maxArtifactDepth-1 {
			return nil, errLock
		}
		parent, name := "", strings.TrimPrefix(dir, "node_modules/")
		if i := strings.LastIndex(dir, "/node_modules/"); i >= 0 {
			parent, name = dir[:i], dir[i+len("/node_modules/"):]
		}
		if _, ok := packages[parent]; !ok || !ValidPackage(name) || !validMemberPath(name) {
			return nil, errLock
		}
		for _, key := range [...]string{"link", "inBundle"} {
			if flag, ok := meta[key]; ok && flag.Type != ojson.False {
				return nil, errLock
			}
		}
		if dev, ok := meta["dev"]; ok {
			if dev.Type == ojson.True {
				continue
			}
			if dev.Type != ojson.False {
				return nil, errLock
			}
		}
		dep := Dependency{Package: name, Version: meta["version"].Str, Integrity: meta["integrity"].Str}
		if len(graph) > maxLockedPackages || !ValidVersion(dep.Version) || !validIntegrity(dep.Integrity) {
			return nil, errLock
		}
		if alias, ok := meta["name"]; ok && alias.Str != name {
			return nil, errLock
		}
		if resolved, ok := meta["resolved"]; ok && resolved.Str != npmArchive(name, dep.Version) {
			return nil, errLock
		}
		key := name + "@" + dep.Version
		if old, ok := digests[key]; ok && old != dep.Integrity {
			return nil, errLock
		}
		digests[key] = dep.Integrity
		edges, errEdges := runtimeRequirements(meta)
		if errEdges != nil {
			return nil, errLock
		}
		graph[dir] = lockedPackage{dep: dep, parent: parent, needs: edges}
	}
	if !completeGraph(graph) {
		return nil, errLock
	}
	return graph, nil
}

// Follow nearest-ancestor resolution, not a global name-to-version map. This
// handles hoisting and multiple versions and rejects unused injected packages.
func completeGraph(graph map[string]lockedPackage) bool {
	visited := map[string]bool{"": true}
	pending := []string{""}
	for len(pending) != 0 {
		dir := pending[0]
		pending = pending[1:]
		node := graph[dir]
		for req, spec := range node.needs {
			for ancestor := dir; ; ancestor = graph[ancestor].parent {
				candidate := path.Join(ancestor, "node_modules", req.name)
				if dep, ok := graph[candidate]; ok {
					if (req.kind == "peerDependencies" && dir != "" && ancestor == dir) || !satisfiesLock(spec, dep.dep.Version) {
						return false
					}
					if !visited[candidate] {
						visited[candidate] = true
						pending = append(pending, candidate)
					}
					break
				}
				if ancestor == "" {
					return false
				}
			}
		}
	}
	return len(visited) == len(graph)
}
