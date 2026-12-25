package trae

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// SOLO agent gateway identity constants mirror the OFM TRAE channel. The
// upstream gates model availability on the reported desktop build, so the
// version and version code must ship as one pair.
const (
	// AppID is the desktop IDE application id sent as X-App-Id.
	AppID = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"

	// IdeVersionCode is the desktop IDE build code sent as X-Ide-Version-Code.
	IdeVersionCode = "20261124"

	// UserAgent is the desktop client user agent sent with agent requests.
	UserAgent = "Trae/" + IdeVersion

	// DeviceCPU, DeviceType, OSVersion and DeviceBrand form the stable desktop
	// device fingerprint sent with agent requests.
	DeviceCPU     = "Apple"
	DeviceType    = "macos"
	OSVersion     = "macOS 15.7.4"
	DeviceBrand   = "Apple"
	UserRegion    = "CN"
	PluginChannel = "icube-ai"

	// RawChatPath is the raw chat v2 endpoint used when the catalogue publishes
	// a model_detail_list entry for the selected model.
	RawChatPath = "/api/ide/v2/llm_raw_chat"
	// RawIdeVersion and RawIdeVersionCode are the desktop build identity the raw
	// chat endpoint expects.
	RawIdeVersion     = "3.4.28"
	RawIdeVersionCode = "20261130"

	// DetailParamPath lists the models a chat function may call.
	DetailParamPath = "/api/ide/v1/get_detail_param"
	// BatchDetailParamPath returns each function's catalogue in one call.
	BatchDetailParamPath = "/api/ide/v1/batch_get_detail_param"

	// FunctionSoloWorkLite is the SOLO free-chat function whose model set this
	// provider serves.
	FunctionSoloWorkLite = "solo_work_lite"

	// DefaultMaxCompletionTokens is the conservative output budget upstream
	// accepts on the SOLO chat channel.
	DefaultMaxCompletionTokens = 32000
	// DevContextTokens caps the context window declared on the regular route.
	DevContextTokens = 200000
	// MaxRequestBytes bounds the serialized SOLO chat request.
	MaxRequestBytes = 28_000_000
)

// catalogFunctions is the full function list the desktop IDE sends to
// batch_get_detail_param. Sending only chat channels makes non-chat groups shift
// and be skipped by the parser.
var catalogFunctions = []string{
	"ui_builder_v2", "solo_coder", "chat_v3", "solo_builder",
	"builder_v3", "builder", "chat", "inline_chat", "git_ai",
	"custom_agent_generation", "utils", "code_reviewer",
	"code_review_summary", "solo_agent", "solo_agent_remote",
	"solo_work_remote", "solo_agent_lite", "solo_work_lite",
	"solo_design_lite", "solo_design_remote", "multimodal",
	"system_diagnosis",
}

// chatChannels are the functions whose catalogue rows are callable through
// the agent chat endpoints, in priority order. Rows from any other function
// would be routed to a surface this provider does not implement.
var chatChannels = []string{
	"solo_agent", "solo_work_lite", "solo_agent_remote", "solo_work_remote", "solo_agent_lite",
	"chat_v3", "builder_v3", "solo_coder", "solo_design_lite", "solo_design_remote",
	"git_ai", "code_reviewer", "code_review_summary", "multimodal", "system_diagnosis",
}

// AgentHeaders carries the desktop identity the SOLO gateway authenticates.
type AgentHeaders struct {
	AccessToken string
	UID         string
	MachineID   string
	DeviceID    string
}

// ApplyAgentHeaders sets the auth and content-negotiation headers shared by the
// SOLO agent endpoints.
func ApplyAgentHeaders(req *http.Request, id AgentHeaders, stream bool) {
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", UserAgent)
	if token := strings.TrimSpace(id.AccessToken); token != "" {
		req.Header.Set("Authorization", "Cloud-IDE-JWT "+token)
		req.Header.Set("X-Ide-Token", token)
	}
}

