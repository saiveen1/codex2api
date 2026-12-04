package database

import (
	"path/filepath"
	"testing"
)

func TestMatchOAuthGatewayAccounts(t *testing.T) {
	db, err := New("sqlite", filepath.Join(t.TempDir(), "matches.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	insert := func(email, workspace string) int64 {
		t.Helper()
		id, err := db.InsertAccountWithCredentials(ctx, "match", map[string]any{"email": email, "user_id": "user-original", "workspace_id": workspace, "refresh_token": "fixture-" + workspace}, "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := insert("one@example.invalid", "workspace-original")
	insert("two@example.invalid", "workspace-first")
	insert("two@example.invalid", "workspace-second")
	insert("incomplete@example.invalid", "")
	gone := insert("gone@example.invalid", "workspace-gone")
	if err := db.SoftDeleteAccount(ctx, gone); err != nil {
		t.Fatal(err)
	}
	matches, err := db.MatchOAuthGatewayAccounts(ctx, []string{" One@Example.Invalid ", "one@example.invalid", "two@example.invalid", "gone@example.invalid", "incomplete@example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 4 || matches["one@example.invalid"].AccountID != id || matches["one@example.invalid"].Status != "matched" || len(matches["one@example.invalid"].CredentialVersion) != 64 || matches["two@example.invalid"] != (OAuthGatewayMatch{Status: "ambiguous"}) || matches["gone@example.invalid"].Status != "not_found" || matches["incomplete@example.invalid"].Status != "unsupported" {
		t.Fatalf("unexpected matches: %+v", matches)
	}
}
