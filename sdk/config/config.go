// Package config provides the public SDK configuration API.
//
// It re-exports the server configuration types and helpers so external projects can
// embed CLIProxyAPI without importing internal packages.
package config

import (
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

type RequestScopedErrorRule = internalconfig.RequestScopedErrorRule
type CloakConfig = internalconfig.CloakConfig

type SDKConfig = internalconfig.SDKConfig

type Config = internalconfig.Config
type ProviderModels = internalconfig.ProviderModels
type ProviderModel = internalconfig.ProviderModel
type AntigravityConfig = internalconfig.AntigravityConfig

const (
	AntigravityAICodeEndpointModeV1Internal = internalconfig.AntigravityAICodeEndpointModeV1Internal
	AntigravityAICodeEndpointModeAuto       = internalconfig.AntigravityAICodeEndpointModeAuto
	AntigravityAICodeEndpointModeV1Alpha    = internalconfig.AntigravityAICodeEndpointModeV1Alpha
)

type ModelCatalogs = internalconfig.ModelCatalogs

type ClientConfig = internalconfig.ClientConfig
type ClaudeClientConfig = internalconfig.ClaudeClientConfig
type CodexClientConfig = internalconfig.CodexClientConfig
type AutoCheckinConfig = internalconfig.AutoCheckinConfig
type CheckinProviderConfig = internalconfig.CheckinProviderConfig
type CheckinWindow = internalconfig.CheckinWindow
type CodexWebSearchResultCacheConfig = internalconfig.CodexWebSearchResultCacheConfig
type StreamingConfig = internalconfig.StreamingConfig
type ClaudeCodeConfig = internalconfig.ClaudeCodeConfig
type TLSConfig = internalconfig.TLSConfig
type DiscoveryConfig = internalconfig.DiscoveryConfig
type DiscoveryInterfacesConfig = internalconfig.DiscoveryInterfacesConfig
type RemoteManagement = internalconfig.RemoteManagement
type OAuthModelAlias = internalconfig.OAuthModelAlias
type OAuthModelSetting = internalconfig.OAuthModelSetting
type GoogleUltraConfig = internalconfig.GoogleUltraConfig
type PayloadConfig = internalconfig.PayloadConfig
type PayloadRule = internalconfig.PayloadRule
type PayloadFilterRule = internalconfig.PayloadFilterRule
type PayloadReplaceRule = internalconfig.PayloadReplaceRule
type PayloadReplaceTarget = internalconfig.PayloadReplaceTarget
type PayloadReplacement = internalconfig.PayloadReplacement
type PayloadModelRule = internalconfig.PayloadModelRule

type ProxyConnectionPoolConfig = internalconfig.ProxyConnectionPoolConfig
type GeminiKey = internalconfig.GeminiKey

// TraeKey is the TRAE SOLO CN desktop credential type.
type TraeKey = internalconfig.TraeKey

// TraeModel is the TRAE SOLO CN model mapping type.
type TraeModel = internalconfig.TraeModel

// ClineKey is the Cline (cline.bot) credential type.
type ClineKey = internalconfig.ClineKey

// ClineModel is the Cline model mapping type.
type ClineModel = internalconfig.ClineModel

// CodexKey is the Codex credential type.
type CodexKey = internalconfig.CodexKey

// XAIKey is the xAI credential type.
type XAIKey = internalconfig.XAIKey
type XAIModel = internalconfig.XAIModel
type CodeBuddyCNKey = internalconfig.CodeBuddyCNKey
type CodeBuddyCNModel = internalconfig.CodeBuddyCNModel
type CodeBuddyAIKey = internalconfig.CodeBuddyAIKey
type CodeBuddyAIModel = internalconfig.CodeBuddyAIModel
type DeepSeekWebKey = internalconfig.DeepSeekWebKey
type DeepSeekWebModel = internalconfig.DeepSeekWebModel
type XiaohuanxiongKey = internalconfig.XiaohuanxiongKey
type XiaohuanxiongModel = internalconfig.XiaohuanxiongModel
type CodeArtsKey = internalconfig.CodeArtsKey
type CodeArtsModel = internalconfig.CodeArtsModel

// QoderCNKey is the Qoder CN (qoder.cn / qoder.com.cn) credential type.
type QoderCNKey = internalconfig.QoderCNKey

// QoderCNModel is the Qoder CN model mapping type.
type QoderCNModel = internalconfig.QoderCNModel

// QoderAIKey is the international Qoder AI (qoder.com / qoder.sh) credential type.
type QoderAIKey = internalconfig.QoderAIKey

// QoderAIModel is the international Qoder AI model mapping type.
type QoderAIModel = internalconfig.QoderAIModel

type MetaKey = internalconfig.MetaKey
type MetaModel = internalconfig.MetaModel
type ClaudeKey = internalconfig.ClaudeKey
type VertexCompatKey = internalconfig.VertexCompatKey
type VertexCompatModel = internalconfig.VertexCompatModel
type OpenAICompatibility = internalconfig.OpenAICompatibility
type OpenAICompatibilityAPIKey = internalconfig.OpenAICompatibilityAPIKey
type OpenAICompatibilityModel = internalconfig.OpenAICompatibilityModel

type TLS = internalconfig.TLSConfig

const (
	DefaultPanelGitHubRepository = internalconfig.DefaultPanelGitHubRepository
	MaxCredentialWeight          = internalconfig.MaxCredentialWeight
)

func LoadConfig(configFile string) (*Config, error) { return internalconfig.LoadConfig(configFile) }

func LoadConfigOptional(configFile string, optional bool) (*Config, error) {
	return internalconfig.LoadConfigOptional(configFile, optional)
}

func ResolveOAuthModelSetting(settings []OAuthModelSetting, modelID, metadataModelID, modelName string) *OAuthModelSetting {
	return internalconfig.ResolveOAuthModelSetting(settings, modelID, metadataModelID, modelName)
}

func ParseConfigBytes(data []byte) (*Config, error) { return internalconfig.ParseConfigBytes(data) }

func SaveConfigPreserveComments(configFile string, cfg *Config) error {
	return internalconfig.SaveConfigPreserveComments(configFile, cfg)
}

func SaveConfigPreserveCommentsUpdateNestedScalar(configFile string, path []string, value string) error {
	return internalconfig.SaveConfigPreserveCommentsUpdateNestedScalar(configFile, path, value)
}

func NormalizeCommentIndentation(data []byte) []byte {
	return internalconfig.NormalizeCommentIndentation(data)
}

type CredentialConfigPath = internalconfig.CredentialConfigPath

// CredentialConfigPaths returns the SDK's ordered OAuth and upstream configuration prefixes.
func CredentialConfigPaths() []CredentialConfigPath { return internalconfig.CredentialConfigPaths() }

type CredentialKeyFamily = internalconfig.CredentialKeyFamily

// CredentialKeyFamilies lists the families supported by ExpandV8Groups.
func CredentialKeyFamilies() []CredentialKeyFamily { return internalconfig.CredentialKeyFamilies() }

// ExpandV8Groups applies the server's key validation and group inheritance.
func ExpandV8Groups(groups *yaml.Node, provider string) (*yaml.Node, error) {
	return internalconfig.ExpandV8Groups(groups, provider)
}

// GroupLegacyKeys restores flat credentials to their V8 group representation.
func GroupLegacyKeys(keys *yaml.Node, provider string) *yaml.Node {
	return internalconfig.GroupLegacyKeys(keys, provider)
}

// IsAllowedV8GroupField reports whether a provider accepts this inherited field.
func IsAllowedV8GroupField(provider, field string) bool {
	return internalconfig.IsAllowedV8GroupField(provider, field)
}

// FormatSortedHeaders returns the stable identity component used by config credentials.
func FormatSortedHeaders(headers map[string]string) string {
	return internalconfig.FormatSortedHeaders(headers)
}

// NormalizeExcludedModels applies the server's exclusion pattern rules.
func NormalizeExcludedModels(models []string) []string {
	return internalconfig.NormalizeExcludedModels(models)
}

// NormalizeOAuthExcludedModels applies the server's per-provider exclusion rules.
func NormalizeOAuthExcludedModels(entries map[string][]string) map[string][]string {
	return internalconfig.NormalizeOAuthExcludedModels(entries)
}

// DefaultCredentialBaseURL resolves an omitted endpoint for a stored credential.
func DefaultCredentialBaseURL(provider string) string {
	return internalconfig.DefaultCredentialBaseURL(provider)
}

// NormalizeRoutingStrategy normalizes a configured routing strategy alias into
// its canonical name and reports whether the value is supported.
func NormalizeRoutingStrategy(strategy string) (string, bool) {
	return internalconfig.NormalizeRoutingStrategy(strategy)
}
