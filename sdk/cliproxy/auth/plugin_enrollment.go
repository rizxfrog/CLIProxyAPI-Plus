package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

// ErrPluginAuthConflict indicates a duplicate enrollment, a superseded grant,
// or a login session that no longer owns the right to commit.
var ErrPluginAuthConflict = errors.New("plugin account changed or enrollment expired")

var errPluginAuthStore = errors.New("plugin account persistence failed")

// EnrollPluginAuth commits a plugin login or import under the same mutation gate
// as file updates, refresh publication and removal. A nil expected requires a
// new ID. Otherwise expected must be the snapshot captured at login start.
// current must be a side-effect-free lease/session check; it runs outside m.mu.
func (m *Manager) EnrollPluginAuth(ctx context.Context, candidate, expected *Auth, current func() bool) (*Auth, error) {
	if m == nil || candidate == nil || current == nil || !current() {
		return nil, ErrPluginAuthConflict
	}
	id := candidate.ID
	if id == "" || id == "." || strings.TrimSpace(id) != id || !filepath.IsLocal(id) || strings.ContainsAny(id, `/\`) ||
		(candidate.FileName != "" && candidate.FileName != id) || strings.TrimSpace(candidate.Provider) == "" ||
		!strings.EqualFold(candidate.Attributes[AttributePluginOwned], "true") || IsPluginVirtualAuth(candidate) ||
		isAuthDisabled(candidate) || candidate.Metadata == nil || (IsMagpieAuth(candidate) && !validMagpieGrant(candidate)) {
		return nil, ErrPluginAuthConflict
	}
	ctx = WithoutSkipPersist(ctx)
	release, err := m.lockAuthMutationContext(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	m.mu.RLock()
	live := m.auths[id].Clone()
	m.mu.RUnlock()
	if expected == nil {
		if live != nil {
			return nil, ErrPluginAuthConflict
		}
	} else if !samePluginGrant(live, expected) || isAuthDisabled(expected) || isAuthDisabled(live) ||
		live.Provider != candidate.Provider || !strings.EqualFold(live.Attributes[AttributePluginOwned], "true") ||
		IsPluginVirtualAuth(live) || (IsMagpieAuth(live) && magpieRevision(candidate) == magpieRevision(live)) {
		return nil, ErrPluginAuthConflict
	}
	next := candidate.Clone()
	next.ClearFileSnapshot()
	NormalizeCredentialMetadata(next.Metadata)
	// A login may choose its ID, never an independent destination path.
	delete(next.Attributes, AttributePath)
	if live == nil {
		next.FileName = id
		next.RegistrationEpoch, next.CredentialVersion, next.Generation = 0, 0, 0
		if errWeight := ValidateAuthWeight(next); errWeight != nil {
			return nil, errWeight
		}
		return m.registerLocked(WithAuthCreationIntent(ctx), next, release, current)
	}
	preservePluginSettings(live, next)
	next.RegistrationEpoch, next.CredentialVersion, next.Generation = live.RegistrationEpoch, live.CredentialVersion, live.Generation
	next.CreatedAt, next.Index, next.indexAssigned = live.CreatedAt, live.Index, live.indexAssigned
	committed, changed, _, cooldown, err := m.updateInternalLockedWithOptions(ctx, live, next, updateModeReplace, false, current)
	release()
	if err != nil {
		return nil, err
	}
	if !changed {
		return nil, ErrPluginAuthConflict
	}
	m.finishAuthUpdate(ctx, committed, cooldown)
	return committed, nil
}

func samePluginGrant(live, expected *Auth) bool {
	return live != nil && expected != nil && live.ID == expected.ID && live.Provider == expected.Provider &&
		live.RegistrationEpoch == expected.RegistrationEpoch && live.CredentialVersion == expected.CredentialVersion &&
		!CredentialsChanged(live, expected)
}

// Login and refresh supply credentials, not replacement host policy. In
// particular a login may have started before the latest proxy or priority edit.
func preservePluginSettings(live, next *Auth) {
	next.FileName, next.Prefix, next.ProxyURL = live.FileName, live.Prefix, live.ProxyURL
	next.ProxyConnectionPool = live.ProxyConnectionPool
	if live.Label != "" {
		next.Label = live.Label
	}
	if next.Attributes == nil {
		next.Attributes = make(map[string]string)
	}
	for key, value := range live.Attributes {
		if key != AttributeAuthKind && key != AttributeAPIKey && !strings.HasPrefix(key, "magpie_") {
			next.Attributes[key] = value
		}
	}
	for key, value := range live.Metadata {
		if IsAuthTokenPayloadKey(key) || strings.HasPrefix(key, "magpie_") {
			continue
		}
		switch key {
		case "magpie", "type", AttributeAuthKind, AttributeAPIKey, "email", "account_id", "tenant", "tenant_id", "plan_type":
			continue
		}
		next.Metadata[key] = value
	}
}

// File stores can check only the target, including malformed records which
// List may omit. Other stores expose their existing authoritative List API.
func pluginAuthSnapshot(ctx context.Context, store Store, id string) (*Auth, error) {
	if reader, ok := store.(interface {
		PluginAuthSnapshot(context.Context, string) (*Auth, error)
	}); ok {
		return reader.PluginAuthSnapshot(ctx, id)
	}
	rows, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row != nil && (row.ID == id || row.FileName == id) {
			return row, nil
		}
	}
	return nil, nil
}

// SetMetadata on a token storage is a write. Never apply it to storage shared
// with the live grant or the snapshot retained for compensating a failed Save.
func detachPluginStorage(a *Auth) {
	if storage, ok := a.Storage.(interface{ CloneTokenStorage() baseauth.TokenStorage }); ok {
		a.Storage = storage.CloneTokenStorage()
	}
}

// savePluginAuth runs with the mutation gate and reload barrier held, never
// m.mu. A rotating refresh must not roll back to a potentially consumed grant.
func (m *Manager) savePluginAuth(ctx context.Context, before, next *Auth, current func() bool) error {
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if store == nil {
		return errPluginAuthStore
	}
	release, err := m.beginForegroundStoreSave(ctx)
	if err != nil {
		return err
	}
	defer release()
	old, err := pluginAuthSnapshot(ctx, store, next.ID)
	if err != nil {
		return errPluginAuthStore
	}
	if before == nil {
		if old != nil {
			return ErrPluginAuthConflict
		}
	} else if isAuthDisabled(old) || old.ID != before.ID || old.Provider != before.Provider ||
		outerSecretGrantChanged(old, before) || magpiePending(old) != magpiePending(before) {
		return ErrPluginAuthConflict
	}
	if current != nil && !current() {
		return ErrPluginAuthConflict
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	detachPluginStorage(next)
	_, err = store.Save(ctx, next)
	if err != nil {
		err = errPluginAuthStore
	} else if current != nil && (!current() || ctx.Err() != nil) {
		err = ErrPluginAuthConflict
	}
	if err == nil || current == nil {
		return err
	}
	// A backend can return an error after writing. Compensate only our own
	// candidate; a concurrent external replacement is never ours to delete.
	rollbackCtx := context.WithoutCancel(ctx)
	written, errRead := pluginAuthSnapshot(rollbackCtx, store, next.ID)
	if errRead != nil {
		return errors.Join(err, errors.New("plugin account rollback could not be verified"))
	}
	if !isAuthDisabled(written) && written.ID == next.ID && written.Provider == next.Provider && !outerSecretGrantChanged(written, next) {
		var errRollback error
		if old == nil {
			errRollback = store.Delete(rollbackCtx, next.ID)
		} else {
			restore := old.Clone()
			if IsMagpieAuth(before) && restore.Storage == nil {
				// A retired parser may expose only a revision for the check.
				restore = before.Clone()
			}
			detachPluginStorage(restore)
			_, errRollback = store.Save(rollbackCtx, restore)
		}
		if errRollback != nil {
			return errors.Join(err, errors.New("plugin account rollback failed"))
		}
	}
	return err
}
