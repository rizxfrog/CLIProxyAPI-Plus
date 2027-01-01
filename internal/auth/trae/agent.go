package trae

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
	UserAgent = "TraeClient/TTNet"

	// DeviceCPU, DeviceType, OSVersion and DeviceBrand form the stable desktop
	// device fingerprint sent with agent requests.
	DeviceCPU     = "Intel"
	DeviceType    = "windows"
	OSVersion     = "Windows 11"
	DeviceBrand   = "Default string"
	UserRegion    = "CN"
	PluginChannel = "icube-ai"

	// GenerationHost serves both agent protocols and their image upload API.
	GenerationHost = "https://api5-normal.mchost.guru"
	GeneratePath   = "/api/agent/v5/generate"
	StopPath       = "/api/agent/v5/stop"
	TaskPath       = "/api/agent/v3/create_agent_task"

	// DetailParamPath lists the models a chat function may call.
	DetailParamPath = "/api/ide/v1/get_detail_param"
	catalogueHost   = GenerationHost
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

// The CN desktop batch request is fixed. Its discovery order is distinct
// from the priority of the channels we can actually use for chat.
const batchDetailParamRequest = `{"functions":["personal_assistant","assistant","solo_agent","solo_agent_lite",` +
	`"solo_coder","solo_agent_remote","solo_work_lite","solo_work_remote","solo_design_lite","solo_design_remote","builder"],` +
	`"agent_type":"","current_config_info":{"config_name":"","is_custom_model":false},` +
	`"mode_type":0,"access_type":1,"ab_force_vids":"","ab_autotest_advanced_mode":0}`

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

// applyCNHeaders sets the desktop fields shared by chat, catalogue and check-in.
func applyCNHeaders(h http.Header, version string) {
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	h.Set("App-Version", version)
	h.Set("X-App-Version", version)
	h.Set("Package-Type", "stable_cn")
	h.Set("X-Lgw-Req-Sdk-Type", "3")
	h.Set("X-Lscbd-Aid", "787976")
	h.Set("X-Lscbd-Platform", "windows")
	h.Set("X-Device-Cpu", DeviceCPU)
	h.Set("X-Device-Type", DeviceType)
	h.Set("X-OS-Version", OSVersion)
	h.Set("X-Device-Brand", DeviceBrand)
	h.Set("X-User-Region", UserRegion)
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Sec-Fetch-Site", "cross-site")
}

// applyTraceHeaders generates correlation IDs only, never opaque security headers.
func applyTraceHeaders(h http.Header, agent bool) {
	trace := randomHexString(16)
	parent := "00-" + trace + "-" + randomHexString(8) + "-01"
	h.Set("X-Tt-Trace-Id", parent)
	if agent {
		h.Set("Traceparent", parent)
		h.Set("X-Custom-Trace-Id", trace)
		h.Set("X-Flow-Traceparent", "04-"+trace+"-"+randomHexString(8)+"-01")
		h.Set("X-Request-Id", "req_"+randomUUID())
	} else {
		h.Set("X-Request-Id", randomUUID())
	}
}

// ApplyDesktopHeaders sets the desktop-IDE identification headers.
func ApplyDesktopHeaders(req *http.Request, id AgentHeaders) {
	h := req.Header
	applyCNHeaders(h, IdeVersion)
	applyTraceHeaders(h, true)
	h.Set("X-App-Id", AppID)
	h.Set("X-Ide-Version", IdeVersion)
	h.Set("X-Ide-Version-Code", IdeVersionCode)
	h.Set("X-App-Version-Code", IdeVersionCode)
	h.Set("X-Ide-Version-Type", "stable")
	h.Set("X-Bridge-Transport", "aha")
	h.Set("X-Harness", "1")
	h.Set("X-Agent-Host-Type", "0")
	h.Set("Request-Traffic-Type", "prod")
	h.Set("X-Plugin-Channel", PluginChannel)
	h.Set("Referer", AuthorizationHost+"/")
	machine, device := DesktopIdentity(id.UID, id.MachineID, id.DeviceID)
	h.Set("X-Machine-Id", machine)
	h.Set("X-Device-Id", device)
}

