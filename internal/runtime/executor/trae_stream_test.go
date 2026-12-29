package executor

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestTraeRefusalEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		http       int
		body, hint string
		status     int
		stop       bool
		retry      time.Duration
	}{
		{"expired", 403, `{"ResponseMetadata":{"Error":{"Code":"1001"}}}`, "", 401, false, -1},
		{"in-band expired", 200, `data: {"error":{"code":1001}}`, "", 401, false, -1},
		{"plan", 200, `data: {"code":403,"ResponseMetadata":{"Error":{"Code":"1005"}}}`, "", 403, true, -1},
		{"plain plan", 429, `error code=1005`, "5", 403, true, -1},
		{"quota", 429, `{"code":4008,"error":{"code":403}}`, "2", 429, false, time.Hour},
		{"symbolic", 200, `data: {"Code":"insufficient_quota"}`, "", 429, false, time.Hour},
		{"identity", 200, `data: {"ResponseMetadata":{"Error":{"Code":4011,"Message":"verification required"}}}`, "", 429, false, time.Minute},
		{"explicit zero", 200, `data: {"code":4011}`, "0", 429, false, 0},
		{"soft cap", 200, `data: {"error":"HTTP 429"}`, "7200", 429, false, 30 * time.Minute},
		{"denial", 200, `data: {"ResponseMetadata":{"Error":{"Code":4011}},"message":"access_rejected [U002]"}`, "40", 403, true, -1},
		{"edge", 444, `{"code":4008}`, "", 444, true, -1},
		{"embedded edge", 200, `data: {"error":{"message":"HTTP error: 444"}}`, "", 444, true, -1},
		{"too large", 200, `data: {"error":{"message":"EntryTooBig"}}`, "", 413, true, -1},
		{"trace is not an error code", 503, `{"message":"quota service failed","trace":{"code":4008}}`, "", 503, false, -1},
		{"usage after refusal", 200, "data: {\"code\":4008}\n\nevent: token_usage\ndata: {\"totalTokens\":5}\n\n", "", 429, true, -1},
		{"output inside refusal", 403, `{"error":{"code":4011,"response":"partial"}}`, "", 429, true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runTraeMock(t, &config.Config{}, "glm-5.3", traeTestPrompt, sdktranslator.FormatOpenAI, true, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", tc.hint)
				w.WriteHeader(tc.http)
				_, _ = io.WriteString(w, tc.body)
			})
			e, ok := err.(traeStatusError)
			if !ok || out != "" || e.StatusCode() != tc.status || e.IsRequestScoped() != tc.stop || e.IsRequestStop() != tc.stop {
				t.Fatalf("output %q error %#v", out, err)
			}
			if delay := e.RetryAfter(); (delay == nil) != (tc.retry < 0) || delay != nil && *delay != tc.retry {
				t.Fatalf("retry delay %v, want %v", delay, tc.retry)
			}
		})
	}
}

func TestTraeSplitDataAndCumulativeUsage(t *testing.T) {
	out, err := runTraeMock(t, &config.Config{}, "glm-5.3", traeTestPrompt, sdktranslator.FormatOpenAI, false, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `event: output
data: {"code":200,"response":"hel
data: lo"}

event: token_usage
data: {"cached_tokens":30,"usage":{"cacheReadInputTokens":"10","outputTokens":6}}

data: {"data":{"usage":{"input_tokens":20,"output_tokens_details":{"reasoning_tokens":4}}}}

event: done
data: {"usage":{"promptTokens":15,"completion_tokens":2,"reasoningTokens":1}}`)
	})
	doc := ojson.NewDocString(out)
	usage := doc.Get("usage")
	if err != nil || doc.Get("choices.0.message.content").String() != "hello" || usage.Get("prompt_tokens").Int() != 20 || usage.Get("completion_tokens").Int() != 6 || usage.Get("total_tokens").Int() != 26 || usage.Get("prompt_tokens_details.cached_tokens").Int() != 10 || usage.Get("completion_tokens_details.reasoning_tokens").Int() != 4 {
		t.Fatalf("output %s error %v", out, err)
	}
}

func TestTraeToolSnapshotsAndIdentity(t *testing.T) {
	const input = `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
	for _, tc := range []struct{ name, fragments, want string }{
		{"late index and snapshot", `data: {"tool_calls":[{"tool_call_id":"a","function_call":{"name":"lookup","arguments":"{\"x\":"}}]}
data: {"tool_calls":[{"index":3,"function":{"arguments":"{\"x\":1}"}}]}`, `{"x":1}`},
		{"nested prefix", `data: {"tool_calls":[{"id":"a","function":{"name":"lookup","arguments":"{\"x\":"}}]}
data: {"tool_calls":[{"id":"a","function":{"arguments":"{\"x\":1}"}}]}
data: {"tool_calls":[{"id":"a","function":{"arguments":"}"}}]}`, `{"x":{"x":1}}`},
		{"no arguments", `data: {"tool_calls":[{"id":"a","function":{"name":"lookup"}}]}`, `{}`},
		{"conflicting IDs", `data: {"tool_calls":[{"id":"a","tool_call_id":"b","function":{"name":"lookup","arguments":{}}}]}`, ""},
		{"conflicting names", `data: {"tool_calls":[{"id":"a","function":{"name":"other"}},{"id":"a","function":{"name":"lookup","arguments":{}}}]}`, ""},
		{"ambiguous", `data: {"tool_calls":[{"id":"a","function":{"name":"lookup"}},{"id":"b","function":{"name":"lookup"}}]}
data: {"tool_calls":[{"function":{"arguments":"{}"}}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runTraeMock(t, &config.Config{}, "glm-5.3", input, sdktranslator.FormatOpenAI, false, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.fragments+"\n\nevent: done\n\n")
			})
			if tc.want == "" {
				if err == nil || out != "" {
					t.Fatalf("unsafe call: %s, %v", out, err)
				}
				return
			}
			call := ojson.NewDocString(out).Get("choices.0.message.tool_calls.0")
			if err != nil || call.Get("id").String() != "a" || call.Get("function.arguments").String() != tc.want {
				t.Fatalf("output %s error %v", out, err)
			}
		})
	}
}

func TestTrae1214ReasoningTerminal(t *testing.T) {
	const model = "deepseek-v4.1-flash-1214"
	for _, tc := range []struct {
		name, terminal     string
		diagnostic, length bool
	}{
		{"stop", "event: done\ndata: {\"finish_reason\":\"stop\"}", true, false},
		{"bare done", "event: done\n\n", true, false},
		{"truncated", "event: done\n", false, false},
		{"length", "event: done\ndata: {\"finish_reason\":\"length\"}", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runTraeMock(t, &config.Config{}, model, traeTestPrompt, sdktranslator.FormatOpenAI, true, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "data: {\"reasoning_content\":\"thinking\"}\n\ndata: {\"usage\":{\"outputTokens\":8}}\n\n"+tc.terminal)
			})
			if !strings.Contains(out, `"reasoning_content":"thinking"`) {
				t.Fatal(out, err)
			}
			if tc.diagnostic && !strings.Contains(out, `"completion_tokens":8`) {
				t.Fatal(out, err)
			}
			if tc.length {
				if err != nil || !strings.Contains(out, `"finish_reason":"length"`) {
					t.Fatal(out, err)
				}
				return
			}
			e, ok := err.(traeStatusError)
			if !ok || !e.IsRequestStop() || strings.Contains(e.Error(), "TRAE_REASONING_ONLY") != tc.diagnostic || strings.Contains(out, `"finish_reason":"stop"`) {
				t.Fatalf("output %s error %v", out, err)
			}
		})
	}
}
