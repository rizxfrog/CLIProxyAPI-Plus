package auth

import (
	"errors"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// IsMagpieCredential identifies a provider-private envelope. It must never
// fall through to the generic path that exposes raw JSON as Auth.Metadata.
func IsMagpieCredential(metadata map[string]any) bool {
	provider, _ := metadata["type"].(string)
	_, envelope := metadata["magpie"]
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(provider)), "magpie-") && (envelope || metadata["magpie_revision"] != nil)
}

// ParseStoredPluginAuth gives non-file stores the same provider-owned parse
// boundary as the file watcher. An absent owner leaves the credential inert.
func ParseStoredPluginAuth(provider, path, id, backend string, raw []byte, created, updated time.Time) (*coreauth.Auth, error) {
	parser := currentPluginAuthParser()
	if parser == nil {
		return nil, nil
	}
	records, handled, err := parsePluginAuthFile(parser, pluginapi.AuthParseRequest{Provider: provider, FileName: id, Path: path, RawJSON: raw})
	if err != nil || !handled || len(records) == 0 {
		return nil, nil
	}
	if len(records) != 1 || records[0] == nil || records[0].ID != id || records[0].Provider != provider {
		return nil, errors.New("invalid stored plugin account")
	}
	a := records[0]
	a.CreatedAt, a.UpdatedAt = created, updated
	if err := ApplyOAuthFileMetadata(a, a.Metadata, true); err != nil {
		return nil, err
	}
	a.Attributes[coreauth.AttributeSourceBackend] = backend
	a.LastRefreshedAt = a.EffectiveLastRefreshedAt()
	return a, nil
}
