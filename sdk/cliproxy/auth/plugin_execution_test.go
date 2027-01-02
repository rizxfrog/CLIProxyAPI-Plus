package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const pluginTestRoute = "magpie-test/visible"

type pluginExecutionTestExecutor struct {
	countingRefreshExecutor
	allowed bool
	run     func(context.Context, *Auth) error
	stream  chan cliproxyexecutor.StreamChunk
}

func (e *pluginExecutionTestExecutor) AllowsPluginAccount(a *Auth) bool {
	return e.allowed && a.Metadata["magpie_instance"] == "test-instance"
}

func (e *pluginExecutionTestExecutor) Execute(ctx context.Context, a *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	info, ok := ResolvedModelInfo(req)
	if !ok || info.SourceModelID != req.Model || req.Model != "upstream" || !PluginExecutionCurrent(ctx) {
		return cliproxyexecutor.Response{}, errors.New("missing plugin execution binding or incorrect model")
	}
	if err := e.run(ctx, a); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed"}`)}, nil
}

func (e *pluginExecutionTestExecutor) ExecuteStream(ctx context.Context, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if _, err := e.Execute(ctx, a, req, opts); err != nil {
		return nil, err
	}
	return &cliproxyexecutor.StreamResult{Chunks: e.stream}, nil
}

func pluginExecutionGrant(revision string) *Auth {
	a := magpieTestGrant(revision)
	a.FileName = a.ID
	a.Metadata["magpie_execution"] = true
	a.Metadata["magpie_instance"] = "test-instance"
	a.Metadata["magpie_package"] = "test-package"
	a.Metadata["account_id"] = a.ID
	a.Metadata["magpie_rotating"] = false
	a.Metadata["expired"] = "2099-01-01T00:00:00Z"
	return a
}

func newPluginExecutionTest(t *testing.T, a *Auth) (*Manager, *pluginGrantStore, *pluginExecutionTestExecutor) {
	t.Helper()
	store := &pluginGrantStore{}
	m := NewManager(store, nil, nil)
	e := &pluginExecutionTestExecutor{countingRefreshExecutor: countingRefreshExecutor{id: a.Provider}, allowed: true}
	m.RegisterExecutor(e)
	enrollTestGrant(t, m, a)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: pluginTestRoute, SourceModelID: "upstream"}, {ID: "magpie-test/no-source"}, {ID: "unprefixed", SourceModelID: "upstream"}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	m.RefreshSchedulerEntry(a.ID)
	return m, store, e
}

