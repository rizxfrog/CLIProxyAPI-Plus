package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The test store can fail on either side of its durable write. Accesses are
// serialized by the manager's per-ID gate or by the test's completion channel.
type pluginGrantStore struct {
	row        *Auth
	beforeSave func(*Auth) error
	afterSave  func(*Auth) error
}

func (s *pluginGrantStore) List(context.Context) ([]*Auth, error) {
	return []*Auth{s.row.Clone()}, nil
}

func (s *pluginGrantStore) Save(_ context.Context, a *Auth) (string, error) {
	if s.beforeSave != nil {
		if err := s.beforeSave(a); err != nil {
			return "", err
		}
	}
	s.row = a.Clone()
	if s.afterSave != nil {
		return a.ID, s.afterSave(a)
	}
	return a.ID, nil
}

func (s *pluginGrantStore) Delete(_ context.Context, id string) error {
	if s.row != nil && s.row.ID == id {
		s.row = nil
	}
	return nil
}

type opaqueGrant string

func (g opaqueGrant) RawJSON() []byte { return []byte(g) }
func (g opaqueGrant) SaveTokenToFile(string) error {
	return errors.New("unexpected filesystem access")
}

func magpieTestGrant(revision string) *Auth {
	return &Auth{
		ID: "magpie-test-account.json", Provider: "magpie-test", Status: StatusActive,
		Storage:    opaqueGrant(`{"opaque":"` + revision + `"}`),
		Attributes: map[string]string{AttributePluginOwned: "true", AttributeAuthKind: AuthKindOAuth},
		Metadata: map[string]any{
			"type": "magpie-test", "magpie_revision": revision, "magpie_refresh": true, "magpie_rotating": true,
			"magpie_keep_alive": true, "magpie_refresh_lead_ms": float64(1500), "expired": "2020-01-01T00:00:00Z",
		},
	}
}

func livePluginSession() bool { return true }

func enrollTestGrant(t *testing.T, m *Manager, a *Auth) *Auth {
	t.Helper()
	registered, err := m.EnrollPluginAuth(t.Context(), a, nil, livePluginSession)
	if err != nil {
		t.Fatal(err)
	}
	return registered
}

func TestEnrollPluginAuthRequiresDurableUniqueDestination(t *testing.T) {
	ctx := WithSkipPersist(t.Context())
	candidate := magpieTestGrant("candidate")
	if _, err := NewManager(nil, nil, nil).EnrollPluginAuth(ctx, candidate, nil, livePluginSession); err == nil {
		t.Fatal("enrolled without a store")
	}
	store := &pluginGrantStore{row: magpieTestGrant("stored")}
	m := NewManager(store, nil, nil)
	if _, err := m.EnrollPluginAuth(ctx, candidate, nil, livePluginSession); !errors.Is(err, ErrPluginAuthConflict) || magpieRevision(store.row) != "stored" {
		t.Fatalf("overwrote unregistered account: %v", err)
	}
	store.row = nil
	active := true
	store.afterSave = func(a *Auth) error {
		if _, ok := m.GetByID(a.ID); ok {
			t.Fatal("published before save completed")
		}
		active = false
		return nil
	}
	if _, err := m.EnrollPluginAuth(ctx, candidate, nil, func() bool { return active }); !errors.Is(err, ErrPluginAuthConflict) || store.row != nil {
		t.Fatalf("session expiry during save was not compensated: %v", err)
	}
	if _, ok := m.GetByID(candidate.ID); ok {
		t.Fatal("expired enrollment became visible")
	}
	store.afterSave = nil
	enrollTestGrant(t, m, candidate)
	if _, err := m.EnrollPluginAuth(ctx, magpieTestGrant("other"), nil, livePluginSession); !errors.Is(err, ErrPluginAuthConflict) || magpieRevision(store.row) != "candidate" {
		t.Fatalf("overwrote registered account: %v", err)
	}
}

