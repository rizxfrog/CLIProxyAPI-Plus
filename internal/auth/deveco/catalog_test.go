package deveco

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

type catalogTransport func(*http.Request) (int, string)

func (f catalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body := f(req)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Location": {"https://redirect.invalid/"}}}, nil
}

func TestDevEcoAccountCatalog(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	meta := map[string]any{"access_token": "synthetic"}
	status := 200
	body := `{"code":200,"body":{"inner_models":[{"task_default_model_map":{"blacklist":"alpha"},"model_configs":[{"model_id":"alpha","context_window":64000,"output":"12000","input_modalities":["text","image","other"],"tool_call_mode":"tool_calls","thinking_mode":"on","reasoning_effort":"{\"level\":[\"low\",\"high\"],\"default\":\"high\"}"},{"model_id":"hidden"}]},{"task_default_model_map":{"blacklist":"foo, hidden "},"model_configs":[{"model_id":"alpha"},{"model_id":"beta","reasoning_effort":"[\"low\"]"},{"model_id":"gamma","thinking_mode":"on","reasoning_effort":"[\"low\"]"}]}]}}`
	client := &http.Client{Transport: catalogTransport(func(req *http.Request) (int, string) {
		if req.Method != "GET" || req.URL.String() != BaseURL+"/codeGenie/modelConfig?localVersion=0&pluginVersion=CLI.0.3.1-stable" || req.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal("unexpected model request")
		}
		return status, body
	})}
	if err := UpdateCatalog(t.Context(), client, meta); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var loaded map[string]any
	if err = json.Unmarshal(encoded, &loaded); err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range []map[string]any{meta, loaded} {
		all := Models(snapshot)
		if len(all) != 3 || all[0].ID != "alpha" || all[1].ID != "beta" || all[2].ID != "gamma" {
			t.Fatalf("models = %+v", all)
		}
		a, b, g := all[0], all[1], all[2]
		if !a.Tools || !a.Thinking || a.DefaultEffort != "high" || a.Context != 64000 || a.Output != 12000 || !slices.Equal(a.Inputs, []string{"TEXT", "IMAGE"}) || !slices.Equal(a.Levels, []string{"low", "high"}) {
			t.Fatalf("alpha=%+v", a)
		}
		if b.Thinking || b.Tools || len(b.Levels) != 0 || b.Context != 32768 || b.Output != 8192 || !slices.Equal(b.Inputs, []string{"TEXT"}) || !slices.Equal(g.Levels, []string{"low"}) || g.DefaultEffort != "" {
			t.Fatalf("unexpected defaults %+v %+v", b, g)
		}
	}
	for _, status = range []int{302, 500, 200} {
		body = `{"code":200,"body":{}}`
		if err := UpdateCatalog(t.Context(), client, meta); err == nil || len(Models(meta)) != 3 {
			t.Fatal("failed discovery replaced catalog")
		}
	}
	body = `{"code":200,"body":{"inner_models":[]}}`
	if err := UpdateCatalog(t.Context(), client, meta); err != nil || len(Models(meta)) != 0 {
		t.Fatalf("empty catalog failed to revoke models: %v", err)
	}
}

func TestDevEcoQuotaSources(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{200, `{"code":200,"data":{"availableCredit":"70","totalUsedCredit":30,"totalGrantedCredit":100}}`, "credits"},
		{200, `{"code":200,"data":{"availableCredit":-1}}`, "zero"},
		{200, `{"code":409}`, "tokens"}, {401, `{"code":124002}`, "tokens"}, {404, "not found", "tokens"}, {501, "", "tokens"},
		{200, `{"code":401}`, "unauthorized"}, {200, `{"errorCode":4016}`, "unauthorized"}, {403, `{"errorCode":5002}`, "unauthorized"},
		{200, `{"code":200,"data":{"availableCredit":""}}`, "error"}, {200, `{"code":200,"data":{"availableCredit":"NaN"}}`, "error"}, {500, `{"message":"sensitive"}`, "error"}, {200, `{"code":409}`, "empty"},
	} {
		t.Run(fmt.Sprintf("%d/%s", tc.status, tc.want), func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: catalogTransport(func(r *http.Request) (int, string) {
				calls++
				if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("lang") != "cn" {
					t.Fatal("wrong quota headers")
				}
				if calls == 1 {
					if r.URL.String() != BaseURL+"/codeGenie/credit/query" || r.Header.Get("Content-Type") != "application/json;charset=UTF-8" {
						t.Fatal("wrong wallet request")
					}
					return tc.status, tc.body
				}
				if (tc.want != "tokens" && tc.want != "empty") || calls != 2 || r.URL.String() != BaseURL+"/sse/codeGenie/queryUsageQuota" || len(r.Header.Get("Chat-Id")) != 32 {
					t.Fatal("unexpected fallback")
				}
				if tc.want == "empty" {
					return 200, `{"data":{"userWeekly":{"enabled":true,"usage":{"t":{"total":0}}}}}`
				}
				return 200, `{"data":{"userHourly":{"enabled":true,"nextResetTime":"2026-12-04T10:00:00Z","usage":{"tokens":{"total":200,"used":50},"other":{"total":1,"used":1}}},"userWeekly":{"enabled":false},"userMonthly":{"enabled":true,"usage":{"tokens":{"total":"2500","used":0}}}}}`
			})}
			w, err := ReadQuota(t.Context(), client, "synthetic")
			switch tc.want {
			case "tokens":
				if err != nil || len(w) != 2 || w[0].Name != "Hourly" || *w[0].Used != 50 || *w[0].Total != 200 || w[0].ResetsAt.Hour() != 10 || w[1].Name != "Monthly" || *w[1].Used != 0 {
					t.Fatalf("windows=%+v %v", w, err)
				}
			case "credits":
				if err != nil || len(w) != 1 || *w[0].Balance != 70 || *w[0].Used != 30 || *w[0].Total != 100 {
					t.Fatalf("credits=%+v %v", w, err)
				}
			case "zero":
				if err != nil || *w[0].Balance != 0 || w[0].Total != nil || w[0].Used != nil {
					t.Fatalf("balance=%+v %v", w, err)
				}
			case "unauthorized":
				if err != ErrQuotaUnauthorized {
					t.Fatalf("error=%v", err)
				}
			default:
				if err == nil || err == ErrQuotaUnauthorized || strings.Contains(err.Error(), "sensitive") || w != nil {
					t.Fatalf("false quota or leaked error: %+v %v", w, err)
				}
			}
		})
	}
}

func TestDevEcoSuspension(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		message string
		wait    time.Duration
	}{
		{"account has been temporarily suspended until 2026-01-15 08:00:01", 14*24*time.Hour + time.Second},
		{"该账号已被冻结至 2026/1/1 09:15", 75 * time.Minute}, {"Account has been suspended", 24 * time.Hour},
		{"账户被封禁 2025-12-01 09:00", 10 * time.Minute}, {"帐号暂停使用至2027/01/01 13:00", 60 * 24 * time.Hour},
		{"session limit exceeded", 0}, {strings.Repeat("x", 500) + "account has been suspended", 0},
	} {
		until, ok := Suspension(tc.message, now)
		if ok != (tc.wait != 0) || (ok && !until.Equal(now.Add(tc.wait))) {
			t.Errorf("%q: %v, %v", tc.message, until, ok)
		}
	}
}
