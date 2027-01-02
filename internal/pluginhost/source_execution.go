package pluginhost

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
)

// Only an owned capability source may delegate finalization. A native executor's
// format declarations never authorize this path, even under the same plugin ID.
type sourceFormatResolver interface {
	ExecutionFormat(model string) (string, bool)
}

func (a *executorAdapter) ownsSourceAccount(auth *coreauth.Auth) bool {
	if a == nil || a.host == nil || a.source == nil || a.homeAuthProvider != "" ||
		!coreauth.IsMagpieAuth(auth) || auth.ID == "" || auth.Disabled || auth.Status == coreauth.StatusDisabled || auth.RequiresSignIn ||
		a.provider != auth.Provider || auth.Metadata["magpie_instance"] != a.pluginID || auth.Metadata["magpie_execution"] != true {
		return false
	}
	if _, ok := a.executor.(sourceFormatResolver); !ok {
		return false
	}
	h := a.host
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.Snapshot().enabled && h.sourced[a.pluginID].source == a.source && a.source.generation == a.generation &&
		!h.isPluginFusedLocked(a.pluginID) && h.pluginIdentityCurrentLocked(a.pluginID, a.path, a.version)
}

// AllowsPluginAccount fences both the live source and its published account
// catalog. The SDK must not fall back to another executor for a stale account.
func (a *executorAdapter) AllowsPluginAccount(auth *coreauth.Auth) bool {
	return a.ownsSourceAccount(auth) && a.hasCurrentAccountCatalog(auth)
}

type sourceExecutionKey struct{}

// SourceExecutionContext reports whether the host delegated the final payload
// barrier to this source inference attempt, even when no rules are configured.
func SourceExecutionContext(ctx context.Context) bool {
	return ctx != nil && ctx.Value(sourceExecutionKey{}) == true
}

func (p *preparedExecutorCall) executionContext(ctx context.Context) context.Context {
	if p.sourceFinalizer == nil {
		return ctx
	}
	return context.WithValue(helps.WithPayloadFinalizer(ctx, p.sourceFinalizer), sourceExecutionKey{}, true)
}

// Standard Responses is a separate registry: using Codex's request defaults
// would change both the upstream protocol and the permitted payload shape.
var sourceResponsesRegistry = sync.OnceValue(builtin.NewResponsesRegistry)

func executorTranslators(source bool, target sdktranslator.Format) *sdktranslator.Registry {
	if source && target == sdktranslator.FormatOpenAIResponse {
		return sourceResponsesRegistry()
	}
	return sdktranslator.Default()
}

func (a *executorAdapter) selectExecutorFormats(req coreexecutor.Request, opts coreexecutor.Options) (sdktranslator.Format, sdktranslator.Format, error) {
	from, to := executorInputFormat(req, opts), executorRequestedFormat(req, opts)
	if a.source == nil {
		input, err := a.selectExecutorInputFormat(from)
		if err != nil {
			return "", "", err
		}
		output, err := a.selectExecutorOutputFormat(to, input)
		return input, output, err
	}
	resolver, ok := a.executor.(sourceFormatResolver)
	if !ok || opts.Alt != "" {
		return "", "", coreauth.NewRequestScopedError("unsupported source executor operation", http.StatusBadRequest)
	}
	// The selected account has already resolved the public prefix and aliases.
	// Preserve embedded slashes and case; only the thinking suffix is host-owned.
	format, approved := resolver.ExecutionFormat(thinking.ParseSuffix(req.Model).ModelName)
	target := sdktranslator.Format(format)
	if !approved || (target != sdktranslator.FormatOpenAI && target != sdktranslator.FormatOpenAIResponse && target != sdktranslator.FormatClaude) {
		return "", "", coreauth.NewRequestScopedError("source model is not approved for execution", http.StatusServiceUnavailable)
	}
	registry := executorTranslators(true, target)
	if from != target && !registry.HasRequestTransformer(from, target) {
		return "", "", coreauth.NewRequestScopedError("unsupported source request translation", http.StatusBadRequest)
	}
	if to != target && ((opts.Stream && !registry.HasStreamResponseTransformer(to, target)) || (!opts.Stream && !registry.HasNonStreamResponseTransformer(to, target))) {
		return "", "", coreauth.NewRequestScopedError("unsupported source response translation", http.StatusBadRequest)
	}
	return target, target, nil
}

// The source parser supplies one validated data line per event. Native cross-
// format translators consume that line, but same-format Messages and Responses
// clients also need the protocol's named event, not a generic SSE message.
func sourceNamedEvent(payload []byte) []byte {
	data := helps.ExtractStreamJSONPayload(payload)
	event := ojson.GetBytesNoCopy(data, "type").String()
	if event == "" || strings.ContainsAny(event, "\r\n\x00") {
		return nil
	}
	return translatorcommon.SSEEventData(event, data)
}

func sourceStreamTranslationFailed(prepared preparedExecutorCall, frames [][]byte, state any) bool {
	if helps.ApplyPatchTranslationError(state) != nil {
		return true
	}
	if prepared.outputFormat == prepared.requestedFormat {
		return len(frames) == 1 && frames[0] == nil
	}
	_, failed := helps.TranslatedClaudeStreamErrorPayload(prepared.requestedFormat, frames)
	return failed
}

func sourceTranslationError() error {
	return coreauth.NewRequestScopedError("source response translation failed", http.StatusBadGateway)
}
