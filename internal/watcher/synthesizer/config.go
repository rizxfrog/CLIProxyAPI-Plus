package synthesizer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/diff"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
)

// ConfigSynthesizer generates Auth entries from configuration API keys.
// It handles Gemini, Interactions, Claude, Codex, xAI, OpenAI-compat, and Vertex-compat providers.
type ConfigSynthesizer struct{}

// codeBuddyCNDefaultBaseURL is the Tencent CodeBuddy CN OpenAI-compatible gateway host
// prefix used when a codebuddy-cn-api-key entry does not specify its own base-url.
// The OpenAI-compatible executor appends "/chat/completions" to this value, yielding
// https://copilot.tencent.com/v2/chat/completions.
const codeBuddyCNDefaultBaseURL = "https://copilot.tencent.com/v2"

// codeBuddyAIDefaultBaseURL is the international CodeBuddy AI OpenAI-compatible
// gateway host prefix used when a codebuddy-ai-api-key entry does not specify its
// own base-url. The executor appends "/chat/completions", yielding
// https://www.codebuddy.ai/v2/chat/completions.
const codeBuddyAIDefaultBaseURL = "https://www.codebuddy.ai/v2"

const deepSeekWebDefaultBaseURL = "https://chat.deepseek.com"

// xiaohuanxiongDefaultBaseURL is the Xiaohuanxiong (Raccoon) OpenAI-compatible
// LLM gateway used when a xiaohuanxiong-api-key entry does not set base-url.
const xiaohuanxiongDefaultBaseURL = "https://xiaohuanxiong.com/api/web/llm/v2"

// traeDefaultBaseURL is the TRAE SOLO CN desktop agent gateway used when a
// trae-api-key entry does not specify its own base-url.
// codeArtsDefaultBaseURL is the CodeArts InferHub OpenAI-compatible gateway used
// when a codearts-api-key entry does not set base-url. The executor appends
// "/chat/completions", yielding .../api/v2/chat/completions.
const codeArtsDefaultBaseURL = "https://snap-access.cn-north-4.myhuaweicloud.com/api/v2"

const traeDefaultBaseURL = "https://trae-api-cn.mchost.guru"

// clineDefaultBaseURL is the Cline (cline.bot) OpenAI-compatible gateway used
// when a cline-api-key entry does not specify its own base-url. The executor
// appends "/chat/completions".
const clineDefaultBaseURL = "https://api.cline.bot/api/v1"

// qoderCNDefaultBaseURL is the Qoder agent gateway origin used when a
// qoder-cn-api-key entry does not specify its own base-url. Inference posts the
// COSY-signed body to {gateway}/algo/api/v2/service/pro/sse/agent_chat_generation.
const qoderCNDefaultBaseURL = "https://gateway.qoder.com.cn"

// qoderAIDefaultBaseURL is the international Qoder AI agent gateway origin used
// when a qoder-ai-api-key entry does not specify its own base-url.
const qoderAIDefaultBaseURL = "https://api3.qoder.sh"

// traeDefaultAPIHost is the ExchangeToken / GetUserInfo host used when a
// trae-api-key entry does not specify its own api-host.
const traeDefaultAPIHost = "https://api.trae.com.cn"

// NewConfigSynthesizer creates a new ConfigSynthesizer instance.
func NewConfigSynthesizer() *ConfigSynthesizer {
	return &ConfigSynthesizer{}
}

// authProxyConnectionPool converts a per-credential pool override from config into
// the SDK representation carried on the auth record. Values are copied so the auth
// snapshot never aliases a live config field.
func authProxyConnectionPool(pool *config.ProxyConnectionPoolConfig) *coreauth.ProxyConnectionPoolOverride {
	return credentials.ConnectionPoolOverride(pool)
}

// openAICompatConnectionPool resolves the pool override for one OpenAI-compatible
// key: the per-key block wins field by field, so a key that overrides only one value
// keeps inheriting the provider-group default for the rest.
// OpenAICompatConnectionPool resolves the effective connection-pool config for an OpenAI-compatible entry.
func OpenAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	return openAICompatConnectionPool(compat, entry)
}

func openAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	var group *config.ProxyConnectionPoolConfig
	if compat != nil {
		group = compat.ConnectionPool
	}
	if entry == nil || entry.ConnectionPool == nil {
		return group
	}
	merged := *entry.ConnectionPool
	if group != nil {
		if merged.Enabled == nil {
			merged.Enabled = group.Enabled
		}
		if strings.TrimSpace(merged.IdleConnTimeout) == "" {
			merged.IdleConnTimeout = group.IdleConnTimeout
		}
		if merged.MaxIdleConnsPerHost == nil {
			merged.MaxIdleConnsPerHost = group.MaxIdleConnsPerHost
		}
	}
	return &merged
}

// ConfigCredential retains the exact source position even when an earlier
// entry was filtered. KeyIndex is -1 unless a nested compatibility key was used.
type ConfigCredential struct {
	Auth     *coreauth.Auth
	Family   string
	Index    int
	KeyIndex int
}

// Synthesize generates Auth entries from config API keys.
func (s *ConfigSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	rows, err := s.ConfigCredentials(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*coreauth.Auth, len(rows))
	for i := range rows {
		out[i] = rows[i].Auth
	}
	return out, nil
}

// ConfigCredentials returns the generated auths and their configuration origins.
func (s *ConfigSynthesizer) ConfigCredentials(ctx *SynthesisContext) ([]ConfigCredential, error) {
	out := make([]ConfigCredential, 0, 32)
	if ctx == nil || ctx.Config == nil {
		return out, nil
	}
	if ctx.IDGenerator == nil {
		local := *ctx
		local.IDGenerator = NewStableIDGenerator()
		ctx = &local
	}
	if errValidate := ctx.Config.ValidateCredentialWeights(); errValidate != nil {
		return nil, fmt.Errorf("synthesize config API key auths: %w", errValidate)
	}

	// Gemini API Keys
	out = append(out, s.synthesizeGeminiKeys(ctx)...)
	// Native Interactions API Keys
	out = append(out, s.synthesizeInteractionsKeys(ctx)...)
	// Claude API Keys
	out = append(out, s.synthesizeClaudeKeys(ctx)...)
	// Codex API Keys
	out = append(out, s.synthesizeCodexKeys(ctx)...)
	// xAI API Keys
	out = append(out, s.synthesizeXAIKeys(ctx)...)
	// CodeBuddy CN API Keys
	out = append(out, s.synthesizeCodeBuddyCNKeys(ctx)...)
	// CodeBuddy AI (international) API Keys
	out = append(out, s.synthesizeCodeBuddyAIKeys(ctx)...)
	// DeepSeek Web userTokens
	out = append(out, s.synthesizeDeepSeekWebKeys(ctx)...)
	// Xiaohuanxiong (SenseTime Raccoon) credentials
	out = append(out, s.synthesizeXiaohuanxiongKeys(ctx)...)
	// CodeArts (Huawei Cloud CodeArts Work) credentials
	out = append(out, s.synthesizeCodeArtsKeys(ctx)...)
	// TRAE SOLO CN desktop credentials
	out = append(out, s.synthesizeTraeKeys(ctx)...)
	// Cline (cline.bot) OpenAI-compatible credentials
	out = append(out, s.synthesizeClineKeys(ctx)...)
	// Qoder CN (qoder.cn / qoder.com.cn) credentials
	out = append(out, s.synthesizeQoderCNKeys(ctx)...)
	out = append(out, s.synthesizeQoderAIKeys(ctx)...)
	// Meta API Keys
	out = append(out, s.synthesizeMetaKeys(ctx)...)
	// OpenAI-compat
	out = append(out, s.synthesizeOpenAICompat(ctx)...)
	// Vertex-compat
	out = append(out, s.synthesizeVertexCompat(ctx)...)

	return out, nil
}

// synthesizeGeminiKeys creates Auth entries for Gemini API keys.
func (s *ConfigSynthesizer) synthesizeGeminiKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.GeminiKey, "gemini:apikey", "gemini", "gemini-apikey", constant.Gemini)
}

