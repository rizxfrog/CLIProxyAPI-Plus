package magpie

import (
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Only a deployment grant, never config(), a model name or a client header,
// can promote an account catalog into a set of billable operations.
type executionApproval struct {
	Models    map[string]string `yaml:"models"`
	Targets   []string          `yaml:"targets"`
	Controls  []string          `yaml:"controls,omitempty"`
	Writeback bool              `yaml:"writeback,omitempty"`
}

func (a executionApproval) valid(origins []string) bool {
	if len(a.Models) == 0 || len(a.Targets) == 0 {
		return false
	}
	for id, format := range a.Models {
		if strings.TrimSpace(id) != id || id == "" || len(id) > 512 || strings.ContainsAny(id, "\r\n\x00*?") {
			return false
		}
		switch translator.Format(format) {
		case translator.FormatOpenAI, translator.FormatOpenAIResponse, translator.FormatClaude:
		default:
			return false
		}
	}
	for _, list := range [][]string{a.Targets, a.Controls} {
		for _, endpoint := range list {
			u, err := url.Parse(endpoint)
			if err != nil || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawPath != "" || u.Path == "" || u.Path != path.Clean(u.Path) || strings.ContainsAny(endpoint, "*\\#") || !slices.Contains(origins, u.Scheme+"://"+u.Host) || u.String() != endpoint {
				return false
			}
		}
	}
	for _, endpoint := range a.Controls {
		u, _ := url.Parse(endpoint)
		if reservedTarget(u, a.Targets) {
			return false
		}
	}
	return true
}

// Account RPCs must not issue an inference POST outside a prepared attempt,
// including via a redirect or a query-string variation of an approved path.
type reservedTargetsKey struct{}

func reservedTarget(u *url.URL, targets []string) bool {
	for _, target := range targets {
		v, err := url.Parse(target)
		if err == nil && strings.EqualFold(v.Host, u.Host) && u.Scheme == v.Scheme && path.Clean(u.Path) == v.Path {
			return true
		}
	}
	return false
}

func (a executionApproval) formats() []string {
	formats := make([]string, 0, 3)
	for _, v := range a.Models {
		if !slices.Contains(formats, v) {
			formats = append(formats, v)
		}
	}
	slices.Sort(formats)
	return formats
}

// ExecutionFormat is resolved before translation. Declaring a format on one
// model must never make that format a valid alternate for another model.
func (l *lease) ExecutionFormat(model string) (string, bool) {
	if l.execution == nil || l.currentProcess() == nil {
		return "", false
	}
	v, ok := l.execution.Models[model]
	return v, ok
}
func (l *lease) ExecutionModels() map[string]string {
	if l.execution == nil || l.currentProcess() == nil {
		return nil
	}
	return maps.Clone(l.execution.Models)
}

type modelDetails struct {
	NPM       string `json:"npm"`
	Name      string `json:"name"`
	Context   int64  `json:"context"`
	Output    int64  `json:"output"`
	Reasoning bool   `json:"reasoning"`
	Toolcall  bool   `json:"toolcall"`
}

func (d modelDetails) supports(format string) bool {
	switch d.NPM {
	case "":
		return true // explicit local protocol binding, no conflicting SDK
	case "@ai-sdk/openai-compatible":
		return format == translator.FormatOpenAI.String()
	case "@ai-sdk/openai":
		return format == translator.FormatOpenAIResponse.String()
	case "@ai-sdk/anthropic":
		return format == translator.FormatClaude.String()
	default:
		return false
	}
}

func (d modelDetails) project(id string) pluginapi.ModelInfo {
	m := pluginapi.ModelInfo{ID: id, ContextLength: max(0, d.Context), MaxCompletionTokens: max(0, d.Output)}
	if len(d.Name) <= 256 && !strings.ContainsAny(d.Name, "\r\n\x00") {
		m.DisplayName = d.Name
	}
	if d.Toolcall {
		m.SupportedParameters = []string{"tools", "tool_choice"}
	}
	if d.Reasoning {
		m.SupportedParameters = append(m.SupportedParameters, "reasoning_effort")
		m.Thinking = &pluginapi.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
	}
	return m
}
