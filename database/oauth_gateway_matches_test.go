package database

import "testing"

func TestMatchOAuthGatewayAccounts(t *testing.T) {
	db := newOAuthGatewayStoreDB(t)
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
	if len(matches) != 4 || matches["one@example.invalid"] != (OAuthGatewayMatch{AccountID: id, Status: "matched"}) || matches["two@example.invalid"] != (OAuthGatewayMatch{Status: "ambiguous"}) || matches["gone@example.invalid"].Status != "not_found" || matches["incomplete@example.invalid"].Status != "unsupported" {
		t.Fatalf("unexpected matches: %+v", matches)
	}
}
