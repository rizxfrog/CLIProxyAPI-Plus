package trae

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

// ModelRoute is the upstream route and limit information of one catalogue row.
type ModelRoute struct {
	ModelID         string
	MaxMode         bool
	Multimodal      bool
	Function        string
	RawModelName    string
	ContextWindow   int
	MaxOutputTokens int
}

// CredentialValue keeps catalogue and chat lookups on the same credential
// after a token refresh. Persisted metadata wins over immutable attributes.
func CredentialValue(attributes map[string]string, metadata map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := metadata[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		if v := strings.TrimSpace(attributes[key]); v != "" {
			return v
		}
	}
	return ""
}

// GatewayOverride uses the configured URL before any saved credential hint.
func GatewayOverride(attributes map[string]string, metadata map[string]any) string {
	base := strings.TrimSpace(attributes["base_url"])
	if base == "" {
		value, _ := metadata["base_url"].(string)
		base = strings.TrimSpace(value)
	}
	return strings.TrimRight(base, "/")
}

// CatalogueAccountKey identifies the cached catalogue of one credential.
func CatalogueAccountKey(authID, baseURL, accessToken string) string {
	return fmt.Sprintf("%s|%s|%x", authID, strings.TrimRight(strings.TrimSpace(baseURL), "/"), sha256.Sum256([]byte(accessToken)))
}

var modelRoutes sync.Map   // credential key -> immutable map[string]ModelRoute
var initialProbes sync.Map // credential key -> chan struct{}

// BeginCatalogueProbe lets the first request wait for an ongoing initial
// registration instead of guessing a function while the catalogue is loading.
func BeginCatalogueProbe(key string) func() {
	done := make(chan struct{})
	if _, running := initialProbes.LoadOrStore(key, done); running {
		return nil
	}
	return func() {
		initialProbes.Delete(key)
		close(done)
	}
}

// Route returns the effective wire limits, not the unbounded catalogue values.
func (m Model) Route() ModelRoute {
	route := ModelRoute{ModelID: m.ID, Function: m.Function, RawModelName: m.RawModelName, MaxMode: m.MaxMode, Multimodal: m.Multimodal}
	if !usesRawChat(m.Function) {
		route.RawModelName = ""
	}
	route.ContextWindow = m.ContextLimit
	if route.ContextWindow <= 0 || !m.MaxMode && route.ContextWindow > DevContextTokens {
		route.ContextWindow = DevContextTokens
	}
	ceiling := DefaultMaxCompletionTokens
	if m.MaxMode && strings.HasSuffix(route.RawModelName, "__max") && m.MaxTokens > 0 && m.MaxTokens <= 64000 {
		ceiling = 64000
	}
	if limit, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DSH_TRAE_MAX_COMPLETION_TOKENS"))); err == nil && limit > 0 {
		ceiling = min(ceiling, limit)
	}
	route.MaxOutputTokens = min(ceiling, route.ContextWindow)
	if m.MaxTokens > 0 {
		route.MaxOutputTokens = min(route.MaxOutputTokens, m.MaxTokens)
	}
	return route
}

func usesRawChat(channel string) bool {
	switch channel {
	case "chat_v3", "builder_v3", "git_ai", "code_reviewer", "multimodal", "system_diagnosis":
		return true
	}
	return strings.HasPrefix(channel, "solo_")
}

// RememberModelRoutes replaces a credential's entire snapshot, including a
// successful empty catalogue. An absent snapshot still allows static fallback.
func RememberModelRoutes(accountKey string, models []Model) {
	routes := make(map[string]ModelRoute, len(models))
	for _, m := range models {
		routes[m.ID] = m.Route()
	}
	modelRoutes.Store(accountKey, routes)
}

// ResolveModelRoute never substitutes another account's route or fabricates
// a RAW detail name. A cached catalogue takes priority over legacy session IDs.
func ResolveModelRoute(ctx context.Context, key, requested string) (ModelRoute, error) {
	snapshot, cached := modelRoutes.Load(key)
	if !cached {
		if pending, ok := initialProbes.Load(key); ok {
			select {
			case <-ctx.Done():
				return ModelRoute{}, ctx.Err()
			case <-pending.(chan struct{}):
			}
		}
		snapshot, cached = modelRoutes.Load(key)
	}
	base := stripModelSuffix(strings.TrimSpace(requested))
	channel := FunctionSoloWorkLite
	if name, legacy, ok := parseSessionModel(requested); ok {
		base, channel = name, legacy
	}
	if cached {
		routes := snapshot.(map[string]ModelRoute)
		if route, found := routes[base]; found {
			return route, nil
		}
		for id, route := range routes {
			if strings.EqualFold(id, base) {
				return route, nil
			}
		}
		return ModelRoute{}, fmt.Errorf("trae: model %q is unavailable in this account's catalogue", base)
	}
	return (Model{ID: base, Function: channel}).Route(), nil
}

func stripModelSuffix(model string) string {
	for _, suffix := range []string{"__dev", "__max"} {
		if strings.HasSuffix(model, suffix) {
			return strings.TrimSuffix(model, suffix)
		}
	}
	return model
}

// parseSessionModel decodes the channel-qualified model id form
// <function>_<n>__<model>.
func parseSessionModel(id string) (model, channel string, ok bool) {
	marker := strings.Index(id, "__")
	if marker <= 0 {
		return "", "", false
	}
	prefix := id[:marker]
	base := stripModelSuffix(id[marker+2:])
	if base == "" || strings.Contains(base, "__") {
		return "", "", false
	}
	underscore := strings.LastIndex(prefix, "_")
	if underscore <= 0 || underscore == len(prefix)-1 {
		return "", "", false
	}
	channel = prefix[:underscore]
	index := prefix[underscore+1:]
	if index == "" || strings.Trim(index, "0123456789") != "" {
		return "", "", false
	}
	if !isChatChannel(channel) {
		return "", "", false
	}
	if !validModelName(base) {
		return "", "", false
	}
	return base, channel, true
}

func validModelName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-'
		if !ok || (i == 0 && (r == '.' || r == '_' || r == '-')) {
			return false
		}
	}
	return true
}

func isChatChannel(channel string) bool {
	for _, allowed := range chatChannels {
		if allowed == channel {
			return true
		}
	}
	return false
}

// ConversationID derives the upstream session identifier for a downstream
// session. The derivation matches OFM: it is stable per account and session and
// is never shared between accounts.
func ConversationID(id AgentHeaders, session string) string {
	sid := strings.TrimSpace(session)
	if sid == "" {
		return ""
	}
	uid := strings.TrimSpace(id.UID)
	seed := uid + ":" + sid
	if uid == "" {
		identity, _ := json.Marshal([2]string{strings.TrimSpace(id.MachineID), strings.TrimSpace(id.DeviceID)})
		encoded, _ := json.Marshal([2]string{string(identity), sid})
		seed = string(encoded)
	}
	digest := sha256.Sum256([]byte("trae-conversation:" + seed))
	digest[6] = digest[6]&0x0f | 0x50
	digest[8] = digest[8]&0x3f | 0x80
	return uuid.UUID(digest[:16]).String()
}
