package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// PluginAuthSnapshot is a single-file precondition check under the manager's
// per-account mutation gate. An unreadable file is never an empty slot.
func (s *FileTokenStore) PluginAuthSnapshot(ctx context.Context, id string) (*coreauth.Auth, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base := s.baseDirSnapshot()
	if base == "" || !filepath.IsLocal(id) || filepath.Base(id) != id || filepath.Ext(id) != ".json" {
		return nil, errors.New("invalid plugin credential path")
	}
	path := filepath.Join(base, id)
	before, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || !before.Mode().IsRegular() || before.Size() == 0 {
		return nil, errors.New("invalid plugin credential file")
	}
	entries, err := s.readAuthFiles(path, base)
	// A lease may retire between Save and the post-commit ownership check.
	// Preserve just enough identity for guarded compensation; this projection
	// has no storage and can never become a usable grant through List.
	if err == nil && len(entries) == 0 {
		data, errRead := os.ReadFile(path)
		var saved struct {
			Type     string `json:"type"`
			Revision string `json:"magpie_revision"`
			Pending  string `json:"magpie_refresh_pending"`
			Disabled bool   `json:"disabled"`
			Envelope struct {
				Version int `json:"version"`
			} `json:"magpie"`
		}
		if errRead == nil && json.Unmarshal(data, &saved) == nil && saved.Revision != "" && saved.Envelope.Version == 1 {
			snapshot := &coreauth.Auth{ID: id, Provider: saved.Type, Disabled: saved.Disabled, Metadata: map[string]any{"magpie_revision": saved.Revision, "magpie_refresh_pending": saved.Pending}}
			if coreauth.IsMagpieAuth(snapshot) {
				entries = []*coreauth.Auth{snapshot}
			}
		}
	}
	after, errStat := os.Lstat(path)
	if err != nil || errStat != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || len(entries) != 1 || entries[0] == nil || entries[0].ID != id {
		return nil, errors.New("ambiguous or changed plugin credential")
	}
	return entries[0], nil
}