// synthesizeInteractionsKeys creates Auth entries for native Interactions API keys.
func (s *ConfigSynthesizer) synthesizeInteractionsKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.InteractionsKey, "gemini-interactions:apikey", "interactions", "interactions-apikey", constant.GeminiInteractions)
}

func (s *ConfigSynthesizer) synthesizeGeminiKeyEntries(ctx *SynthesisContext, entries []config.GeminiKey, idKind, sourceName, label, provider string) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		base := strings.TrimSpace(entry.BaseURL)
		if key == "" && base == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		idParts := []string{key, base, proxyURL, prefix, config.FormatSortedHeaders(entry.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(entry.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", sourceName, token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		addRequestRetryToMetadata(entry.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyAccountID(entry.AccountID, attrs)
		credentials.ApplyWeight(entry.Weight, attrs)
		if base != "" {
			attrs["base_url"] = base
		}
		credentials.ApplyGeminiOptions(entry, attrs)
		if hash := diff.ComputeGeminiModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   provider,
			Label:      label,
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeClaudeKeys creates Auth entries for Claude API keys.
func (s *ConfigSynthesizer) synthesizeClaudeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.ClaudeKey))
	for i := range cfg.ClaudeKey {
		ck := cfg.ClaudeKey[i]
		key := strings.TrimSpace(ck.APIKey)
		base := strings.TrimSpace(ck.BaseURL)
		if key == "" && base == "" {
			continue
		}
		prefix := strings.TrimSpace(ck.Prefix)
		proxyURL := strings.TrimSpace(ck.ProxyURL)
		idParts := []string{key, base, proxyURL, prefix, config.FormatSortedHeaders(ck.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(ck.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next("claude:apikey", idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:claude[%s]", token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if ck.DisableCooling != nil {
			metadata["disable_cooling"] = *ck.DisableCooling
		}
		addRequestRetryToMetadata(ck.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(ck.RequestScopedErrors, metadata)
		if ck.Priority != 0 {
			attrs["priority"] = strconv.Itoa(ck.Priority)
		}
		credentials.ApplyAccountID(ck.AccountID, attrs)
		credentials.ApplyWeight(ck.Weight, attrs)
		if base != "" {
			attrs["base_url"] = base
		}
		credentials.ApplyClaudeAttributes(ck, attrs)
		if hash := diff.ComputeClaudeModelsHash(ck.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(ck.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "claude",
			Label:      "claude-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(ck.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, ck.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeCodexKeys creates Auth entries for Codex API keys.
func (s *ConfigSynthesizer) synthesizeCodexKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.CodexKey, "codex")
}

// synthesizeXAIKeys creates Auth entries for xAI API keys.
func (s *ConfigSynthesizer) synthesizeXAIKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.XAIKey, "xai")
}

// synthesizeCodeBuddyCNKeys creates Auth entries for CodeBuddy CN (Tencent) API keys.
func (s *ConfigSynthesizer) synthesizeCodeBuddyCNKeys(ctx *SynthesisContext) []ConfigCredential {
	return synthesizeCodeBuddyStyleKeys(ctx, ctx.Config.CodeBuddyCNKey, codeBuddyStyleKeySpec{
		idKind:      "codebuddy-cn:apikey",
		sourceName:  "codebuddy-cn",
		provider:    constant.CodeBuddyCN,
		label:       "codebuddy-cn-apikey",
		defaultBase: codeBuddyCNDefaultBaseURL,
		hash:        diff.ComputeCodeBuddyCNModelsHash,
	})
}

// synthesizeCodeBuddyAIKeys creates Auth entries for CodeBuddy AI (international) API keys.
func (s *ConfigSynthesizer) synthesizeCodeBuddyAIKeys(ctx *SynthesisContext) []ConfigCredential {
	return synthesizeCodeBuddyStyleKeys(ctx, ctx.Config.CodeBuddyAIKey, codeBuddyStyleKeySpec{
		idKind:      "codebuddy-ai:apikey",
		sourceName:  "codebuddy-ai",
		provider:    constant.CodeBuddyAI,
		label:       "codebuddy-ai-apikey",
		defaultBase: codeBuddyAIDefaultBaseURL,
		hash:        diff.ComputeCodeBuddyAIModelsHash,
	})
}

// synthesizeClineKeys creates Auth entries for Cline (cline.bot) credentials.
func (s *ConfigSynthesizer) synthesizeClineKeys(ctx *SynthesisContext) []ConfigCredential {
	return synthesizeCodeBuddyStyleKeys(ctx, ctx.Config.ClineKey, codeBuddyStyleKeySpec{
		idKind:      "cline:apikey",
		sourceName:  "cline",
		provider:    constant.Cline,
		label:       "cline-apikey",
		defaultBase: clineDefaultBaseURL,
		hash:        diff.ComputeClineModelsHash,
	})
}

// codeBuddyStyleKeySpec parameterizes the CodeBuddy-style API-key synthesizer so
// the CN and international gateways share identical auth-entry construction.
type codeBuddyStyleKeySpec struct {
	idKind      string
	sourceName  string
	provider    string
	label       string
	defaultBase string
	hash        func(models []config.CodeBuddyCNModel) string
}

// synthesizeCodeBuddyStyleKeys creates Auth entries for CodeBuddy-style API keys
// (CodeBuddy CN and CodeBuddy AI share the same OpenAI-compatible entry shape).
func synthesizeCodeBuddyStyleKeys(ctx *SynthesisContext, entries []config.CodeBuddyCNKey, spec codeBuddyStyleKeySpec) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		baseURL := strings.TrimSpace(entry.BaseURL)
		id, token := idGen.Next(spec.idKind, key, baseURL)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", spec.sourceName, token),
			"api_key":      key,
			"config_index": strconv.Itoa(i),
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyWeight(entry.Weight, attrs)
		if baseURL != "" {
			attrs["base_url"] = baseURL
		} else {
			attrs["base_url"] = spec.defaultBase
		}
		if spec.hash != nil {
			if hash := spec.hash(entry.Models); hash != "" {
				attrs["models_hash"] = hash
			}
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   spec.provider,
			Label:      spec.label,
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   strings.TrimSpace(entry.ProxyURL),
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeDeepSeekWebKeys creates Auth entries for DeepSeek browser userTokens.
func (s *ConfigSynthesizer) synthesizeDeepSeekWebKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.DeepSeekWebKey))
	for i := range cfg.DeepSeekWebKey {
		entry := cfg.DeepSeekWebKey[i]
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		baseURL := strings.TrimSpace(entry.BaseURL)
		if baseURL == "" {
			baseURL = deepSeekWebDefaultBaseURL
		}
		prefix := strings.TrimSpace(entry.Prefix)
		id, token := idGen.Next("deepseek-web:apikey", key, baseURL)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:deepseek-web[%s]", token),
			"api_key":      key,
			"base_url":     baseURL,
			"config_index": strconv.Itoa(i),
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyWeight(entry.Weight, attrs)
		if hash := diff.ComputeCodeBuddyCNModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID: id, Provider: constant.DeepSeekWeb, Label: "deepseek-web-usertoken",
			Prefix: prefix, Status: coreauth.StatusActive, ProxyURL: strings.TrimSpace(entry.ProxyURL),
			Attributes: attrs, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeXiaohuanxiongKeys creates Auth entries for Xiaohuanxiong (Raccoon)
// access tokens acquired from the desktop OAuth flow, or pasted manually.
func (s *ConfigSynthesizer) synthesizeXiaohuanxiongKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.XiaohuanxiongKey))
	for i := range cfg.XiaohuanxiongKey {
		entry := cfg.XiaohuanxiongKey[i]
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		baseURL := strings.TrimSpace(entry.BaseURL)
		if baseURL == "" {
			baseURL = xiaohuanxiongDefaultBaseURL
		}
		prefix := strings.TrimSpace(entry.Prefix)
		id, token := idGen.Next("xiaohuanxiong:apikey", key, baseURL)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:xiaohuanxiong[%s]", token),
			"api_key":      key,
			"base_url":     baseURL,
			"config_index": strconv.Itoa(i),
		}
		metadata := map[string]any{}
		// The executor reads refresh_token from metadata to rotate the access
		// token; without this a configured refresh-token would be unused.
		if refreshToken := strings.TrimSpace(entry.RefreshToken); refreshToken != "" {
			metadata["refresh_token"] = refreshToken
			metadata["auth_kind"] = coreauth.AuthKindOAuth
		}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyWeight(entry.Weight, attrs)
		if hash := diff.ComputeCodeBuddyCNModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID: id, Provider: constant.Xiaohuanxiong, Label: "xiaohuanxiong-access-token",
			Prefix: prefix, Status: coreauth.StatusActive, ProxyURL: strings.TrimSpace(entry.ProxyURL),
			Attributes: attrs, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeCodeArtsKeys creates Auth entries for Huawei Cloud CodeArts
// credentials produced by the OAuth login flow (or pasted manually).
func (s *ConfigSynthesizer) synthesizeCodeArtsKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.CodeArtsKey))
	for i := range cfg.CodeArtsKey {
		entry := cfg.CodeArtsKey[i]
		accessKey := strings.TrimSpace(entry.APIKey)
		secretKey := strings.TrimSpace(entry.SecretKey)
		if accessKey == "" || secretKey == "" {
			continue
		}
		baseURL := strings.TrimSpace(entry.BaseURL)
		if baseURL == "" {
			baseURL = codeArtsDefaultBaseURL
		}
		prefix := strings.TrimSpace(entry.Prefix)
		id, token := idGen.Next("codearts:apikey", accessKey, baseURL)
		attrs := map[string]string{
			"source":         fmt.Sprintf("config:codearts[%s]", token),
			"api_key":        accessKey,
			"secret_key":     secretKey,
			"security_token": strings.TrimSpace(entry.SecurityToken),
			"base_url":       baseURL,
			"config_index":   strconv.Itoa(i),
		}
		metadata := map[string]any{
			"type":           constant.CodeArts,
			"auth_kind":      coreauth.AuthKindOAuth,
			"access_key":     accessKey,
			"secret_key":     secretKey,
			"security_token": strings.TrimSpace(entry.SecurityToken),
			"base_url":       baseURL,
		}
		if refreshToken := strings.TrimSpace(entry.RefreshToken); refreshToken != "" {
			metadata["refresh_token"] = refreshToken
		}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyWeight(entry.Weight, attrs)
		if hash := diff.ComputeCodeBuddyCNModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID: id, Provider: constant.CodeArts, Label: "codearts-credentials",
			Prefix: prefix, Status: coreauth.StatusActive, ProxyURL: strings.TrimSpace(entry.ProxyURL),
			Attributes: attrs, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeTraeKeys creates Auth entries for TRAE SOLO CN desktop credentials.
func (s *ConfigSynthesizer) synthesizeTraeKeys(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.TraeKey))
	for i := range cfg.TraeKey {
		entry := cfg.TraeKey[i]
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		baseURL := strings.TrimSpace(entry.BaseURL)
		if baseURL == "" {
			baseURL = traeDefaultBaseURL
		}
		apiHost := strings.TrimSpace(entry.ApiHost)
		if apiHost == "" {
			apiHost = traeDefaultAPIHost
		}
		prefix := strings.TrimSpace(entry.Prefix)
		id, token := idGen.Next("trae:apikey", key, baseURL, apiHost)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:trae[%s]", token),
			"api_key":      key,
			"base_url":     baseURL,
			"config_index": strconv.Itoa(i),
			"uid":          entry.UID,
			"machine_id":   entry.MachineID,
			"device_id":    entry.DeviceID,
		}
		metadata := map[string]any{
			"access_token": key,
			"api_host":     apiHost,
		}
		if strings.TrimSpace(entry.RefreshToken) != "" {
			metadata["refresh_token"] = entry.RefreshToken
		}
		if strings.TrimSpace(entry.UID) != "" {
			metadata["uid"] = entry.UID
		}
		if strings.TrimSpace(entry.MachineID) != "" {
			metadata["machine_id"] = entry.MachineID
		}
		if strings.TrimSpace(entry.DeviceID) != "" {
			metadata["device_id"] = entry.DeviceID
		}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyWeight(entry.Weight, attrs)
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID: id, Provider: constant.Trae, Label: "trae-solo-cn-apikey",
			Prefix: prefix, Status: coreauth.StatusActive, ProxyURL: strings.TrimSpace(entry.ProxyURL),
			Attributes: attrs, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeQoderCNKeys creates Auth entries for Qoder CN (qoder.cn) credentials.