// ApplyDesktopHeaders sets the desktop-IDE identification headers.
func ApplyDesktopHeaders(req *http.Request, id AgentHeaders) {
	req.Header.Set("X-App-Id", AppID)
	req.Header.Set("X-App-Version", "default")
	req.Header.Set("X-Ide-Version", IdeVersion)
	req.Header.Set("X-Ide-Version-Code", IdeVersionCode)
	req.Header.Set("X-App-Version-Code", IdeVersionCode)
	req.Header.Set("X-Ide-Version-Type", "stable")
	req.Header.Set("X-Device-Cpu", DeviceCPU)
	req.Header.Set("X-Device-Type", DeviceType)
	req.Header.Set("X-OS-Version", OSVersion)
	req.Header.Set("X-Device-Brand", DeviceBrand)
	req.Header.Set("Request-Traffic-Type", "prod")
	req.Header.Set("X-Plugin-Channel", PluginChannel)
	req.Header.Set("X-User-Region", UserRegion)
	req.Header.Set("X-Request-ID", randomUUID())
	id.MachineID, id.DeviceID = DesktopIdentity(id.UID, id.MachineID, id.DeviceID)
	if machineID := strings.TrimSpace(id.MachineID); machineID != "" {
		req.Header.Set("X-Machine-Id", machineID)
	}
	if deviceID := strings.TrimSpace(id.DeviceID); deviceID != "" {
		req.Header.Set("X-Device-Id", deviceID)
	}
}

// ApplyRawChatHeaders sets the identity headers for the raw chat v2 endpoint.
// The channel must match the function whose catalogue lists the model.
func ApplyRawChatHeaders(req *http.Request, id AgentHeaders, channel string) {
	ApplyAgentHeaders(req, id, true)
	ApplyDesktopHeaders(req, id)
	trace := randomHexString(16)
	req.Header.Set("X-Ide-Version", RawIdeVersion)
	req.Header.Set("X-Ide-Version-Code", RawIdeVersionCode)
	req.Header.Set("X-App-Version-Code", RawIdeVersionCode)
	req.Header.Set("X-Plugin-Channel", "desktop")
	req.Header.Set("X-App-Function", channel)
	req.Header.Set("X-Ide-Function", channel)
	req.Header.Set("X-Request-Id", randomUUID())
	if trace != "" {
		req.Header.Set("X-Custom-Trace-Id", trace)
		req.Header.Set("X-Flow-Traceparent", "04-"+trace+"-"+randomHexString(8)+"-01")
	}
}

// Model is one routable model from the gateway catalogue. ID is the upstream
// config_name the chat endpoint expects.
type Model struct {
	ID           string
	DisplayName  string
	ContextLimit int
	MaxTokens    int
	Multimodal   bool
	// Function is the chat channel whose catalogue lists this model. A model is
	// only callable through the function that publishes it.
	Function string
	// RawModelName is the model_detail_list name (for example glm-5.3__dev) the
	// raw chat v2 endpoint expects.
	RawModelName string
}

// ModelClient reads the account's model catalogue from the SOLO agent gateway.
type ModelClient struct {
	httpClient *http.Client
}

// NewModelClient creates a proxy-aware catalogue client.
func NewModelClient(cfg *config.Config, proxyURL string) *ModelClient {
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var sdkCfg config.SDKConfig
	if cfg != nil {
		sdkCfg = cfg.SDKConfig
	}
	if trimmed := strings.TrimSpace(proxyURL); trimmed != "" {
		sdkCfg.ProxyURL = trimmed
	}
	httpClient = util.SetProxy(&sdkCfg, httpClient)
	return &ModelClient{httpClient: httpClient}
}

// FetchResult is the parsed catalogue plus the payload it was parsed from. The
// raw body is kept so callers can emit a one-shot schema report against the
// real upstream response, which is the only way to confirm field names.
type FetchResult struct {
	Models []Model
	Raw    []byte
}

// detailParamRequest is the get_detail_param body. need_prompt=false keeps the
// response to model metadata: with prompts enabled the gateway inlines the
// encrypted prompt set, which this provider never uses.
type detailParamRequest struct {
	Function   string `json:"function"`
	NeedPrompt bool   `json:"need_prompt"`
}

