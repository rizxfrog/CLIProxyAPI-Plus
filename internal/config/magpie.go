package config

import "gopkg.in/yaml.v3"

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
