package auth

import (
	"testing"

	"github.com/codex2api/cache"
	"github.com/codex2api/database"
)

func TestAccountDeactivationUnbindPolicy(t *testing.T) {
	ctx := t.Context()
	db := newProxyPoolReloadTestDB(t)
	tc := cache.NewMemory(1)
	t.Cleanup(func() { _ = tc.Close() })
	store := NewStore(db, tc, &database.SystemSettings{MaxConcurrency: 1})
	t.Cleanup(store.Stop)
	const pin = "http://proxy.example.invalid:8080"
	add := func(label string) *Account {
		t.Helper()
		id, err := db.InsertAccountWithCredentials(ctx, label, map[string]any{"refresh_token": label}, pin)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.LoadAccountByID(ctx, id); err != nil {
			t.Fatal(err)
		}
		return store.FindByID(id)
	}
	first, sibling := add("first"), add("sibling")
	check := func(acc *Account, want string, deactivated bool) {
		t.Helper()
		row, err := db.GetAccountByID(ctx, acc.ID())
		if err != nil {
			t.Fatal(err)
		}
		if row.ProxyURL != want || acc.GetProxyURL() != want || (row.ErrorMessage == "account_deactivated") != deactivated {
			t.Fatalf("account %d: db pin %q, runtime pin %q, error %q", acc.ID(), row.ProxyURL, acc.GetProxyURL(), row.ErrorMessage)
		}
	}
	store.MarkRecoveryAccountDeactivated(first.ID(), first.GetCredentialGeneration()+1, first.GetCredentialFamilyID())
	for _, body := range []string{`{"error":{"code":"workspace_deactivated"}}`, `{"error":{"message":"account_deactivated"}}`, `{"code":"refresh_token_invalidated"}`} {
		if store.ObserveAccountDeactivation(first, 403, []byte(body)) {
			t.Fatalf("not an account deactivation: %s", body)
		}
	}
	check(first, pin, false)
	store.MarkRecoveryAccountDeactivated(first.ID(), first.GetCredentialGeneration(), first.GetCredentialFamilyID())
	check(first, "", true)
	check(sibling, pin, false)
	store.SetAutoUnbindDeactivatedProxyEnabled(false)
	if !store.ObserveAccountDeactivation(sibling, 403, []byte(`{"error":{"code":"account_deactivated"}}`)) {
		t.Fatal("structured account deactivation not observed")
	}
	check(sibling, pin, true)
}