func TestEnrollPluginAuthReauthorizationCAS(t *testing.T) {
	ctx := t.Context()
	store := &pluginGrantStore{}
	m := NewManager(store, nil, nil)
	first := enrollTestGrant(t, m, magpieTestGrant("first"))
	edit := first.Clone()
	edit.Prefix, edit.ProxyURL = "team", "http://proxy.invalid"
	edit.Metadata["priority"] = 8
	if _, err := m.Update(ctx, edit); err != nil {
		t.Fatal(err)
	}
	store.afterSave = func(a *Auth) error {
		if magpieRevision(a) == "failed" {
			return errors.New("sensitive upstream detail")
		}
		return nil
	}
	if _, err := m.EnrollPluginAuth(ctx, magpieTestGrant("failed"), first, livePluginSession); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("expected sanitized persistence failure, got %v", err)
	}
	live, ok := m.GetByID(first.ID)
	if !ok || magpieRevision(live) != "first" || magpieRevision(store.row) != "first" {
		t.Fatal("failed reauthorization did not roll back")
	}
	second, err := m.EnrollPluginAuth(ctx, magpieTestGrant("second"), first, livePluginSession)
	if err != nil || second.RegistrationEpoch != first.RegistrationEpoch || second.CredentialVersion <= first.CredentialVersion {
		t.Fatalf("credential not replaced in place: %v", err)
	}
	for _, a := range []*Auth{second, store.row} {
		if a.Metadata["priority"] != 8 || a.Prefix != edit.Prefix || a.ProxyURL != edit.ProxyURL || magpieRevision(a) != "second" {
			t.Fatal("reauthorization reverted host settings or credentials")
		}
	}
	if _, err = m.EnrollPluginAuth(ctx, magpieTestGrant("stale"), first, livePluginSession); !errors.Is(err, ErrPluginAuthConflict) {
		t.Fatalf("stale credential: %v", err)
	}
	m.Remove(ctx, second.ID)
	if _, err = m.EnrollPluginAuth(ctx, magpieTestGrant("removed"), second, livePluginSession); !errors.Is(err, ErrPluginAuthConflict) {
		t.Fatalf("removed credential: %v", err)
	}
	replaced, err := m.Register(WithSkipPersist(ctx), store.row.Clone())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.EnrollPluginAuth(ctx, magpieTestGrant("old-epoch"), second, livePluginSession); !errors.Is(err, ErrPluginAuthConflict) {
		t.Fatalf("old epoch: %v", err)
	}
	disabled := replaced.Clone()
	disabled.Disabled = true
	if _, err = m.Update(ctx, disabled); err != nil {
		t.Fatal(err)
	}
	if _, err = m.EnrollPluginAuth(ctx, magpieTestGrant("disabled"), replaced, livePluginSession); !errors.Is(err, ErrPluginAuthConflict) || !store.row.Disabled {
		t.Fatalf("disabled credential: %v", err)
	}
}

type magpieTestRefresher struct {
	calls atomic.Int32
	run   func(*Auth) (*Auth, error)
}

func (p *magpieTestRefresher) CanRefreshAuth(a *Auth) bool { return a.Provider == "magpie-test" }
func (p *magpieTestRefresher) RefreshAuth(_ context.Context, a *Auth) (*Auth, bool, error) {
	p.calls.Add(1)
	next, err := p.run(a)
	return next, true, err
}

func TestMagpieConcurrentForceRefreshAndStaleWatcher(t *testing.T) {
	ctx := t.Context()
	store := &pluginGrantStore{}
	m := NewManager(store, nil, nil)
	original := enrollTestGrant(t, m, magpieTestGrant("one"))
	plugin := &magpieTestRefresher{run: func(a *Auth) (*Auth, error) {
		if !magpiePending(store.row) {
			return nil, errors.New("dispatched before durable reservation")
		}
		if _, _, err := m.Modify(ctx, a.ID, a.RegistrationEpoch, func(live *Auth) error {
			live.Metadata["priority"] = 10
			return nil
		}); err != nil {
			return nil, err
		}
		return magpieTestGrant("two"), nil
	}}
	m.SetPluginAuthRefresher(plugin)
	release, err := m.lockRefreshContext(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			updated, errRefresh := m.ForceRefreshAuth(ctx, original.ID)
			if errRefresh == nil && (magpieRevision(updated) != "two" || updated.CredentialVersion <= original.CredentialVersion) {
				errRefresh = errors.New("caller did not receive committed grant")
			}
			results <- errRefresh
		}()
	}
	waitForRefreshLockWaiters(t, m, original.ID, 2, nil)
	release()
	for range 2 {
		if errRefresh := <-results; errRefresh != nil {
			t.Fatal(errRefresh)
		}
	}
	if plugin.calls.Load() != 1 || magpiePending(store.row) || magpieRevision(store.row) != "two" || store.row.Metadata["priority"] != 10 {
		t.Fatal("rotation duplicated, failed to commit, or reverted an operator edit")
	}
	if _, err = m.Update(WithSkipPersist(ctx), original); err != nil {
		t.Fatal(err)
	}
	live, ok := m.GetByID(original.ID)
	if !ok || magpieRevision(live) != "two" || live.Storage != store.row.Storage {
		t.Fatal("stale watcher rolled back rotation")
	}
}

