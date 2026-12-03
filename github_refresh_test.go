package main

import (
	"context"
	"testing"
	"time"
)

// v0.9.30: an expired stored OAuth login renews itself from
// the stored refresh token, rotates the refresh token, and
// does not renew again while the fresh token is valid.
func TestFreshGitHubTokenRenews(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := StoreGitHubToken("old-access"); err != nil {
		t.Fatal(err)
	}
	if err := StoreGitHubRefreshToken("refresh-1"); err != nil {
		t.Fatal(err)
	}
	defer DeleteGitHubToken()
	defer DeleteGitHubRefreshToken()
	s.setGitHubTokenExpiry(time.Now().Add(-time.Minute).UTC().Format(time.RFC3339))

	orig := oauthTokenRefresh
	defer func() { oauthTokenRefresh = orig }()
	tokenRefreshMu.Lock()
	tokenRefreshLastTry = time.Time{}
	tokenRefreshMu.Unlock()

	calls := 0
	oauthTokenRefresh = func(ctx context.Context, clientID, rt string) (map[string]any, error) {
		calls++
		if rt != "refresh-1" {
			t.Errorf("refresh presented token %q, want refresh-1", rt)
		}
		return map[string]any{
			"access_token":  "new-access",
			"refresh_token": "refresh-2",
			"expires_in":    float64(28800),
		}, nil
	}
	if got := s.resolveToken(); got != "new-access" {
		t.Fatalf("resolveToken = %q, want the renewed new-access", got)
	}
	if rt, _ := LoadGitHubRefreshToken(); rt != "refresh-2" {
		t.Fatalf("stored refresh token = %q, want the rotated refresh-2", rt)
	}
	if got := s.resolveToken(); got != "new-access" {
		t.Fatalf("second resolveToken = %q, want new-access", got)
	}
	if calls != 1 {
		t.Fatalf("refresh endpoint called %d times, want exactly 1", calls)
	}
}

// v0.9.30: a login with no recorded expiry (a pasted token,
// or one stored before this version) is used as-is — the
// renewal path must never disturb it.
func TestFreshGitHubTokenLeavesUnexpiredAlone(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	if err := StoreGitHubToken("pasted-token"); err != nil {
		t.Fatal(err)
	}
	defer DeleteGitHubToken()
	orig := oauthTokenRefresh
	defer func() { oauthTokenRefresh = orig }()
	oauthTokenRefresh = func(ctx context.Context, clientID, rt string) (map[string]any, error) {
		t.Error("refresh must not run for a token with no recorded expiry")
		return nil, nil
	}
	if got := s.resolveToken(); got != "pasted-token" {
		t.Fatalf("resolveToken = %q, want pasted-token untouched", got)
	}
}
