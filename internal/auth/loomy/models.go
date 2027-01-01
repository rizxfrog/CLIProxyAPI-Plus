package loomy

import (
	"slices"
	"strings"

	"github.com/MoeForge/moego/regexp"
)

var modelRateSuffix = regexp.MustCompile(`(?i)\s*(?:\(\s*x\d+(?:\.\d+)?\s*\)|（\s*x\d+(?:\.\d+)?\s*）)$`)

func modelFromRow(row map[string]any) (Model, bool) {
	id, _ := row["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return Model{}, false
	}
	caps, _ := row["capabilities"].(map[string]any)
	modalities, _ := row["modalities"].(map[string]any)
	architecture, _ := row["architecture"].(map[string]any)
	limit, _ := row["limit"].(map[string]any)
	model := Model{ID: id, DisplayName: id}
	for _, key := range []string{"name", "display_name"} {
		name, _ := row[key].(string)
		if name = strings.TrimSpace(modelRateSuffix.ReplaceAllString(strings.TrimSpace(name), "")); name != "" {
			model.DisplayName = name
			break
		}
	}
	model.ContextLimit = modelLimit(row["context_window"], row["context_length"], limit["context"])
	model.OutputLimit = modelLimit(row["max_tokens"], row["max_output_tokens"], limit["output"])
	model.ReasoningLevels = modelStrings(row["reasoning_efforts"], caps["reasoning_efforts"])
	model.SupportsReason, model.ReasoningKnown = caps["reasoning"].(bool)
	if enabled, ok := caps["function_calling"].(bool); ok {
		model.FunctionCalling = &enabled
	}
	model.InputModalities = modelStrings(caps["input_modalities"], modalities["input"], architecture["input_modalities"])
	if model.InputModalities == nil {
		// Flat lists sometimes omit supported inputs; only augment existing knowledge.
		model.InputModalities = modelStrings(row["input_modalities"])
		model.AdditiveInputs = true
	}
	model.SupportsImage = slices.Contains(model.InputModalities, "image")
	if vision, ok := caps["vision"].(bool); ok {
		model.Vision = &vision
		model.SupportsImage = vision
	}
	model.OutputModalities = modelStrings(caps["output_modalities"], modalities["output"], architecture["output_modalities"])
	if model.OutputModalities == nil {
		kind, _ := row["type"].(string)
		kind = strings.ToLower(strings.TrimSpace(kind))
		switch kind {
		case "image", "video":
			model.OutputModalities = []string{kind}
		default:
			model.OutputModalities = modelStrings(row["output_modalities"])
			if model.OutputModalities == nil && kind != "" && kind != "chat" {
				model.OutputModalities = []string{kind}
			}
		}
	}
	return model, true
}

func modelStrings(values ...any) []string {
	for _, value := range values {
		items, ok := value.([]any)
		if !ok {
			continue
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			s, _ := item.(string)
			s = strings.ToLower(strings.TrimSpace(s))
			if s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func modelLimit(values ...any) int {
	for _, value := range values {
		if n, ok := numberValue(value); ok && n > 0 {
			return int(n)
		}
	}
	return 0
}