func TestMagpieFailedRotationRequiresReauthenticationAcrossRestart(t *testing.T) {
	for _, failure := range []string{"unknown", "persistence"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			store := &pluginGrantStore{}
			m := NewManager(store, nil, nil)
			first := enrollTestGrant(t, m, magpieTestGrant("old"))
			store.beforeSave = func(a *Auth) error {
				if magpieRevision(a) == "rotated" {
					return errors.New("sensitive backend detail")
				}
				return nil
			}
			plugin := &magpieTestRefresher{run: func(*Auth) (*Auth, error) {
				if failure == "unknown" {
					return nil, context.Canceled
				}
				return magpieTestGrant("rotated"), nil
			}}
			m.SetPluginAuthRefresher(plugin)
			if _, err := m.ForceRefreshAuth(ctx, first.ID); err == nil || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("expected sanitized failure, got %v", err)
			}
			for _, manager := range []*Manager{m, NewManager(store, nil, nil)} {
				if manager != m {
					manager.SetPluginAuthRefresher(plugin)
					if err := manager.Load(ctx); err != nil {
						t.Fatal(err)
					}
				}
				live, ok := manager.GetByID(first.ID)
				if !ok || !live.RequiresSignIn || !live.Unavailable || manager.shouldRefresh(live, time.Now()) {
					t.Fatal("unconfirmed rotation is not quarantined")
				}
				if _, err := manager.ForceRefreshAuth(ctx, first.ID); err == nil || plugin.calls.Load() != 1 {
					t.Fatal("force refresh reused a possibly consumed grant")
				}
			}
			live, _ := m.GetByID(first.ID)
			fresh, err := m.EnrollPluginAuth(ctx, magpieTestGrant("fresh"), live, livePluginSession)
			if err != nil || fresh.RequiresSignIn || magpiePending(store.row) || !m.shouldRefresh(fresh, time.Now()) {
				t.Fatalf("fresh authorization failed to restore renewal: %v", err)
			}
		})
	}
}

func TestMagpieRotationCannotResurrectAccount(t *testing.T) {
	for _, change := range []string{"removed", "disabled", "reauthorized"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			store := &pluginGrantStore{}
			m := NewManager(store, nil, nil)
			first := enrollTestGrant(t, m, magpieTestGrant("one"))
			plugin := &magpieTestRefresher{run: func(*Auth) (*Auth, error) {
				switch change {
				case "removed":
					m.Remove(ctx, first.ID)
					if err := store.Delete(ctx, first.ID); err != nil {
						t.Fatal(err)
					}
				case "disabled":
					if _, _, err := m.Modify(ctx, first.ID, first.RegistrationEpoch, func(a *Auth) error {
						a.Disabled = true
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				case "reauthorized":
					if _, err := m.EnrollPluginAuth(ctx, magpieTestGrant("replacement"), first, livePluginSession); err != nil {
						t.Fatal(err)
					}
				}
				return magpieTestGrant("late"), nil
			}}
			m.SetPluginAuthRefresher(plugin)
			if _, err := m.ForceRefreshAuth(ctx, first.ID); err == nil || plugin.calls.Load() != 1 {
				t.Fatalf("expected discarded result, got %v", err)
			}
			live, _ := m.GetByID(first.ID)
			for _, a := range []*Auth{live, store.row} {
				switch change {
				case "removed":
					if a != nil {
						t.Fatal("late result resurrected deleted account")
					}
				case "disabled":
					if a == nil || !a.Disabled || magpieRevision(a) != "one" {
						t.Fatal("late result overrode disablement")
					}
				case "reauthorized":
					if magpieRevision(a) != "replacement" || a.RequiresSignIn {
						t.Fatal("late result changed replacement grant")
					}
				}
			}
		})
	}
}

func TestMagpieSchedulingAndExecutionIsolation(t *testing.T) {
	store := &pluginGrantStore{}
	m := NewManager(store, nil, nil)
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	a := magpieTestGrant("one")
	a.Metadata["expired"] = now.Add(2 * time.Second).Format(time.RFC3339)
	m.RegisterExecutor(&countingRefreshExecutor{id: a.Provider})
	if _, err := m.HttpRequest(t.Context(), a, &http.Request{}); err == nil {
		t.Fatal("opaque grant sent to an unrelated executor")
	}
	if _, scheduled := m.nextRefreshCheckAt(now, a, time.Minute); scheduled {
		t.Fatal("scheduled without a plugin")
	}
	plugin := &magpieTestRefresher{run: func(*Auth) (*Auth, error) { return magpieTestGrant("two"), nil }}
	m.SetPluginAuthRefresher(plugin)
	if next, scheduled := m.nextRefreshCheckAt(now, a, time.Minute); !scheduled || !next.Equal(now.Add(500*time.Millisecond)) {
		t.Fatalf("millisecond lead not honored: next=%v scheduled=%v", next, scheduled)
	}
	a.Metadata["magpie_keep_alive"] = false
	if _, scheduled := m.nextRefreshCheckAt(now, a, time.Minute); scheduled {
		t.Fatal("scheduled despite keepAlive=false")
	}
	enrollTestGrant(t, m, a)
	if _, err := m.ForceRefreshAuth(t.Context(), a.ID); err != nil || plugin.calls.Load() != 1 {
		t.Fatalf("explicit refresh unavailable: %v", err)
	}
}
