package trae

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestTraeCatalogueSelectsOneCompleteRoute(t *testing.T) {
	const catalogue = `{"data":{"function_configs":[
		{"function":"solo_agent","config_info_list":[
			{"config_name":"m","context_window_tokens":{"dev":200000},"reasoning_effort_config":{"options":[{"openclawLevel":"high"}]},"model_detail_list":[{"model_name":"normal__dev","max_tokens":65536}]},
			{"config_name":"disabled","status":false},
			{"config_name":"custom","display_config":{"is_custom_model":true}},
			{"config_name":"restricted","display_contact_config":"{\"access\":{\"data\":{\"identity_list\":[1]}}}"},
			{"config_name":"qwen-4-max"},
			{"config_name":"legacy","model_detail_list":[{"model_name":"untagged","max_tokens":15000}]}
		]},
		{"function":"solo_work_lite","config_info_list":[
			{"config_name":"m","context_window_tokens":{"dev":200000,"max":1500000},"display_config":{"max_mode":true,"multimodal":true},"model_detail_list":[{"model_name":"wide__max","max_tokens":"64000"}]}
		]},
		{"function":"solo_agent_remote","config_info_list":[
			{"config_name":"m","context_window_tokens":{"dev":500000,"max":1000000},"display_config":{"max_mode":true},"display_contact_config":{"access":{"data":{"identity_list":[2]}}}}
		]}
	]}}`
	for _, tc := range []struct {
		mode, models string
		max          bool
	}{
		{"", "", false}, {"true", "other", false}, {"yes", "other, m", true}, {"1", "*", true},
	} {
		t.Run(tc.mode+tc.models, func(t *testing.T) {
			t.Setenv("DSH_TRAE_MAX_MODE", tc.mode)
			t.Setenv("DSH_TRAE_MAX_MODELS", tc.models)
			t.Setenv("DSH_TRAE_MAX_COMPLETION_TOKENS", "")
			models, err := ParseBatchDetailParam([]byte(catalogue))
			if err != nil || len(models) != 2 || models[1].ID != "legacy" || models[1].RawModelName != "" || models[1].MaxTokens != 15000 {
				t.Fatalf("models %+v err=%v", models, err)
			}
			r := models[0].Route()
			if tc.max {
				if !r.MaxMode || !r.Multimodal || r.Function != "solo_work_lite" || r.ContextWindow != 1000000 || r.RawModelName != "wide__max" || r.MaxOutputTokens != 64000 {
					t.Fatal(r)
				}
			} else if r.MaxMode || r.Multimodal || r.Function != "solo_agent" || r.ContextWindow != 200000 || r.RawModelName != "normal__dev" || r.MaxOutputTokens != 32000 || len(models[0].ReasoningLevels) != 1 {
				t.Fatal(r)
			}
		})
	}
}

func TestTraeCatalogueRejectsMalformedButAcceptsEmpty(t *testing.T) {
	for _, input := range []string{
		`{"function_configs":[]}`, `{"function_configs":[{"function":"solo_agent","config_info_list":[{}]}]}`,
		`{"data":{"code":4011,"function_configs":[{"function":"solo_agent","config_info_list":[]}]}}`,
		`{"success":false,"function_configs":[{"function":"solo_agent","config_info_list":[]}]}`,
	} {
		if _, err := ParseBatchDetailParam([]byte(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	models, err := ParseBatchDetailParam([]byte(`{"function_configs":[{"function":"solo_agent","config_info_list":[]}]}`))
	if err != nil || len(models) != 0 {
		t.Fatalf("empty models=%v err=%v", models, err)
	}
	key := t.Name()
	t.Cleanup(func() { modelRoutes.Delete(key) })
	RememberModelRoutes(key, []Model{{ID: "old", Function: "solo_agent"}})
	RememberModelRoutes(key, models)
	if _, err = ResolveModelRoute(t.Context(), key, "old"); err == nil {
		t.Fatal("empty snapshot still routes removed model")
	}
}

func TestTraeInitialCatalogueAndLegacySession(t *testing.T) {
	key := t.Name()
	t.Cleanup(func() { modelRoutes.Delete(key) })
	finish := BeginCatalogueProbe(key)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ResolveModelRoute(ctx, key, "m"); !errors.Is(err, context.Canceled) {
		t.Errorf("initial probe ignored cancellation: %v", err)
	}
	RememberModelRoutes(key, []Model{{ID: "m", Function: "code_review_summary", RawModelName: "m__dev"}})
	finish()
	r, err := ResolveModelRoute(t.Context(), key, "solo_agent_1__m__dev")
	if err != nil || r.Function != "code_review_summary" || r.ModelID != "m" || r.RawModelName != "" {
		t.Fatal(r, err)
	}
	for _, id := range []AgentHeaders{{UID: "user"}, {MachineID: `a"b`, DeviceID: "c"}} {
		for _, session := range []string{"one", "two", "three", "four"} {
			u, err := uuid.Parse(ConversationID(id, session))
			if err != nil || u.Version() != 5 || u.Variant() != uuid.RFC4122 {
				t.Fatal(u, err)
			}
		}
	}
}

func TestTraeBatchSchemaRedactsCredentials(t *testing.T) {
	report := DescribeModelList([]byte(`{"function_configs":[{"function":"solo_agent","config_info_list":[{"config_name":"m","context_window_tokens":{"dev":200000},"access_token":"secret"}]}]}`))
	if report.RowCount != 1 || report.Parsed != 1 || len(report.Anomalies) > 0 || strings.Contains(report.String(), "secret") {
		t.Fatal(report)
	}
}
