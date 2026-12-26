package auth

import (
	"testing"
	"time"
)

func TestLoomyDerivedExpiryPreservesHardDeadlines(t *testing.T) {
	issued := time.Date(2025, 1, 1, 0, 0, 0, 123000000, time.UTC)
	estimate := issued.Add(14 * 24 * time.Hour).Truncate(time.Second)
	a := &Auth{Provider: "loomy", Metadata: map[string]any{
		"access_token": "session", "timestamp": issued.UnixMilli(), "expired": estimate.Format(time.RFC3339),
	}}
	if _, ok := a.AccessTokenExpirationTime(); ok || !a.SessionTokenExpiry().active.IsZero() {
		t.Fatal("local estimate blocked scheduling")
	}
	assertExpiry := func(want time.Time) {
		t.Helper()
		if expiry, ok := a.AccessTokenExpirationTime(); !ok || !expiry.Equal(want) {
			t.Fatalf("got %v want %v", expiry, want)
		}
	}
	a.RejectedAccessToken = "session"
	assertExpiry(time.Unix(0, 0))
	a.RejectedAccessToken = ""
	a.Provider = "other"
	assertExpiry(estimate)
	a.Provider = "loomy"
	a.Metadata["expires_at"] = issued.Format(time.RFC3339Nano)
	assertExpiry(issued)
	delete(a.Metadata, "expires_at")
	a.Metadata["expired"] = issued.Format(time.RFC3339Nano)
	assertExpiry(issued)
	delete(a.Metadata, "timestamp")
	assertExpiry(issued)
}
