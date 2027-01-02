package config

import (
	"errors"

	"gopkg.in/yaml.v3"
)

// Discovery settings cannot introduce a new deployment source or choose its token.
type MagpieSource struct {
	ID         string `yaml:"id" json:"id"`
	Type       string `yaml:"type,omitempty" json:"type,omitempty"`
	Repository string `yaml:"repository,omitempty" json:"repository,omitempty"`
	Ref        string `yaml:"ref,omitempty" json:"ref,omitempty"`
	Registry   string `yaml:"registry,omitempty" json:"registry,omitempty"`
	DistRef    string `yaml:"dist-ref,omitempty" json:"dist-ref,omitempty"`
	Disabled   bool   `yaml:"disabled" json:"disabled"`
}

type MagpieUpdates struct {
	Check       bool `yaml:"check" json:"check"`
	AutoInstall bool `yaml:"auto-install" json:"auto-install"`
}

func (m MagpieUpdates) validate() error {
	if m.AutoInstall {
		return errors.New("plugins.magpie-updates.auto-install requires manual approval; set it to false")
	}
	return nil
}

// PluginRuntimes contains runtime switches, not executable permissions.
type PluginRuntimes struct {
	Bun BunRuntime `yaml:"bun,omitempty" json:"bun,omitzero"`
}

// BunRuntime may further restrict the local deployment policy. Empty paths
// inherit policy values; a remotely edited path never changes the allowlist.
type BunRuntime struct {
	Enabled     bool   `yaml:"enabled" json:"enabled"`
	Executable  string `yaml:"executable,omitempty" json:"executable,omitempty"`
	PackageRoot string `yaml:"package-root,omitempty" json:"package-root,omitempty"`
	Isolation   string `yaml:"isolation,omitempty" json:"isolation,omitempty"`
	Network     string `yaml:"network,omitempty" json:"network,omitempty"`
}

// ExternalRuntime reserves only explicitly marked instances. In particular,
// never decode a native plugin's arbitrary options as a Bun configuration.
func (c *PluginInstanceConfig) ExternalRuntime() bool {
	if c == nil || c.Raw.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(c.Raw.Content); i += 2 {
		if c.Raw.Content[i].Value == "runtime" && c.Raw.Content[i+1].Value == "bun" {
			return true
		}
	}
	return false
}
