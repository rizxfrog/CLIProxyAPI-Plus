package auth

import (
	"context"
	"errors"
	"strings"
	"time"
)

const magpiePendingKey = "magpie_refresh_pending"

// IsMagpieAuth also recognizes a persisted account while its parser is absent.
// An unrelated native provider name alone is not a plugin ownership claim.
func IsMagpieAuth(a *Auth) bool {
	if a == nil {
		return false
	}
	const prefix = "magpie-"
	provider := strings.TrimSpace(a.Provider)
	return len(provider) > len(prefix) && strings.EqualFold(provider[:len(prefix)], prefix) &&
		(strings.EqualFold(a.Attributes[AttributePluginOwned], "true") || a.Metadata["magpie_revision"] != nil || a.Metadata["magpie"] != nil)
}

func magpieRevision(a *Auth) string {
	if !IsMagpieAuth(a) {
		return ""
	}
	revision, _ := a.Metadata["magpie_revision"].(string)
	return revision
}

func magpiePending(a *Auth) bool {
	revision := magpieRevision(a)
	return revision != "" && a.Metadata[magpiePendingKey] == revision
}

func validMagpieGrant(a *Auth) bool {
	_, opaque := a.Storage.(interface{ RawJSON() []byte })
	return opaque && magpieRevision(a) != "" && !magpiePending(a)
}

func magpieRefreshable(a *Auth) bool {
	return !isAuthDisabled(a) && !a.RequiresSignIn && a.Metadata["magpie_refresh"] == true &&
		strings.EqualFold(a.Attributes[AttributePluginOwned], "true") && validMagpieGrant(a)
}

func magpieRefreshCheck(a *Auth, now time.Time, background bool, caps RefreshCapabilities) CredentialRefreshCheck {
	if !magpieRefreshable(a) || (background && a.Metadata["magpie_keep_alive"] == false) ||
		caps.PluginRenewal == nil || !caps.PluginRenewal.CanRefreshAuth(a) {
		return CredentialRefreshCheck{}
	}
	expiry, ok := a.ExpirationTime()
	if !ok || expiry.IsZero() {
		return CredentialRefreshCheck{}
	}
	lead := 5 * time.Minute
	if ms, valid := parseIntAny(a.Metadata["magpie_refresh_lead_ms"]); valid && ms >= 0 && int64(ms) <= (1<<63-1)/int64(time.Millisecond) {
		lead = time.Duration(ms) * time.Millisecond
	}
	next, _ := NextTokenRefresh(now, a.EffectiveLastRefreshedAt(), expiry, 0, &lead)
	return CredentialRefreshCheck{Next: laterTime(next, a.NextRefreshAfter)}
}

// Write ahead of dispatch, not after an IPC failure: the old grant may have
// already been consumed when the process or the store becomes unavailable.
// Do not hold the mutation gate over the exchange; removal must remain live.
func (m *Manager) beginMagpieRotation(ctx context.Context, base *Auth) error {
	release, err := m.lockAuthMutationContext(ctx, base.ID)
	if err != nil {
		return err
	}
	defer release()
	m.mu.RLock()
	live := m.auths[base.ID].Clone()
	m.mu.RUnlock()
	if !samePluginGrant(live, base) || !magpieRefreshable(live) {
		return ErrPluginAuthConflict
	}
	pending := live.Clone()
	pending.Metadata[magpiePendingKey] = magpieRevision(live)
	if err = m.savePluginAuth(ctx, live, pending, nil); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	active := m.auths[base.ID]
	if !samePluginGrant(active, base) || isAuthDisabled(active) {
		return ErrPluginAuthConflict
	}
	active.Metadata[magpiePendingKey] = magpieRevision(live)
	active.Storage = pending.Storage
	base.Metadata[magpiePendingKey] = magpieRevision(live)
	return nil
}

var errMagpieRotation = errors.New("plugin credential rotation incomplete; sign in again")

// A durable pending marker left by an interrupted rotation is terminal, even
// for manual refresh. Only a fresh grant may clear it.
func restoreMagpieQuarantine(a *Auth) {
	if !magpiePending(a) {
		return
	}
	a.RequiresSignIn = true
	a.Unavailable = true
	a.NextRefreshAfter = time.Time{}
	a.RenewalVerified = false
	a.RefreshError = &Error{Code: "refresh_outcome_unknown", Message: errMagpieRotation.Error()}
	if !isAuthDisabled(a) {
		a.Status = StatusError
		a.StatusMessage = a.RefreshError.Message
		a.LastError = a.RefreshError.Clone()
	}
}

func (m *Manager) quarantineMagpieRotation(ctx context.Context, base *Auth) {
	release := m.lockAuthMutation(base.ID)
	m.mu.Lock()
	live := m.auths[base.ID]
	if !samePluginGrant(live, base) || !magpiePending(live) {
		m.mu.Unlock()
		release()
		return
	}
	restoreMagpieQuarantine(live)
	live.Generation++
	live.UpdatedAt = time.Now()
	m.notifyAuthChangeLocked(base.ID)
	committed := live.Clone()
	m.mu.Unlock()
	release()
	m.finishAuthUpdate(context.WithoutCancel(ctx), committed, false)
}
