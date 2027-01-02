package magpie

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/MoeForge/moego/regexp"
	"gopkg.in/yaml.v3"
)

type policy struct {
	Executable  string              `yaml:"executable"`
	PackageRoot string              `yaml:"package-root"`
	Instances   map[string]approval `yaml:"instances"`
	Store       *storePolicy        `yaml:"store,omitempty"`

	requestedExecutable string
}

type approval struct {
	Package         string            `yaml:"package"`
	Version         string            `yaml:"version"`
	SHA256          string            `yaml:"sha256"`
	Group           string            `yaml:"trust-group"`
	Providers       map[string]string `yaml:"providers"`
	Options         map[string]any    `yaml:"options,omitempty"`
	profile         string
	providerOrigins map[string][]string
	operations      []string
	reserved        []string
	Accounts        bool                         `yaml:"accounts,omitempty"`
	Origins         []string                     `yaml:"origins,omitempty"`
	Execution       map[string]executionApproval `yaml:"execution,omitempty"`
}

var (
	policyID      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	policyVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}(-[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?(\+[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*)?$`)
	policyDigest  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func cleanAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

func (a approval) validArtifact() bool {
	return policyID.MatchString(a.Package) && filepath.IsLocal(a.Package) &&
		len(a.Version) <= 128 && policyVersion.MatchString(a.Version) && policyDigest.MatchString(a.SHA256)
}

func loadPolicy(path string) (*policy, error) {
	const maxPolicyBytes = 1 << 20
	if !cleanAbsolute(path) {
		return nil, errors.New("deployment policy requires an absolute, clean path")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPolicyBytes {
		return nil, errors.New("invalid deployment policy file")
	}
	f, err := os.OpenFile(path, sourceFlags, 0)
	if err != nil {
		return nil, err
	}
	defer closeSource(f)
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("deployment policy changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPolicyBytes+1))
	if err != nil || len(data) > maxPolicyBytes || !unchanged(path, info) {
		return nil, errors.New("cannot read stable deployment policy")
	}
	var p policy
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || len(p.Instances) == 0 && p.Store == nil {
		return nil, errors.New("expected one deployment policy with approved instances")
	}
	if !cleanAbsolute(p.Executable) || !cleanAbsolute(p.PackageRoot) {
		return nil, errors.New("executable and package-root require absolute, clean paths")
	}
	p.requestedExecutable = p.Executable
	p.Executable, err = filepath.EvalSymlinks(p.Executable)
	if err != nil {
		return nil, err
	}
	exe, err := os.Lstat(p.Executable)
	if err != nil || !exe.Mode().IsRegular() ||
		(runtime.GOOS != "windows" && exe.Mode().Perm()&0111 == 0) ||
		(runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(p.Executable), ".exe")) {
		return nil, errors.New("invalid deployment executable")
	}
	root, err := os.Lstat(p.PackageRoot)
	if err != nil || !root.IsDir() {
		return nil, errors.New("invalid deployment package-root")
	}
	for id, a := range p.Instances {
		if !policyID.MatchString(id) || !a.validArtifact() || !policyID.MatchString(a.Group) || len(a.Providers) == 0 {
			return nil, errors.New("invalid deployment instance approval")
		}
		if err := validateRights(id, a); err != nil {
			return nil, err
		}
	}
	if p.Store != nil {
		if err := p.Store.validate(&p); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

func validateRights(id string, a approval) error {
	for _, origin := range a.Origins {
		if !a.Accounts || !validOrigin(origin) {
			return errors.New("invalid account origin approval")
		}
	}
	for js, grant := range a.Execution {
		if !a.Accounts || a.Providers[js] == "" || !grant.valid(a.Origins) {
			return fmt.Errorf("invalid execution approval for %s", id)
		}
	}
	targets := make(map[string]bool, len(a.Providers))
	for js, cpa := range a.Providers {
		if !policyID.MatchString(js) || !policyID.MatchString(cpa) || targets[cpa] {
			return fmt.Errorf("invalid provider mapping for %s", id)
		}
		targets[cpa] = true
	}
	return nil
}