// FetchCatalogue reads the catalogue authorized for this credential.
func (c *ModelClient) FetchCatalogue(ctx context.Context, baseURL string, id AgentHeaders) (*FetchResult, error) {
	if strings.TrimSpace(id.AccessToken) == "" {
		return nil, fmt.Errorf("trae: access token is required")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = AgentHost
	}
	payload, errMarshal := json.Marshal(detailParamRequest{Function: FunctionSoloWorkLite, NeedPrompt: false})
	if errMarshal != nil {
		return nil, errMarshal
	}
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, base+DetailParamPath, bytes.NewReader(payload))
	if errRequest != nil {
		return nil, errRequest
	}
	ApplyAgentHeaders(request, id, false)
	ApplyDesktopHeaders(request, id)
	resp, errDo := c.httpClient.Do(request)
	if errDo != nil {
		return nil, fmt.Errorf("trae: model list request failed: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("trae: close model list body: %v", errClose)
		}
	}()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if errRead != nil {
		return nil, fmt.Errorf("trae: read model list: %w", errRead)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("trae: model list HTTP %d: %s", resp.StatusCode, summarizeBody(raw))
	}
	models, errParse := ParseDetailParam(raw)
	if errParse != nil {
		return nil, errParse
	}
	return &FetchResult{Models: models, Raw: raw}, nil
}

// ParseDetailParam decodes a get_detail_param response.
//
// Live payload shape (solo_work_lite, verified against the gateway):
//
//	{"code":0,"config_info_list":[{"config_name":"glm-5.2",
//	   "context_window_tokens":{"dev":200000},"config_switch":true,
//	   "is_invisible_to_user":false,"display_config":{"display_name":"GLM-5.2",
//	   "multimodal":false,"model_capability":"reasoning_model","max_mode":false}}]}
//
// config_name is the routing key the SOLO chat channel accepts; display_name and
// window metadata live under display_config / context_window_tokens.
func ParseDetailParam(raw []byte) ([]Model, error) {
	var envelope struct {
		Code           json.Number       `json:"code"`
		Message        string            `json:"message"`
		ConfigInfoList []json.RawMessage `json:"config_info_list"`
	}
	if errUnmarshal := json.Unmarshal(bytes.TrimSpace(raw), &envelope); errUnmarshal != nil {
		return nil, fmt.Errorf("trae: decode detail param: %w", errUnmarshal)
	}
	if code := strings.TrimSpace(envelope.Code.String()); code != "" && code != "0" {
		return nil, fmt.Errorf("trae: detail param error (code %s): %s", code, strings.TrimSpace(envelope.Message))
	}
	models := make([]Model, 0, len(envelope.ConfigInfoList))
	seen := make(map[string]struct{}, len(envelope.ConfigInfoList))
	for _, entry := range envelope.ConfigInfoList {
		model, ok := parseConfigInfo(entry)
		if !ok {
			continue
		}
		if _, dup := seen[model.ID]; dup {
			continue
		}
		seen[model.ID] = struct{}{}
		models = append(models, model)
	}
	return models, nil
}

// parseConfigInfo maps one config_info_list entry.
func parseConfigInfo(raw json.RawMessage) (Model, bool) {
	return parseCatalogueEntry(raw, "")
}

// parseCatalogueEntry maps one config_info_list row published under channel.
// It applies the same usability filters as OFM: disabled, hidden, custom and
// non-chat entries are dropped because the chat endpoints reject them.
func parseCatalogueEntry(raw json.RawMessage, channel string) (Model, bool) {
	var fields map[string]any
	if errUnmarshal := json.Unmarshal(raw, &fields); errUnmarshal != nil || len(fields) == 0 {
		return Model{}, false
	}
	if truthy(fields["is_invisible_to_user"]) {
		return Model{}, false
	}
	if flag, ok := fields["config_switch"].(bool); ok && !flag {
		return Model{}, false
	}
	id := firstString(fields, "config_name")
	if id == "" {
		return Model{}, false
	}
	custom, customKnown := fields["is_custom_model"].(bool)
	if customKnown && custom {
		return Model{}, false
	}
	if !customKnown && strings.HasPrefix(strings.ToLower(id), "custom_model") {
		return Model{}, false
	}
	if usage := firstString(fields, "usage"); usage != "" && usage != "chat_completion" {
		return Model{}, false
	}
	model := Model{ID: id, DisplayName: id, Function: channel}
	display, _ := fields["display_config"].(map[string]any)
	if nested := firstString(display, "display_name"); nested != "" {
		model.DisplayName = nested
	}
	model.ContextLimit = firstContextLimit(fields)
	model.MaxTokens, model.RawModelName = readModelDetails(fields)
	model.Multimodal = truthy(display["multimodal"])
	return model, true
}