func (s *ConfigSynthesizer) synthesizeQoderCNKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeQoderKeys(ctx, ctx.Config.QoderCNKey, "qoder-cn", constant.QoderCN, qoderCNDefaultBaseURL)
}

// synthesizeQoderAIKeys creates Auth entries for international Qoder AI
// (qoder.com / qoder.sh) credentials.
func (s *ConfigSynthesizer) synthesizeQoderAIKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeQoderKeys(ctx, ctx.Config.QoderAIKey, "qoder-ai", constant.QoderAI, qoderAIDefaultBaseURL)
}

// synthesizeQoderKeys creates Auth entries for one Qoder environment.
//
// The stored base_url is the agent gateway origin; the executor posts the
// COSY-signed body to {base}/algo/api/v2/service/pro/sse/agent_chat_generation.
func (s *ConfigSynthesizer) synthesizeQoderKeys(ctx *SynthesisContext, entries []config.QoderCNKey, label, provider, defaultBaseURL string) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		baseURL := strings.TrimSpace(entry.BaseURL)
		if baseURL == "" {
			baseURL = defaultBaseURL
		}
		prefix := strings.TrimSpace(entry.Prefix)
		id, token := idGen.Next(label+":apikey", key, baseURL, entry.MachineID)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", label, token),
			"api_key":      key,
			"base_url":     baseURL,
			"config_index": strconv.Itoa(i),
		}
		metadata := map[string]any{
			"type":         provider,
			"auth_kind":    "oauth",
			"access_token": key,
			"base_url":     baseURL,
		}
		if strings.TrimSpace(entry.RefreshToken) != "" {
			metadata["refresh_token"] = strings.TrimSpace(entry.RefreshToken)
		}
		if strings.TrimSpace(entry.MachineID) != "" {
			metadata["machine_id"] = strings.TrimSpace(entry.MachineID)
			attrs["machine_id"] = strings.TrimSpace(entry.MachineID)
		}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyWeight(entry.Weight, attrs)
		if hash := diff.ComputeQoderModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID: id, Provider: provider, Label: label + "-apikey",
			Prefix: prefix, Status: coreauth.StatusActive, ProxyURL: strings.TrimSpace(entry.ProxyURL),
			Attributes: attrs, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeMetaKeys creates Auth entries for Meta API keys.
