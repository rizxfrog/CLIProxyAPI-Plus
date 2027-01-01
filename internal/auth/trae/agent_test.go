package trae

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// cataloguePayload mirrors the live get_detail_param response: config_info_list
// rows carry config_name as the routing key, with display metadata nested under
// display_config and the window under context_window_tokens.
const cataloguePayload = `{
  "code": 0,
  "message": "",
  "allow_tenant_user_add_model": true,
  "config_info_list": [
    {"config_name":"glm-5.2","config_switch":true,"is_invisible_to_user":false,"usage":"chat_completion",
     "context_window_tokens":{"dev":200000},
     "display_config":{"display_name":"GLM-5.2","multimodal":false,"model_capability":"reasoning_model"}},
    {"config_name":"kimi-k3","config_switch":true,"is_invisible_to_user":false,
     "context_window_tokens":{"dev":200000,"max":256000},
     "display_config":{"display_name":"Kimi-K3","multimodal":true}},
    {"config_name":"glm-5.2","config_switch":true,"display_config":{"display_name":"duplicate"}},
    {"config_name":"computer_use_subagent","is_invisible_to_user":true,"config_switch":true},
    {"config_name":"custom_model_placeholder","config_switch":true,"is_custom_model":false,"display_config":{"display_name":""}},
    {"config_name":"custom_model_unbound","config_switch":true,"display_config":{"display_name":""}},
    {"config_name":"disabled-model","config_switch":false},
    {"display_config":{"display_name":"no routing key"}}
  ]
}`

func TestParseDetailParamKeepsRoutableRowsOnly(t *testing.T) {
	models, errParse := ParseDetailParam([]byte(cataloguePayload))
	if errParse != nil {
		t.Fatalf("ParseDetailParam: %v", errParse)
	}
	if len(models) != 3 {
		t.Fatalf("models = %+v, want 3 routable rows", models)
	}
	if models[0].ID != "glm-5.2" || models[0].DisplayName != "GLM-5.2" {
		t.Fatalf("first model = %+v", models[0])
	}
	if models[0].ContextLimit != 200000 || models[0].Multimodal {
		t.Fatalf("glm-5.2 metadata = %+v", models[0])
	}
	// dev is the regular route window; max only applies when Max mode is on.
	if models[1].ID != "kimi-k3" || models[1].ContextLimit != 200000 || !models[1].Multimodal {
		t.Fatalf("kimi-k3 metadata = %+v", models[1])
	}
	// An empty display_name falls back to the routing key.
	if models[2].ID != "custom_model_placeholder" || models[2].DisplayName != "custom_model_placeholder" {
		t.Fatalf("placeholder fallback = %+v", models[2])
	}
}

func TestParseDetailParamRejectsGatewayErrorCode(t *testing.T) {
	_, errParse := ParseDetailParam([]byte(`{"code":1001,"message":"not able to authenticate you","config_info_list":[]}`))
	if errParse == nil {
		t.Fatal("expected a non-zero gateway code to be an error")
	}
}

// The explicitly requested single-channel catalogue still uses desktop auth.
func TestFetchCatalogueSendsDesktopIdentity(t *testing.T) {
	var gotPath, gotMethod, gotBody string
	var gotHeader http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotHeader = r.URL.Path, r.Method, r.Header.Clone()
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_, _ = w.Write([]byte(`{"code":0,"config_info_list":[{"config_name":"glm-5.3","config_switch":true,"display_config":{"display_name":"GLM-5.3"}}]}`))
	}))
	defer server.Close()

	client := NewModelClient(nil, "")
	fetched, errFetch := client.FetchCatalogue(context.Background(), server.URL, AgentHeaders{
		AccessToken: "jwt-token",
		UID:         "3273661518457721",
		MachineID:   strings.Repeat("a", 64),
		DeviceID:    "123456789012345",
	})
	if errFetch != nil {
		t.Fatalf("FetchCatalogue: %v", errFetch)
	}
	if len(fetched.Models) != 1 || fetched.Models[0].ID != "glm-5.3" {
		t.Fatalf("models = %+v", fetched.Models)
	}
	if !strings.Contains(string(fetched.Raw), "config_info_list") {
		t.Fatalf("raw payload not preserved: %q", fetched.Raw)
	}
	if gotMethod != http.MethodPost || gotPath != DetailParamPath {
		t.Fatalf("request = %s %s, want POST %s", gotMethod, gotPath, DetailParamPath)
	}
	if !strings.Contains(gotBody, `"function":"solo_work_lite"`) || !strings.Contains(gotBody, `"need_prompt":false`) {
		t.Fatalf("request body = %s, want solo_work_lite with need_prompt=false", gotBody)
	}
	for header, want := range map[string]string{
		"Authorization":        "Cloud-IDE-JWT jwt-token",
		"X-Ide-Token":          "jwt-token",
		"X-App-Id":             AppID,
		"X-Ide-Version":        IdeVersion,
		"X-Ide-Version-Code":   IdeVersionCode,
		"X-Machine-Id":         strings.Repeat("a", 64),
		"X-Device-Id":          "123456789012345",
		"Request-Traffic-Type": "prod",
	} {
		if got := gotHeader.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestFetchCatalogueSurfacesHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":1001,"message":"unauthenticated"}`))
	}))
	defer server.Close()

	client := NewModelClient(nil, "")
	if _, errFetch := client.FetchCatalogue(context.Background(), server.URL, AgentHeaders{AccessToken: "expired"}); errFetch == nil {
		t.Fatal("expected a 401 to be an error")
	}
}