// readModelDetails reads model_detail_list to find the raw chat v2 model name
// (the __dev entry) and its output budget.
func readModelDetails(fields map[string]any) (int, string) {
	details, _ := fields["model_detail_list"].([]any)
	rawName := ""
	maxTokens := 0
	legacyTokens := 0
	legacyName := ""
	for _, item := range details {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		name := firstString(row, "model_name")
		tokens := firstInt(row, "max_tokens")
		if strings.HasSuffix(name, "__dev") {
			rawName = name
			if tokens > 0 {
				maxTokens = tokens
			}
		} else if !strings.Contains(name, "__") {
			if legacyName == "" {
				legacyName = name
			}
			if legacyTokens == 0 {
				legacyTokens = tokens
			}
		}
	}
	if maxTokens == 0 {
		maxTokens = legacyTokens
	}
	if rawName == "" && legacyName != "" && legacyTokens > 0 {
		rawName = legacyName
	}
	return maxTokens, rawName
}

// firstContextLimit reads the context window from the catalogue row. The desktop
// client renders it as a nested object and prefers "max" when Max mode is on
// (`context_window_tokens?.max ?? context_window_tokens?.dev`), so the widest
// published value is the honest ContextLength. Live rows publish dev only, so
// both variants are read.
func firstContextLimit(fields map[string]any) int {
	for _, key := range []string{"context_window_tokens", "context_window_size"} {
		if value := nestedInt(fields[key], "dev", "max", "default"); value > 0 {
			return value
		}
	}
	// max_tokens is the prompt budget when no window object is published.
	return firstInt(fields, "max_tokens")
}

// nestedInt accepts either a plain number or an object keyed by variant.
func nestedInt(value any, keys ...string) int {
	switch typed := value.(type) {
	case float64:
		if typed > 0 {
			return int(typed)
		}
	case map[string]any:
		for _, key := range keys {
			if nested, ok := typed[key].(float64); ok && nested > 0 {
				return int(nested)
			}
		}
	}
	return 0
}

func firstString(fields map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := fields[key].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func firstInt(fields map[string]any, keys ...string) int {
	for _, key := range keys {
		if value, ok := fields[key].(float64); ok && value > 0 {
			return int(value)
		}
	}
	return 0
}

func truthy(value any) bool {
	flag, ok := value.(bool)
	return ok && flag
}

func summarizeBody(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > 512 {
		text = text[:512]
	}
	return text
}

// FetchChatCatalogue reads every chat channel's catalogue through the batch
// endpoint the CN desktop IDE uses. When the batch call fails it falls back to
// the single-channel detail param so existing accounts keep working.
func (c *ModelClient) FetchChatCatalogue(ctx context.Context, baseURL string, id AgentHeaders) (*FetchResult, error) {
	result, errBatch := c.FetchBatchCatalogue(ctx, baseURL, id)
	if errBatch == nil && len(result.Models) > 0 {
		return result, nil
	}
	fallback, errFallback := c.FetchCatalogue(ctx, baseURL, id)
	if errFallback != nil {
		if errBatch != nil {
			return nil, errBatch
		}
		return nil, errFallback
	}
	return fallback, nil
}

type batchFunctionGroup struct {
	Function       string            `json:"function"`
	ConfigInfoList []json.RawMessage `json:"config_info_list"`
}

type batchDetailParamResponse struct {
	Code            json.Number          `json:"code"`
	Message         string               `json:"message"`
	Error           any                  `json:"error"`
	FunctionConfigs []batchFunctionGroup `json:"function_configs"`
	Data            *struct {
		FunctionConfigs []batchFunctionGroup `json:"function_configs"`
	} `json:"data"`
}

// FetchBatchCatalogue posts the full function list and parses every chat
// channel's catalogue from the response.
func (c *ModelClient) FetchBatchCatalogue(ctx context.Context, baseURL string, id AgentHeaders) (*FetchResult, error) {
	if strings.TrimSpace(id.AccessToken) == "" {
		return nil, fmt.Errorf("trae: access token is required")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = AgentHost
	}
	payload, errMarshal := json.Marshal(map[string]any{
		"functions":                 catalogFunctions,
		"agent_type":                "",
		"current_config_info":       map[string]any{"config_name": "", "is_custom_model": false},
		"mode_type":                 0,
		"access_type":               0,
		"ab_force_vids":             "",
		"ab_autotest_advanced_mode": 0,
		"show_custom_model":         true,
	})
	if errMarshal != nil {
		return nil, errMarshal
	}
	request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, base+BatchDetailParamPath, bytes.NewReader(payload))
	if errRequest != nil {
		return nil, errRequest
	}
	ApplyAgentHeaders(request, id, false)
	ApplyDesktopHeaders(request, id)
	resp, errDo := c.httpClient.Do(request)
	if errDo != nil {
		return nil, fmt.Errorf("trae: model list request failed: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("trae: close model list body: %v", errClose)
		}
	}()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if errRead != nil {
		return nil, fmt.Errorf("trae: read model list: %w", errRead)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("trae: model list HTTP %d: %s", resp.StatusCode, summarizeBody(raw))
	}
	models, errParse := ParseBatchDetailParam(raw)
	if errParse != nil {
		return nil, errParse
	}
	return &FetchResult{Models: models, Raw: raw}, nil
}