func (s *ConfigSynthesizer) synthesizeMetaKeys(ctx *SynthesisContext) []ConfigCredential {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.MetaKey, "meta")
}

func (s *ConfigSynthesizer) synthesizeCodexStyleKeys(ctx *SynthesisContext, entries []config.CodexKey, provider string) []ConfigCredential {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		baseURL := strings.TrimSpace(entry.BaseURL)
		if key == "" && baseURL == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		idParts := []string{key, baseURL, proxyURL, prefix, config.FormatSortedHeaders(entry.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(entry.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(provider+":apikey", idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", provider, token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		addRequestRetryToMetadata(entry.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		credentials.ApplyAccountID(entry.AccountID, attrs)
		credentials.ApplyWeight(entry.Weight, attrs)
		if baseURL != "" {
			attrs["base_url"] = baseURL
		}
		credentials.ApplyCodexOptions(provider, entry, attrs)
		if hash := diff.ComputeCodexModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:                  id,
			Provider:            provider,
			Label:               provider + "-apikey",
			Prefix:              prefix,
			Status:              coreauth.StatusActive,
			ProxyURL:            strings.TrimSpace(entry.ProxyURL),
			Attributes:          attrs,
			Metadata:            metadata,
			CreatedAt:           now,
			UpdatedAt:           now,
			ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}

// synthesizeOpenAICompat creates Auth entries for OpenAI-compatible providers.
func (s *ConfigSynthesizer) synthesizeOpenAICompat(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0)
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		prefix := strings.TrimSpace(compat.Prefix)
		providerName := strings.ToLower(strings.TrimSpace(compat.Name))
		if providerName == "" {
			providerName = "openai-compatibility"
		}
		internalProviderKey := util.OpenAICompatibleProviderKey(providerName)
		base := strings.TrimSpace(compat.BaseURL)
		disableCooling := compat.DisableCooling

		// Handle new APIKeyEntries format (preferred)
		createdEntries := 0
		for j := range compat.APIKeyEntries {
			entry := &compat.APIKeyEntries[j]
			key := strings.TrimSpace(entry.APIKey)
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			effectivePool := openAICompatConnectionPool(compat, entry)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{key, base, proxyURL}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			accountID := strings.TrimSpace(entry.AccountID)
			if accountID == "" {
				accountID = strings.TrimSpace(compat.AccountID)
			}
			credentials.ApplyAccountID(accountID, attrs)
			credentials.ApplyWeight(entry.Weight, attrs)
			if key != "" {
				attrs["api_key"] = key
			}
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				ProxyURL:            proxyURL,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, entry)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: "openai-compatibility", Index: i, KeyIndex: j})
			createdEntries++
		}
		// Fallback: create entry without API key if no APIKeyEntries
		if createdEntries == 0 {
			effectivePool := openAICompatConnectionPool(compat, nil)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{base}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			credentials.ApplyAccountID(compat.AccountID, attrs)
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, nil)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, ConfigCredential{Auth: a, Family: "openai-compatibility", Index: i, KeyIndex: -1})
		}
	}
	return out
}

