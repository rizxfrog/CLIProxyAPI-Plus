package trae

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// ModelRoute is the upstream route and limit information of one catalogue row.
type ModelRoute struct {
	Function        string
	RawModelName    string
	ContextWindow   int
	MaxOutputTokens int
}

// CatalogueAccountKey identifies the cached catalogue of one credential.
func CatalogueAccountKey(authID, baseURL, accessToken string) string {
	return fmt.Sprintf("%s|%s|%x", authID, strings.TrimRight(strings.TrimSpace(baseURL), "/"), sha256.Sum256([]byte(accessToken)))
}

// modelRoutes caches per-account catalogue routes so the executor can pick the
// channel and raw chat model name without a network call in the request path.
var modelRoutes sync.Map // account key -> map[string]ModelRoute

// RememberModelRoutes replaces the cached routes for one account.
func RememberModelRoutes(accountKey string, models []Model) {
	if strings.TrimSpace(accountKey) == "" || len(models) == 0 {
		return
	}
	routes := make(map[string]ModelRoute, len(models))
	for _, model := range models {
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		routes[id] = ModelRoute{
			Function:        model.Function,
			RawModelName:    model.RawModelName,
			ContextWindow:   model.ContextLimit,
			MaxOutputTokens: model.MaxTokens,
		}
	}
	if len(routes) > 0 {
		modelRoutes.Store(accountKey, routes)
	}
}

// LookupModelRoute returns the cached catalogue route for one model.
func LookupModelRoute(accountKey, model string) (ModelRoute, bool) {
	value, ok := modelRoutes.Load(accountKey)
	if !ok {
		return ModelRoute{}, false
	}
	routes, ok := value.(map[string]ModelRoute)
	if !ok {
		return ModelRoute{}, false
	}
	if route, found := routes[strings.TrimSpace(model)]; found {
		return route, true
	}
	for id, route := range routes {
		if strings.EqualFold(id, strings.TrimSpace(model)) {
			return route, true
		}
	}
	return ModelRoute{}, false
}

// FallbackModelRoute is used when the account catalogue is not cached yet.
func FallbackModelRoute(model string) ModelRoute {
	return ModelRoute{Function: ChatRoute(model)}
}

// EffectiveRoute resolves the config_name, chat function and raw chat model
// name for a requested model. Channel-qualified ids (for example
// solo_agent_remote_1__foo) override the catalogue route, matching OFM.
func EffectiveRoute(model string, route ModelRoute) (baseModel, channel, rawModelName string) {
	requested := strings.TrimSpace(model)
	base := stripModelSuffix(requested)
	override := ""
	if parsedModel, parsedChannel, ok := parseSessionModel(requested); ok {
		base, override = parsedModel, parsedChannel
	}
	if base == "" {
		base = stripModelSuffix(requested)
	}
	channel = strings.TrimSpace(route.Function)
	if override != "" {
		channel = override
	} else if channel == "" {
		channel = ChatRoute(base)
	}
	rawModelName = strings.TrimSpace(route.RawModelName)
	if rawModelName != "" && override != "" && override != strings.TrimSpace(route.Function) {
		rawModelName = ""
	}
	return base, channel, rawModelName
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
		identity := fmt.Sprintf(`["%s","%s"]`, strings.TrimSpace(id.MachineID), strings.TrimSpace(id.DeviceID))
		seed = fmt.Sprintf(`["%s","%s"]`, identity, sid)
	}
	digest := sha256.Sum256([]byte("trae-conversation:" + seed))
	value := hex.EncodeToString(digest[:])[:32]
	buf := []byte(value)
	buf[12] = '5'
	if parsed, errParse := hex.DecodeString(string(buf[16])); errParse == nil && len(parsed) == 1 {
		buf[16] = hexDigit((parsed[0] & 3) | 8)
	}
	s := string(buf)
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

func hexDigit(value byte) byte {
	const digits = "0123456789abcdef"
	return digits[value&0x0f]
}