// ParseBatchDetailParam decodes batch_get_detail_param output. Rows are
// filtered to callable chat models and deduplicated by config_name, preferring
// the channel priority order and wider context windows.
func ParseBatchDetailParam(raw []byte) ([]Model, error) {
	var envelope batchDetailParamResponse
	if errUnmarshal := json.Unmarshal(bytes.TrimSpace(raw), &envelope); errUnmarshal != nil {
		return nil, fmt.Errorf("trae: decode batch detail param: %w", errUnmarshal)
	}
	if code := strings.TrimSpace(envelope.Code.String()); code != "" && code != "0" {
		return nil, fmt.Errorf("trae: detail param error (code %s): %s", code, strings.TrimSpace(envelope.Message))
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("trae: detail param error: %s", summarizeBody(raw))
	}
	groups := envelope.FunctionConfigs
	if len(groups) == 0 && envelope.Data != nil {
		groups = envelope.Data.FunctionConfigs
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("trae: detail param response has no function configs")
	}
	rank := make(map[string]int, len(chatChannels))
	for i, channel := range chatChannels {
		rank[channel] = i
	}
	ordered := make([]batchFunctionGroup, 0, len(groups))
	for _, group := range groups {
		if _, ok := rank[strings.TrimSpace(group.Function)]; ok {
			ordered = append(ordered, group)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return rank[strings.TrimSpace(ordered[i].Function)] < rank[strings.TrimSpace(ordered[j].Function)]
	})
	byID := make(map[string]Model)
	order := make([]string, 0)
	for _, group := range ordered {
		channel := strings.TrimSpace(group.Function)
		for _, entry := range group.ConfigInfoList {
			model, ok := parseCatalogueEntry(entry, channel)
			if !ok {
				continue
			}
			incumbent, exists := byID[model.ID]
			if !exists {
				byID[model.ID] = model
				order = append(order, model.ID)
				continue
			}
			if preferCatalogueRow(model, incumbent) {
				byID[model.ID] = model
			}
		}
	}
	models := make([]Model, 0, len(order))
	for _, id := range order {
		models = append(models, byID[id])
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("trae: detail param response has no usable chat models")
	}
	return models, nil
}

func preferCatalogueRow(candidate, incumbent Model) bool {
	if candidate.ContextLimit != incumbent.ContextLimit {
		return candidate.ContextLimit > incumbent.ContextLimit
	}
	return routeDetailScore(candidate) > routeDetailScore(incumbent)
}

func routeDetailScore(model Model) int {
	score := 0
	if model.RawModelName != "" {
		score++
	}
	if model.MaxTokens > 0 {
		score++
	}
	if model.Multimodal {
		score++
	}
	return score
}

// randomUUID returns a random request-scoped tracing id.
func randomUUID() string { return uuid.NewString() }

// randomHexString returns 2*n random lowercase hex characters.
func randomHexString(n int) string {
	value, errValue := randomHex(n)
	if errValue != nil {
		return ""
	}
	return value
}
