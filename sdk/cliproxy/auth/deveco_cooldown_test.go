package auth

import (
	"testing"
	"time"
)

func TestDevEcoCredentialSuspensionSurvivesRefresh(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, model := range []string{"one", ""} {
		a := &Auth{ID: "dev", Provider: "deveco", Status: StatusActive}
		wait := 14 * 24 * time.Hour
		result := Result{Provider: a.Provider, AuthID: a.ID, Model: model, Error: &Error{HTTPStatus: 403, Message: "account has been suspended"}, CredentialScope: true, RetryAfter: &wait}
		if !ApplyCredentialResult(a, result, now, CredentialResultPolicy{}) {
			t.Fatal("lost credential scope")
		}
		fresh := &Auth{ID: a.ID, Provider: a.Provider, Status: StatusActive}
		RestoreRefreshedCredentialCooldowns(fresh, CredentialCooldowns(a, now, false), now.Add(time.Hour))
		for _, record := range []*Auth{a, fresh} {
			if record.Disabled || record.RequiresSignIn || IsAuthAvailableForModel(record, "two", now.Add(wait-time.Second)) || !IsAuthAvailableForModel(record, "two", now.Add(wait+time.Second)) {
				t.Errorf("model %q: suspension not honored: %v", model, record.NextRetryAfter)
			}
		}
	}
}
