package cliproxy

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/deveco"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Refresh commits can change entitlements even when the file watcher suppresses
// our own writes. Reconcile the committed snapshot, never the network response.
type devEcoCatalogHook struct {
	coreauth.NoopHook
	service *Service
}

func (devEcoCatalogHook) NeedsOriginalRequestOnResult() bool { return false }

func (h devEcoCatalogHook) OnAuthUpdated(ctx context.Context, a *coreauth.Auth) {
	if a != nil && a.Provider == constant.DevEco {
		h.service.completeModelRegistrationForAuth(ctx, a)
	}
}

func devEcoModels(metadata map[string]any) []*ModelInfo {
	catalog := deveco.Models(metadata)
	models := make([]*ModelInfo, 0, len(catalog))
	for _, m := range catalog {
		info := &ModelInfo{
			ID: m.ID, DisplayName: m.ID, Object: "model", OwnedBy: constant.DevEco, Type: constant.DevEco,
			ContextLength: m.Context, MaxCompletionTokens: m.Output,
			ExplicitInputModalities: true, SupportedInputModalities: m.Inputs, SupportedOutputModalities: []string{"TEXT"},
			ExplicitThinking: true, UpstreamAPIFormat: constant.OpenAI,
		}
		if m.Tools {
			info.SupportedParameters = append(info.SupportedParameters, "tools", "tool_choice")
		}
		if m.Thinking {
			info.Thinking = &registry.ThinkingSupport{Levels: m.Levels, ZeroAllowed: true}
			if len(m.Levels) > 0 {
				info.SupportedParameters = append(info.SupportedParameters, "reasoning_effort")
			}
		}
		models = append(models, info)
	}
	return models
}