// ApplyGenerationHeaders keeps the V5 build separate from V3 and catalogue requests.
func ApplyGenerationHeaders(req *http.Request, id AgentHeaders, path string) {
	ApplyAgentHeaders(req, id, path != "")
	ApplyDesktopHeaders(req, id)
	h := req.Header
	h.Set("X-OS-Version", "Windows 11 Pro")
	if path == TaskPath || path == "" {
		h.Set("X-Plugin-Channel", "stable_cn")
		h.Set("X-Cloudide-Token", id.AccessToken)
		h.Set("X-Uid", id.UID)
		h.Set("X-Trae-Request-Id", randomUUID())
		return
	}
	const version, build = "3.4.44", "20261222"
	h.Set("Accept", "*/*")
	h.Set("App-Version", version)
	h.Set("X-App-Version", version)
	h.Set("X-Ide-Version", version)
	h.Set("X-Ide-Version-Code", build)
	h.Set("X-App-Version-Code", build)
	h.Set("X-Trae-Exec-Review-Capability", "exec_review_v1")
	h.Set("X-Trae-Request-Id", "req_"+randomHexString(12))
	h.Set("X-Ss-Dp", "787976")
	h.Set("Referer", AgentHost+GeneratePath)
	h.Del("X-Plugin-Channel")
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
	RawModelName    string
	MaxMode         bool
	ReasoningLevels []string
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

// FetchCatalogue explicitly reads the legacy single-channel endpoint. Runtime
// discovery must not use it as a fallback for a rejected or empty batch.
func (c *ModelClient) FetchCatalogue(ctx context.Context, baseURL string, id AgentHeaders) (*FetchResult, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = AgentHost
	}
	const body = `{"function":"` + FunctionSoloWorkLite + `","need_prompt":false}`
	raw, _, err := c.postCatalogue(ctx, base+DetailParamPath, id, body, 4<<20)
	if err != nil {
		return nil, err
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

// FetchChatCatalogue queries the CN catalogue first. OAuth records persist
// AgentHost as their default base. Explicit custom endpoints stay isolated.
func (c *ModelClient) FetchChatCatalogue(ctx context.Context, baseURL string, id AgentHeaders) (*FetchResult, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	standard := base == "" || base == AgentHost
	if standard {
		base = catalogueHost
	}
	raw, retry, err := c.postCatalogue(ctx, base+BatchDetailParamPath, id, batchDetailParamRequest, 8<<20)
	if standard && retry && ctx.Err() == nil {
		raw, _, err = c.postCatalogue(ctx, AgentHost+BatchDetailParamPath, id, batchDetailParamRequest, 8<<20)
	}
	if err != nil {
		return nil, err
	}
	models, errParse := ParseBatchDetailParam(raw)
	if errParse != nil {
		return nil, errParse
	}
	return &FetchResult{Models: models, Raw: raw}, nil
}

type catalogueHTTPError int

func (e catalogueHTTPError) StatusCode() int { return int(e) }
func (e catalogueHTTPError) Error() string   { return fmt.Sprintf("trae: model list HTTP %d", int(e)) }

// postCatalogue allows a different host only for transport failures and 5xx.
// Neither application errors nor malformed JSON change hosts.
func (c *ModelClient) postCatalogue(ctx context.Context, endpoint string, id AgentHeaders, payload string, limit int64) ([]byte, bool, error) {
	if strings.TrimSpace(id.AccessToken) == "" {
		return nil, false, fmt.Errorf("trae: access token is required")
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(payload))
	if errRequest != nil {
		return nil, false, errRequest
	}
	ApplyAgentHeaders(req, id, false)
	ApplyDesktopHeaders(req, id)
	req.Header.Set("Referer", AgentHost+BatchDetailParamPath)
	resp, errDo := c.httpClient.Do(req)
	if errDo != nil {
		return nil, !errors.Is(errDo, context.Canceled), fmt.Errorf("trae: model list request failed: %w", errDo)
	}
	if status := resp.StatusCode; status < 200 || status >= 300 {
		closeDesktopBody(resp.Body)
		return nil, status >= 500 && status < 600, catalogueHTTPError(status)
	}
	raw, errRead := readDesktopBody(resp, limit)
	if errRead != nil {
		var networkErr net.Error
		retry := errors.As(errRead, &networkErr) || (resp.Header.Get("Content-Encoding") == "" && errors.Is(errRead, io.ErrUnexpectedEOF))
		return nil, retry, fmt.Errorf("trae: read model list: %w", errRead)
	}
	return raw, false, nil
}

// readDesktopBody limits the decoded JSON, not the compressed wire bytes.
func readDesktopBody(resp *http.Response, limit int64) ([]byte, error) {
	body, errDecode := util.DecodeContentEncoding(resp.Body, strings.Join(resp.Header.Values("Content-Encoding"), ","))
	if errDecode != nil {
		return nil, errDecode
	}
	defer closeDesktopBody(body)
	raw, errRead := io.ReadAll(io.LimitReader(body, limit+1))
	if errRead != nil {
		return nil, errRead
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("trae: decoded response exceeds %d bytes", limit)
	}
	return raw, nil
}

func closeDesktopBody(body io.Closer) {
	if errClose := body.Close(); errClose != nil {
		log.Errorf("trae: close response body: %v", errClose)
	}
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