// TestParseDetailParamAcceptsFlatContextWindow keeps older payloads working: the
// window may arrive as a plain number instead of the {dev,max} object the
// desktop client renders.
func TestParseDetailParamAcceptsFlatContextWindow(t *testing.T) {
	models, errParse := ParseDetailParam([]byte(`{"code":0,"config_info_list":[
		{"config_name":"glm-5.2","config_switch":true,"context_window_tokens":180000},
		{"config_name":"kimi-k3","config_switch":true,"max_tokens":150000}
	]}`))
	if errParse != nil {
		t.Fatalf("ParseDetailParam: %v", errParse)
	}
	if len(models) != 2 {
		t.Fatalf("models = %+v", models)
	}
	if models[0].ContextLimit != 180000 {
		t.Fatalf("flat context_window_tokens = %d, want 180000", models[0].ContextLimit)
	}
	if models[1].ContextLimit != 150000 {
		t.Fatalf("max_tokens fallback = %d, want 150000", models[1].ContextLimit)
	}
}

func TestParseBatchDetailParamKeepsChatChannels(t *testing.T) {
	payload := `{
	  "function_configs": [
	    {"function":"chat","config_info_list":[{"config_name":"builder-only","usage":"chat_completion"}]},
	    {"function":"solo_work_lite","config_info_list":[
	      {"config_name":"kimi-k3","config_switch":true,"usage":"chat_completion",
	       "context_window_tokens":{"dev":128000,"max":200000},
	       "model_detail_list":[{"model_name":"kimi-k3__dev","max_tokens":65536},{"model_name":"kimi-k3__max","max_tokens":131072}],
	       "display_config":{"display_name":"Kimi-K3","multimodal":true}},
	      {"config_name":"custom_model_x","config_switch":true},
	      {"config_name":"disabled","config_switch":false},
	      {"config_name":"summary","usage":"summary"}
	    ]},
	    {"function":"solo_agent_remote","config_info_list":[
	      {"config_name":"glm-5.3","config_switch":true,"context_window_tokens":{"dev":160000},
	       "display_config":{"display_name":"GLM-5.3 agent"}},
	      {"config_name":"doubao-seed-code","config_switch":true,"usage":"chat_completion"}
	    ]}
	  ]
	}`
	models, errParse := ParseBatchDetailParam([]byte(payload))
	if errParse != nil {
		t.Fatalf("ParseBatchDetailParam: %v", errParse)
	}
	if len(models) != 3 {
		t.Fatalf("models = %+v, want kimi-k3, glm-5.3 and doubao-seed-code", models)
	}
	kimi := models[0]
	if kimi.ID != "kimi-k3" || kimi.Function != "solo_work_lite" || kimi.RawModelName != "kimi-k3__dev" || kimi.MaxTokens != 65536 || kimi.ContextLimit != 128000 || !kimi.Multimodal {
		t.Fatalf("kimi-k3 = %+v", kimi)
	}
	// solo_agent_remote publishes a wider window for the same id, so it wins.
	if models[1].ID != "glm-5.3" || models[1].Function != "solo_agent_remote" || models[1].ContextLimit != 160000 {
		t.Fatalf("glm-5.3 = %+v", models[1])
	}
	if models[2].ID != "doubao-seed-code" || models[2].Function != "solo_agent_remote" {
		t.Fatalf("doubao = %+v", models[2])
	}
}