// synthesizeVertexCompat creates Auth entries for Vertex-compatible providers.
func (s *ConfigSynthesizer) synthesizeVertexCompat(ctx *SynthesisContext) []ConfigCredential {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]ConfigCredential, 0, len(cfg.VertexCompatAPIKey))
	for i := range cfg.VertexCompatAPIKey {
		compat := &cfg.VertexCompatAPIKey[i]
		providerName := "vertex"
		base := strings.TrimSpace(compat.BaseURL)

		key := strings.TrimSpace(compat.APIKey)
		prefix := strings.TrimSpace(compat.Prefix)
		proxyURL := strings.TrimSpace(compat.ProxyURL)
		idKind := "vertex:apikey"
		idParts := []string{key, base, proxyURL}
		if poolID := config.FormatConnectionPoolDedupID(compat.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:vertex-apikey[%s]", token),
			"base_url":     base,
			"provider_key": providerName,
			"config_index": strconv.Itoa(i),
		}
		if compat.Priority != 0 {
			attrs["priority"] = strconv.Itoa(compat.Priority)
		}
		credentials.ApplyAccountID(compat.AccountID, attrs)
		credentials.ApplyWeight(compat.Weight, attrs)
		if key != "" {
			attrs["api_key"] = key
		}
		if hash := diff.ComputeVertexCompatModelsHash(compat.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		credentials.ApplyVertexAttributes(*compat, attrs)
		addConfigHeadersToAttrs(compat.Headers, attrs)
		metadata := map[string]any{}
		if compat.DisableCooling != nil {
			metadata["disable_cooling"] = *compat.DisableCooling
		}
		addRequestRetryToMetadata(compat.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   providerName,
			Label:      "vertex-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(compat.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, compat.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, ConfigCredential{Auth: a, Family: a.Provider, Index: i, KeyIndex: -1})
	}
	return out
}