func executePluginTest(ctx context.Context, m *Manager, model string) error {
	_, err := m.Execute(ctx, []string{"magpie-test"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	return err
}

func TestMagpiePluginExecutionGate(t *testing.T) {
	for _, reason := range []string{"catalog-only", "wrong-executor", "retired-source", "missing-source", "missing-prefix", "not-published"} {
		t.Run(reason, func(t *testing.T) {
			a := pluginExecutionGrant("one")
			if reason == "catalog-only" {
				delete(a.Metadata, "magpie_execution")
			}
			m, _, e := newPluginExecutionTest(t, a)
			model := pluginTestRoute
			switch reason {
			case "wrong-executor":
				m.RegisterExecutor(&e.countingRefreshExecutor)
			case "retired-source":
				e.allowed = false
			case "missing-source":
				model = "magpie-test/no-source"
			case "missing-prefix":
				model = "unprefixed"
			case "not-published":
				model = "magpie-test/upstream"
			}
			e.run = func(context.Context, *Auth) error { t.Fatal("unapproved execution"); return nil }
			if err := executePluginTest(t.Context(), m, model); err == nil {
				t.Fatal("opaque credential accepted without an approved executor and published route")
			}
			if _, err := m.HttpRequest(t.Context(), a, &http.Request{}); err == nil {
				t.Fatal("arbitrary HTTP allowed")
			}
		})
	}
}

func TestMagpiePluginExecutionCommit(t *testing.T) {
	a := pluginExecutionGrant("one")
	a.ProxyURL = "http://proxy.invalid"
	a.Metadata["priority"] = 8
	m, store, e := newPluginExecutionTest(t, a)
	var retained context.Context
	e.run = func(ctx context.Context, selected *Auth) error {
		retained = context.WithoutCancel(ctx)
		for _, change := range []func(*Auth){
			func(n *Auth) { n.ID, n.FileName = "another.json", "another.json" },
			func(n *Auth) { n.Metadata["account_id"] = "another.json" },
			func(n *Auth) { n.Metadata["magpie_instance"] = "another" },
			func(n *Auth) { n.Storage = nil },
			func(n *Auth) { n.Storage = selected.Storage },
			func(n *Auth) { n.Metadata["magpie_rotating"] = true },
		} {
			bad := pluginExecutionGrant("bad")
			change(bad)
			if !errors.Is(CommitPluginExecutionAuth(ctx, bad), ErrPluginAuthConflict) {
				t.Fatal("invalid grant accepted")
			}
		}
		next := pluginExecutionGrant("two")
		next.ProxyURL = "http://unapproved.invalid"
		next.Metadata["priority"] = 0
		if err := CommitPluginExecutionAuth(WithSkipPersist(ctx), next); err != nil {
			return err
		}
		if !PluginExecutionCurrent(ctx) || magpieRevision(selected) != "one" {
			t.Fatal("successful commit invalidated attempt or mutated its input")
		}
		return nil
	}
	if err := executePluginTest(t.Context(), m, pluginTestRoute); err != nil {
		t.Fatal(err)
	}
	if retained == nil || PluginExecutionCurrent(retained) || !errors.Is(CommitPluginExecutionAuth(retained, pluginExecutionGrant("late")), ErrPluginAuthConflict) {
		t.Fatal("write capability escaped its attempt")
	}
	live, _ := m.GetByID(a.ID)
	for _, saved := range []*Auth{live, store.row} {
		if magpieRevision(saved) != "two" || saved.CredentialVersion <= a.CredentialVersion || saved.ProxyURL != a.ProxyURL || saved.Metadata["priority"] != 8 || PluginGrantLineage(saved) != "one" {
			t.Fatal("write did not preserve policy and advance the selected grant")
		}
	}
}

func TestMagpiePluginExecutionStaleWrite(t *testing.T) {
	for _, reason := range []string{"delete", "re-register", "disable", "re-enable", "quarantine", "renew", "unload", "cancel", "failed-save", "retired-during-save", "rotating", "api-key"} {
		t.Run(reason, func(t *testing.T) {
			a := pluginExecutionGrant("one")
			if reason == "rotating" {
				a.Metadata["magpie_rotating"] = true
			}
			if reason == "api-key" {
				a.Attributes[AttributeAuthKind] = AuthKindAPIKey
				a.Metadata["magpie_refresh"] = false
			}
			m, store, e := newPluginExecutionTest(t, a)
			called := false
			e.run = func(ctx context.Context, selected *Auth) error {
				called = true
				switch reason {
				case "delete":
					m.Remove(ctx, a.ID)
				case "re-register":
					m.Remove(ctx, a.ID)
					if _, err := m.Register(WithSkipPersist(ctx), selected.Clone()); err != nil {
						t.Fatal(err)
					}
				case "disable", "re-enable":
					disabled := selected.Clone()
					disabled.Disabled = true
					saved, err := m.Update(ctx, disabled)
					if err != nil {
						t.Fatal(err)
					}
					if reason == "re-enable" {
						saved.Disabled, saved.Status = false, StatusActive
						if _, err = m.Update(ctx, saved); err != nil {
							t.Fatal(err)
						}
					}
				case "quarantine":
					pending := selected.Clone()
					pending.Metadata[magpiePendingKey] = magpieRevision(selected)
					if _, err := m.Update(ctx, pending); err != nil {
						t.Fatal(err)
					}
				case "renew":
					fresh, err := m.EnrollPluginAuth(ctx, pluginExecutionGrant("replacement"), selected, livePluginSession)
					if err != nil || PluginGrantLineage(fresh) != "replacement" {
						t.Fatal("reauthorization did not replace lineage")
					}
				case "unload":
					m.UnregisterExecutor(a.Provider)
					m.RegisterExecutor(e)
				case "cancel":
					cancelled, cancel := context.WithCancel(ctx)
					cancel()
					ctx = cancelled
				case "failed-save", "retired-during-save":
					store.afterSave = func(written *Auth) error {
						if magpieRevision(written) == "late" {
							if reason == "failed-save" {
								return errors.New("private detail")
							}
							e.allowed = false
						}
						return nil
					}
				}
				err := CommitPluginExecutionAuth(ctx, pluginExecutionGrant("late"))
				if err == nil || (reason == "failed-save" && !errors.Is(err, errPluginAuthStore)) {
					t.Fatalf("late write: %v", err)
				}
				return nil
			}
			_ = executePluginTest(t.Context(), m, pluginTestRoute)
			live, _ := m.GetByID(a.ID)
			if !called || magpieRevision(live) == "late" || magpieRevision(store.row) == "late" {
				t.Fatal("stale or failed write was not rejected durably")
			}
		})
	}
}

func TestMagpiePluginExecutionStreamCommit(t *testing.T) {
	a := pluginExecutionGrant("one")
	m, store, e := newPluginExecutionTest(t, a)
	var attempt context.Context
	e.run = func(ctx context.Context, _ *Auth) error { attempt = ctx; return nil }
	e.stream = make(chan cliproxyexecutor.StreamChunk, 1)
	e.stream <- cliproxyexecutor.StreamChunk{Payload: []byte("data: first\n\n")}
	result, err := m.ExecuteStream(t.Context(), []string{a.Provider}, cliproxyexecutor.Request{Model: pluginTestRoute}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if chunk, ok := <-result.Chunks; !ok || chunk.Err != nil || len(chunk.Payload) == 0 {
		t.Fatal("missing first chunk")
	}
	err = CommitPluginExecutionAuth(attempt, pluginExecutionGrant("stream"))
	close(e.stream)
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
	if err != nil || magpieRevision(store.row) != "stream" || PluginExecutionCurrent(attempt) {
		t.Fatalf("stream did not keep and retire its grant: %v", err)
	}
}

func TestMagpiePluginExecutionUnauthorizedRenewal(t *testing.T) {
	a := pluginExecutionGrant("one")
	m, store, e := newPluginExecutionTest(t, a)
	plugin := &magpieTestRefresher{run: func(*Auth) (*Auth, error) { return pluginExecutionGrant("renewed"), nil }}
	m.SetPluginAuthRefresher(plugin)
	var first context.Context
	attempts := 0
	e.run = func(ctx context.Context, selected *Auth) error {
		attempts++
		if attempts == 1 {
			first = context.WithoutCancel(ctx)
			return &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}
		}
		if PluginExecutionCurrent(first) || magpieRevision(selected) != "renewed" || PluginGrantLineage(selected) != "one" {
			t.Fatal("retry did not rebind to the manager's committed renewal")
		}
		return nil
	}
	if err := executePluginTest(t.Context(), m, pluginTestRoute); err != nil || attempts != 2 || plugin.calls.Load() != 1 || magpieRevision(store.row) != "renewed" {
		t.Fatalf("manager did not renew once and retry: attempts=%d err=%v", attempts, err)
	}
}

func TestMagpiePluginExecutionSuspension(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		a := pluginExecutionGrant("one")
		wait := 6 * time.Hour
		result := Result{AuthID: a.ID, Provider: a.Provider, Model: "upstream", Error: &Error{HTTPStatus: status}, CredentialScope: true, RetryAfter: &wait}
		ApplyCredentialResult(a, result, now, CredentialResultPolicy{})
		if IsAuthAvailableForModel(a, "other", now.Add(wait-time.Second)) || !IsAuthAvailableForModel(a, "other", now.Add(wait+time.Second)) {
			t.Fatalf("HTTP %d lost account deadline", status)
		}
	}
}