const chatCatalogueFixture = `{"function_configs":[{"function":"solo_work_lite","config_info_list":[{"config_name":"glm-5.3","config_switch":true,"usage":"chat_completion"}]}]}`

func TestFetchChatCatalogueUsesBatchEndpoint(t *testing.T) {
	client := NewModelClient(nil, "")
	client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != "https://custom.invalid/prefix/api/ide/v1/batch_get_detail_param" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		row := ojson.ParseBytes(body)
		const functions = `["personal_assistant","assistant","solo_agent","solo_agent_lite","solo_coder","solo_agent_remote","solo_work_lite","solo_work_remote","solo_design_lite","solo_design_remote","builder"]`
		if row.Get("functions").Raw != functions || row.Get("access_type").Raw != "1" ||
			row.Get("show_custom_model").Exists() || row.Get("current_config_info.is_custom_model").Type != ojson.False {
			t.Fatalf("unexpected batch payload: %s", body)
		}
		checkDesktopRequest(t, r.Header)
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("X-Plugin-Channel") != "icube-ai" ||
			r.Header.Get("Referer") != "https://trae-api-cn.mchost.guru/api/ide/v1/batch_get_detail_param" {
			t.Fatalf("incorrect catalogue headers: %v", r.Header)
		}
		var wire bytes.Buffer
		w := gzip.NewWriter(&wire)
		if _, err = io.WriteString(w, chatCatalogueFixture); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(&wire)}, nil
	})
	result, err := client.FetchChatCatalogue(t.Context(), " https://custom.invalid/prefix/ ", AgentHeaders{AccessToken: "test"})
	if err != nil || len(result.Models) != 1 || result.Models[0].ID != "glm-5.3" || string(result.Raw) != chatCatalogueFixture {
		t.Fatalf("batch catalogue = %+v %v", result, err)
	}
}

func checkDesktopRequest(t *testing.T, h http.Header) {
	t.Helper()
	for k, want := range map[string]string{
		"Authorization": "Cloud-IDE-JWT test", "X-Ide-Token": "test", "User-Agent": "TraeClient/TTNet",
		"App-Version": "3.4.38", "X-App-Version": "3.4.38", "X-Ide-Version": "3.4.38",
		"X-Ide-Version-Code": "20261124", "X-App-Version-Code": "20261124",
		"Package-Type": "stable_cn", "X-Bridge-Transport": "aha", "X-Harness": "1", "X-Agent-Host-Type": "0",
		"X-Lgw-Req-Sdk-Type": "3", "X-Lscbd-Aid": "787976", "X-Lscbd-Platform": "windows",
		"Accept-Encoding": "gzip, deflate, br, zstd", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Site": "cross-site",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	trace := h.Get("X-Custom-Trace-Id")
	if len(trace) != 32 || !strings.HasPrefix(h.Get("Traceparent"), "00-"+trace+"-") ||
		h.Get("X-Tt-Trace-Id") != h.Get("Traceparent") || !strings.HasPrefix(h.Get("X-Flow-Traceparent"), "04-"+trace+"-") ||
		!strings.HasPrefix(h.Get("X-Request-Id"), "req_") {
		t.Error("expected correlated request trace headers")
	}
	for _, key := range []string{"X-Cloudide-Token", "X-Uid", "X-Helios", "X-Medusa", "X-Neptune"} {
		if _, ok := h[http.CanonicalHeaderKey(key)]; ok {
			t.Errorf("unexpected %s", key)
		}
	}
}

func TestTraeGenerationHeaders(t *testing.T) {
	for _, path := range []string{GeneratePath, StopPath, TaskPath, ""} {
		r := httptest.NewRequest(http.MethodPost, GenerationHost+path, nil)
		ApplyGenerationHeaders(r, AgentHeaders{AccessToken: "test", UID: "42"}, path)
		h := r.Header
		if h.Get("Authorization") != "Cloud-IDE-JWT test" || h.Get("X-Ide-Token") != "test" || h.Get("X-Trae-Request-Id") == "" {
			t.Fatalf("missing agent authentication or tracing for %s", path)
		}
		if path == TaskPath || path == "" {
			if h.Get("X-Uid") != "42" || h.Get("X-Cloudide-Token") != "test" || h.Get("X-Ide-Version") != IdeVersion {
				t.Fatalf("wrong task identity for %s", path)
			}
		} else if h.Get("X-Ide-Version") != "3.4.44" || h.Get("X-App-Version-Code") != "20261222" || h.Get("Referer") != AgentHost+GeneratePath {
			t.Fatalf("wrong V5 identity for %s", path)
		}
	}
}

func TestFetchChatCatalogueHostFallback(t *testing.T) {
	for _, tc := range []struct {
		name, base string
		status     int
	}{
		{"network", "", 0},
		{"server", AgentHost + "/", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewModelClient(nil, "")
			var calls int
			var firstRequestID string
			client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if r.URL.String() != "https://api5-normal.mchost.guru"+BatchDetailParamPath {
						t.Fatalf("unexpected first endpoint %s", r.URL)
					}
					firstRequestID = r.Header.Get("X-Request-Id")
					if tc.status == 0 {
						return nil, errors.New("network unavailable")
					}
					return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
				}
				if calls != 2 || r.URL.String() != AgentHost+BatchDetailParamPath || r.Header.Get("X-Request-Id") == firstRequestID {
					t.Fatalf("unexpected retry #%d: %s", calls, r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(chatCatalogueFixture))}, nil
			})
			got, err := client.FetchChatCatalogue(t.Context(), tc.base, AgentHeaders{AccessToken: "test"})
			if err != nil || calls != 2 || len(got.Models) != 1 || got.Models[0].ID != "glm-5.3" {
				t.Fatalf("calls=%d, result=%+v, err=%v", calls, got, err)
			}
		})
	}
}

