package trae

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// The gateway publishes both snake_case and PascalCase catalogues.
func field(row ojson.Result, name, alternate string) ojson.Result {
	v := row.Get(name)
	if v.Type == ojson.Null {
		return row.Get(alternate)
	}
	return v
}

func flag(v ojson.Result) (bool, bool) {
	switch v.Raw {
	case "true", "1", `"true"`:
		return true, true
	case "false", "0", `"false"`:
		return false, true
	}
	return false, false
}

func disabled(v ojson.Result) bool {
	enabled, known := flag(v)
	return known && !enabled
}

func positiveInt(v ojson.Result) int {
	n, err := strconv.Atoi(strings.TrimSpace(v.String()))
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// The access list is authoritative when enabled. Identity zero is the
// personal free tier. Older catalogues only label Qwen 4 Max as Pro+.
func planRestricted(row ojson.Result, id, name string) bool {
	contact := field(row, "display_contact_config", "DisplayContactConfig")
	if contact.Type == ojson.String {
		contact = ojson.Parse(contact.String())
	}
	access := field(contact, "access", "Access")
	if !disabled(field(access, "enable", "Enable")) {
		data := field(access, "data", "Data")
		ids := field(data, "identity_list", "IdentityList")
		known := false
		if ids.IsArray() {
			for _, entry := range ids.Array() {
				n, err := strconv.ParseUint(strings.TrimSpace(entry.String()), 10, 64)
				if err == nil {
					if n == 0 {
						return false
					}
					known = true
				}
			}
		}
		if known {
			return true
		}
	}
	return isProModel(id) || isProModel(strings.TrimSuffix(strings.ToLower(name), " (pro+)"))
}

func isProModel(id string) bool {
	id = strings.ToLower(id)
	if !strings.HasPrefix(id, "qwen") {
		return false
	}
	return strings.Map(func(c rune) rune {
		if c == '-' || c == '_' || c == ' ' {
			return -1
		}
		return c
	}, id) == "qwen4max"
}

func reasoningLevels(row ojson.Result) []string {
	cfg := field(row, "reasoning_effort_config", "ReasoningEffortConfig")
	if disabled(field(cfg, "support_thinking", "SupportThinking")) {
		return nil
	}
	var levels []string
	for _, option := range field(cfg, "options", "Options").Array() {
		if option.IsObject() {
			level := option.Get("openclawLevel")
			if level.String() == "" {
				level = field(option, "level", "Level")
			}
			option = level
		}
		if value := strings.TrimSpace(option.String()); option.Type == ojson.String && value != "" {
			levels = append(levels, value)
		}
	}
	return levels
}

// A detail's name and budget must come from the same row, including when
// the Max route belongs to a different function from the regular route.
func parseModel(row ojson.Result, channel string, allowMax bool) (dev, large Model) {
	id := strings.TrimSpace(field(row, "config_name", "ConfigName").String())
	hidden, _ := flag(field(row, "is_invisible_to_user", "IsInvisibleToUser"))
	usage := field(row, "usage", "Usage").String()
	if id == "" || hidden || disabled(field(row, "status", "Status")) || disabled(field(row, "config_switch", "ConfigSwitch")) || (usage != "" && usage != "chat_completion") {
		return
	}
	display := field(row, "display_config", "DisplayConfig")
	custom, known := flag(field(row, "is_custom_model", "IsCustomModel"))
	nested, nestedKnown := flag(field(display, "is_custom_model", "IsCustomModel"))
	lower := strings.ToLower(id)
	if custom || nested || (!known && !nestedKnown && (lower == "custom_model" || strings.HasPrefix(lower, "custom_model_"))) {
		return
	}
	name := strings.TrimSpace(field(display, "display_name", "DisplayName").String())
	if name == "" {
		name = id
	}
	if planRestricted(row, id, name) {
		return
	}
	images, _ := flag(field(display, "multimodal", "Multimodal"))
	dev = Model{ID: id, DisplayName: name, Function: channel, Multimodal: images, ReasoningLevels: reasoningLevels(row)}
	window := field(row, "context_window_tokens", "ContextWindowTokens")
	if !window.Exists() {
		window = row.Get("context_window_size")
	}
	maxWindow := positiveInt(field(window, "max", "Max"))
	if window.IsObject() {
		dev.ContextLimit = positiveInt(field(window, "dev", "Dev"))
		if dev.ContextLimit == 0 {
			dev.ContextLimit = maxWindow
		}
		if dev.ContextLimit == 0 {
			dev.ContextLimit = positiveInt(window.Get("default"))
		}
	} else {
		dev.ContextLimit = positiveInt(window)
	}
	if dev.ContextLimit == 0 {
		dev.ContextLimit = positiveInt(row.Get("max_tokens"))
	}
	maxMode, _ := flag(field(display, "max_mode", "MaxMode"))
	if allowMax && maxMode && maxWindow > 0 {
		large = dev
		large.MaxMode = true
		large.ContextLimit = min(maxWindow, 1_000_000)
	}
	legacy := 0
	for _, detail := range field(row, "model_detail_list", "ModelDetailList").Array() {
		name := strings.TrimSpace(field(detail, "model_name", "ModelName").String())
		switch {
		case dev.RawModelName == "" && strings.HasSuffix(name, "__dev"):
			dev.RawModelName, dev.MaxTokens = name, positiveInt(field(detail, "max_tokens", "MaxTokens"))
		case large.MaxMode && large.RawModelName == "" && strings.HasSuffix(name, "__max"):
			large.RawModelName, large.MaxTokens = name, positiveInt(field(detail, "max_tokens", "MaxTokens"))
		case legacy == 0 && !strings.Contains(name, "__"):
			legacy = positiveInt(field(detail, "max_tokens", "MaxTokens"))
		}
	}
	if dev.RawModelName == "" {
		dev.MaxTokens = legacy
	}
	if large.MaxMode && large.MaxTokens == 0 {
		large.MaxTokens = min(dev.MaxTokens, DefaultMaxCompletionTokens)
	}
	return
}

func parseCatalogueEntry(raw []byte, channel string) (Model, bool) {
	model, _ := parseModel(ojson.ParseBytes(raw), channel, false)
	return model, model.ID != ""
}

func routeDetailScore(model Model) int {
	if model.RawModelName == "" {
		return 0
	}
	if model.MaxTokens == 0 {
		return 1
	}
	return 2
}

func preferred(candidate, current Model) bool {
	if current.ID == "" {
		return true
	}
	if candidate.ContextLimit != current.ContextLimit {
		return candidate.ContextLimit > current.ContextLimit
	}
	if !candidate.MaxMode && (len(candidate.ReasoningLevels) > 0) != (len(current.ReasoningLevels) > 0) {
		return len(candidate.ReasoningLevels) > 0
	}
	if diff := routeDetailScore(candidate) - routeDetailScore(current); diff != 0 {
		return diff > 0
	}
	if !candidate.MaxMode && len(candidate.ReasoningLevels) == 0 {
		return true
	}
	return slices.Index(chatChannels, candidate.Function) < slices.Index(chatChannels, current.Function)
}

func gatewayRejected(row ojson.Result) bool {
	code := strings.TrimSpace(field(row, "code", "Code").String())
	err := field(row, "error", "Error")
	return disabled(field(row, "success", "Success")) || code != "" && code != "0" || (err.Type != ojson.Null && err.Type != ojson.False && err.String() != "") || row.Get("ResponseMetadata.Error").Type != ojson.Null
}

// ParseBatchDetailParam distinguishes an explicitly empty usable catalogue
// from an unreadable response, which must not evict a valid cached catalogue.
func ParseBatchDetailParam(raw []byte) ([]Model, error) {
	if !ojson.ValidBytes(raw) {
		return nil, fmt.Errorf("trae: invalid batch catalogue JSON")
	}
	root := ojson.ParseBytes(raw)
	data := field(root, "data", "Data")
	if gatewayRejected(root) || gatewayRejected(data) {
		return nil, fmt.Errorf("trae: gateway rejected batch catalogue")
	}
	groups := field(root, "function_configs", "FunctionConfigs")
	if !groups.IsArray() {
		groups = field(data, "function_configs", "FunctionConfigs")
	}
	if !groups.IsArray() {
		return nil, fmt.Errorf("trae: missing catalogue function list")
	}
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("DSH_TRAE_MAX_MODE")))
	allowMax := mode == "1" || mode == "true" || mode == "yes"
	var allowed []string
	if allowMax {
		for id := range strings.SplitSeq(os.Getenv("DSH_TRAE_MAX_MODELS"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				allowed = append(allowed, id)
			}
		}
	}
	var models []Model
	indexes := make(map[string]int)
	maxRoutes := make(map[string]Model)
	valid, malformed := false, false
	for _, group := range groups.Array() {
		channel := strings.TrimSpace(field(group, "function", "Function").String())
		if !isChatChannel(channel) {
			continue
		}
		list := field(group, "config_info_list", "ConfigInfoList")
		if !list.IsArray() {
			malformed = true
			continue
		}
		valid = true
		for _, row := range list.Array() {
			model, large := parseModel(row, channel, allowMax)
			if model.ID == "" {
				if strings.TrimSpace(field(row, "config_name", "ConfigName").String()) == "" {
					malformed = true
				}
				continue
			}
			if large.MaxMode && preferred(large, maxRoutes[model.ID]) {
				maxRoutes[model.ID] = large
			}
			if idx, ok := indexes[model.ID]; !ok {
				indexes[model.ID] = len(models)
				models = append(models, model)
			} else if preferred(model, models[idx]) {
				models[idx] = model
			}
		}
	}
	if !valid || len(models) == 0 && malformed {
		return nil, fmt.Errorf("trae: invalid chat catalogue")
	}
	for id, large := range maxRoutes {
		i := indexes[id]
		if large.ContextLimit > models[i].ContextLimit && (len(allowed) == 0 || slices.Contains(allowed, "*") || slices.Contains(allowed, id)) {
			models[i] = large
		}
	}
	// ojson returns views. Detach only winning fields so a cached model does
	// not retain the entire response, including unrelated account metadata.
	for i := range models {
		m := &models[i]
		m.ID = strings.Clone(m.ID)
		m.DisplayName = strings.Clone(m.DisplayName)
		m.Function = strings.Clone(m.Function)
		m.RawModelName = strings.Clone(m.RawModelName)
		for j, level := range m.ReasoningLevels {
			m.ReasoningLevels[j] = strings.Clone(level)
		}
	}
	return models, nil
}
