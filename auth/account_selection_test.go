package auth

import (
	"context"
	"testing"
	"time"

	"github.com/codex2api/cache"
)

func TestAccountSelectionReasonsFromAcquisitionBranches(t *testing.T) {
	for _, source := range []string{"local", "cached"} {
		t.Run(source, func(t *testing.T) {
			const key = "synthetic-affinity"
			bound := &Account{DBID: 1, AccessToken: "tok-1"}
			fallback := &Account{DBID: 2, AccessToken: "tok-2"}
			store := (&Store{accounts: []*Account{bound, fallback}}).withMaxConcurrency(1)
			store.SetAffinityMode(AffinityModeStrict)
			if source == "local" {
				store.BindSessionAffinity(key, bound, "")
			} else {
				store.tokenCache = cache.NewMemory(1)
				t.Cleanup(func() { _ = store.tokenCache.Close() })
				if err := store.tokenCache.SetSessionAffinity(t.Context(), key, cache.SessionAffinityBinding{AccountID: bound.DBID}, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			assert := func(acc, wantAccount *Account, guard SessionAffinityGuard, want AccountSelectionReason) {
				t.Helper()
				if acc != wantAccount || guard.SelectionReason() != want || guard.PreservesExisting() != (want == AccountSelectionOverflow) {
					t.Fatalf("got account %p reason=%q preserve=%t; want account %p reason=%q", acc, guard.SelectionReason(), guard.PreservesExisting(), wantAccount, want)
				}
			}
			opts := SelectionOptions{Policy: DispatchPolicyStandard}
			held := store.TakePreferredAccountWithDispatch(bound.DBID, 0, nil, nil, opts.Policy)
			if held != bound {
				t.Fatal("could not fill the bound account's only slot")
			}
			acc, _, guard := store.NextForContinuationWithDispatchGuardForProvider(opts, key, 0, nil, nil)
			assert(acc, nil, guard, "")
			acc, _, guard = store.NextForSessionWithDispatchGuardForProvider(opts, key, 0, nil, nil)
			assert(acc, fallback, guard, AccountSelectionOverflow)
			store.BindSessionAffinityWithGuard(key, acc, "", guard)
			store.Release(acc)
			store.Release(held)

			acc, _, guard = store.NextForSessionWithDispatchGuardForProvider(opts, key, 0, nil, nil)
			assert(acc, bound, guard, AccountSelectionAffinity)
			store.Release(acc)
			acc, _, guard, err := store.WaitForDispatchAvailableForProvider(context.Background(), key, time.Second, 0, nil, nil, opts, true)
			if err != nil {
				t.Fatal(err)
			}
			assert(acc, bound, guard, AccountSelectionContinuation)
			store.Release(acc)

			// A real fresh pick can return the very same account as the prior
			// binding; it says nothing about account rotation.
			onlyBound := func(a *Account) bool { return a == bound }
			acc, _, guard = store.NextForContinuationWithDispatchGuardForProvider(opts, "no-binding", 0, nil, onlyBound)
			assert(acc, bound, guard, AccountSelectionFresh)
			store.Release(acc)
			acc, _, guard = store.NextForSessionWithDispatchGuardForProvider(opts, key, 0, map[int64]bool{bound.DBID: true}, nil)
			assert(acc, fallback, guard, AccountSelectionFresh)
			store.Release(acc)
		})
	}
}