func TestFetchChatCatalogueDoesNotMaskDenials(t *testing.T) {
	for _, tc := range []struct {
		name, base, body string
		status           int
	}{
		{"unauthorized", "", "", 401},
		{"forbidden", "", "", 403},
		{"rate_limited", AgentHost, "", 429},
		{"edge_blocked", "", "", 444},
		{"custom_server_error", "https://custom.invalid", "", 503},
		{"denied_envelope", "", `{"code":4011,"function_configs":[]}`, 200},
		{"malformed", "", "{", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewModelClient(nil, "")
			calls := 0
			client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 || r.URL.Path != BatchDetailParamPath {
					t.Fatalf("unexpected fallback to %s", r.URL)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			_, err := client.FetchChatCatalogue(t.Context(), tc.base, AgentHeaders{AccessToken: "test"})
			if calls != 1 || err == nil {
				t.Fatalf("calls=%d, err=%v", calls, err)
			}
			var status interface{ StatusCode() int }
			if tc.status >= 400 && (!errors.As(err, &status) || status.StatusCode() != tc.status) {
				t.Fatalf("lost upstream status: %v", err)
			}
		})
	}
}

func TestFetchChatCatalogueStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := NewModelClient(nil, "")
	calls := 0
	client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, r.Context().Err()
	})
	_, err := client.FetchChatCatalogue(ctx, "", AgentHeaders{AccessToken: "test"})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("calls=%d, err=%v", calls, err)
	}
}

func TestDesktopBodyLimitAppliesAfterDecoding(t *testing.T) {
	var wire bytes.Buffer
	w := gzip.NewWriter(&wire)
	if _, err := io.WriteString(w, strings.Repeat(" ", 256)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(&wire)}
	if _, err := readDesktopBody(resp, 64); err == nil {
		t.Fatal("accepted decoded body exceeding limit")
	}
}

func TestFetchChatCataloguePreservesExplicitEmpty(t *testing.T) {
	client := NewModelClient(nil, "")
	const empty = `{"function_configs":[{"function":"solo_work_lite","config_info_list":[]}]}`
	calls := 0
	client.httpClient.Transport = traeTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(empty))}, nil
	})
	got, err := client.FetchChatCatalogue(t.Context(), "", AgentHeaders{AccessToken: "test"})
	if err != nil || calls != 1 || len(got.Models) != 0 || string(got.Raw) != empty {
		t.Fatalf("calls=%d, result=%+v, err=%v", calls, got, err)
	}
}
