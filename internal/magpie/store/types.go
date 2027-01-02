// Package store resolves untrusted plugin distribution metadata and bytes.
// It has no authority to start Bun or to grant an account to a plugin.
package store

import (
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
)

const MaxArchiveBytes = 32 << 20

// Source is deployment-owned. Never return the local path or credential selector.
type Source struct {
	ID         string   `yaml:"id" json:"id"`
	Type       string   `yaml:"type" json:"type"`
	Repository string   `yaml:"repository,omitempty" json:"repository,omitempty"`
	Ref        string   `yaml:"ref,omitempty" json:"ref,omitempty"`
	Subdir     string   `yaml:"subdir,omitempty" json:"subdir,omitempty"`
	TokenEnv   string   `yaml:"token-env,omitempty" json:"-"`
	Path       string   `yaml:"path,omitempty" json:"-"`
	Package    string   `yaml:"package,omitempty" json:"package,omitempty"`
	Providers  []string `yaml:"providers,omitempty" json:"providers,omitempty"`
}

type Entry struct {
	Package   string            `json:"package"`
	Name      string            `json:"name"`
	Kind      string            `json:"kind"`
	Latest    string            `json:"latest"`
	Providers []string          `json:"providers"`
	Summary   map[string]string `json:"summary,omitempty"`
}

type Catalog struct {
	Entries   []Entry   `json:"entries"`
	CheckedAt time.Time `json:"checked_at"`
	Stale     bool      `json:"stale"`
	Error     string    `json:"error,omitempty"`
}

type Download struct {
	Data                                         []byte
	Directory, Origin, Commit, Integrity, Subdir string
}

type Dependency struct {
	Package   string `json:"package"`
	Version   string `json:"version"`
	Integrity string `json:"integrity"`
}

type Artifact struct {
	Entry, License string
	Dependencies   []Dependency
}

var (
	packagePattern = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
)

func ValidPackage(name string) bool {
	return len(name) <= 214 && !strings.HasSuffix(name, ".") && !strings.Contains(name, "./") && packagePattern.MatchString(name)
}

func ValidVersion(version string) bool {
	return len(version) <= 128 && versionPattern.MatchString(version)
}
