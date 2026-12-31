package deveco

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

const (
	BaseURL       = "https://cn.devecostudio.huawei.com"
	ClientVersion = "0.3.1-stable"
	catalogKey    = "deveco_models"
)

// Model is the entitlement and request policy for one account, not a global default.
type Model struct {
	ID              string
	Context, Output int
	Thinking, Tools bool
	DefaultEffort   string
	Levels, Inputs  []string
}

// studioRequest is only used for the fixed catalog and quota endpoints. Never
// forward a bearer to a redirect, or return raw response bodies in errors.
func studioRequest(ctx context.Context, client *http.Client, method, path, token string, headers http.Header) (int, ojson.Result, error) {
	if err := CheckRegion(); err != nil {
		return 0, ojson.Result{}, err
	}
	if token == "" {
		return 0, ojson.Result{}, errors.New("deveco: missing access token")
	}
	req, err := http.NewRequestWithContext(ctx, method, BaseURL+path, nil)
	if err != nil {
		return 0, ojson.Result{}, err
	}
	req.Header = headers
	req.Header.Set("Authorization", "Bearer "+token)
	c := *client
	c.CheckRedirect = noRedirect
	res, err := c.Do(req)
	if err != nil {
		return 0, ojson.Result{}, fmt.Errorf("deveco: studio request: %w", err)
	}
	defer func() {
		if errClose := res.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("deveco: closing studio response")
		}
	}()
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return 0, ojson.Result{}, fmt.Errorf("deveco: reading studio response: %w", err)
	}
	if len(body) > limit {
		return 0, ojson.Result{}, errors.New("deveco: oversized studio response")
	}
	if !ojson.ValidBytes(body) {
		return res.StatusCode, ojson.Result{}, nil
	}
	return res.StatusCode, ojson.ParseBytes(body), nil
}

// UpdateCatalog replaces the snapshot only after a successful account lookup.
// An explicitly empty list revokes previous routes; a failed read does not.
func UpdateCatalog(ctx context.Context, client *http.Client, metadata map[string]any) error {
	token, _ := metadata["access_token"].(string)
	status, root, err := studioRequest(ctx, client, http.MethodGet, "/codeGenie/modelConfig?localVersion=0&pluginVersion=CLI."+ClientVersion, token, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("deveco: modelConfig returned HTTP %d", status)
	}
	groups := root.Get("body.inner_models")
	if root.Get("code").Int() != 200 || !groups.IsArray() {
		return errors.New("deveco: missing model list")
	}
	rows := groups.Array()
	var excluded []string
	for i := len(rows) - 1; i >= 0; i-- {
		if defaults := rows[i].Get("task_default_model_map"); defaults.IsObject() {
			for id := range strings.SplitSeq(defaults.Get("blacklist").String(), ",") {
				excluded = append(excluded, strings.TrimSpace(id))
			}
			break
		}
	}
	catalog := make(map[string]any)
	for _, group := range rows {
		for _, item := range group.Get("model_configs").Array() {
			idField := item.Get("model_id")
			id := strings.TrimSpace(idField.String())
			if idField.Type != ojson.String || id == "" || catalog[id] != nil || slices.Contains(excluded, id) {
				continue
			}
			var inputs []any
			for _, m := range item.Get("input_modalities").Array() {
				switch m.String() {
				case "text", "audio", "image", "video", "pdf":
					inputs = append(inputs, strings.ToUpper(m.String()))
				}
			}
			if len(inputs) == 0 {
				inputs = []any{"TEXT"}
			}
			row := map[string]any{"inputs": inputs, "tools": item.Get("tool_call_mode").String() == "tool_calls", "context": item.Get("context_window").String(), "output": item.Get("output").String()}
			if item.Get("thinking_mode").String() == "on" {
				row["thinking"] = true
				if raw := item.Get("reasoning_effort"); raw.Type == ojson.String && ojson.Valid(raw.Str) {
					effort := ojson.Parse(raw.Str)
					levels := effort.Get("level")
					if effort.IsArray() {
						levels = effort
					}
					if levels.IsArray() {
						row["levels"] = levels.Value()
						row["default_effort"] = effort.Get("default").Str
					}
				}
			}
			catalog[id] = row
		}
	}
	metadata[catalogKey] = catalog
	return nil
}

func modelStrings(raw any) []string {
	values, _ := raw.([]any)
	var out []string
	for _, v := range values {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ModelFor reads the same JSON-compatible snapshot before and after a restart.
func ModelFor(metadata map[string]any, id string) (Model, bool) {
	catalog, _ := metadata[catalogKey].(map[string]any)
	row, ok := catalog[id].(map[string]any)
	if !ok {
		return Model{}, false
	}
	model := Model{ID: id, Inputs: modelStrings(row["inputs"])}
	contextSize, _ := row["context"].(string)
	output, _ := row["output"].(string)
	model.Context, _ = strconv.Atoi(contextSize)
	model.Output, _ = strconv.Atoi(output)
	if model.Context <= 0 {
		model.Context = 32768
	}
	if model.Output <= 0 {
		model.Output = 8192
	}
	model.Thinking, _ = row["thinking"].(bool)
	model.Tools, _ = row["tools"].(bool)
	if model.Thinking {
		model.Levels = modelStrings(row["levels"])
		if def, _ := row["default_effort"].(string); slices.Contains(model.Levels, def) {
			model.DefaultEffort = def
		}
	}
	return model, true
}

func Models(metadata map[string]any) []Model {
	catalog, _ := metadata[catalogKey].(map[string]any)
	models := make([]Model, 0, len(catalog))
	for _, id := range slices.Sorted(maps.Keys(catalog)) {
		if model, ok := ModelFor(metadata, id); ok {
			models = append(models, model)
		}
	}
	return models
}
