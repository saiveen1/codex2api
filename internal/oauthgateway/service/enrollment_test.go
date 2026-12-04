package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/codex2api/internal/oauthgateway/upstream"
)

type enrollmentTestTarget struct {
	*recoveryTestTarget
	needsRecovery bool
	status        string
}

func (target *enrollmentTestTarget) RecoveryEnrollmentCandidates(_ context.Context, ids []string) (map[string]EnrollmentCandidate, error) {
	out := map[string]EnrollmentCandidate{}
	for _, id := range ids {
		if id == target.snapshot.Identifier {
			out[id] = EnrollmentCandidate{Snapshot: target.snapshot, NeedsRecovery: target.needsRecovery, Status: target.status}
		}
	}
	return out, nil
}

func enrollmentFixture(t *testing.T, failed bool) (*App, *memoryStore, *enrollmentTestTarget, EnrollmentInput) {
	a, store, recovery := newRecoveryFixture(t)
	target := &enrollmentTestTarget{recoveryTestTarget: recovery, needsRecovery: failed, status: "matched"}
	a.target = target
	in := EnrollmentInput{Accounts: []EnrollmentAccount{{AccountID: 42, CredentialVersion: RecoveryEnrollmentVersion(target.snapshot), Identifier: " ONE@example.invalid ", Password: " keep spaces ", TOTPSecret: "jbswy3dpehpk3pxp"}}}
	return a, store, target, in
}

func TestEnrollRecoveryStandbyAndIdempotency(t *testing.T) {
	a, store, target, in := enrollmentFixture(t, false)
	before := target.snapshot
	result, err := a.EnrollRecovery(t.Context(), in)
	if err != nil || result.Enabled != 1 || result.Queued != 0 || !a.RecoveryEnabled(42) {
		t.Fatalf("enroll: %+v %v", result, err)
	}
	state, _ := store.View()
	if len(state.Jobs) != 0 || target.submits != 0 || target.recovered != 0 || target.snapshot != before {
		t.Fatal("enrollment mutated credentials or authorized a healthy account")
	}
	r := state.Recoveries[0]
	if r.State != "ready" || r.Material.Password != " keep spaces " || r.Material.TOTPSecret != "JBSWY3DPEHPK3PXP" || r.Material.ExpectedIdentity == nil || *r.Material.ExpectedIdentity != before.Identity || r.Options.ProxyMode != "system" {
		t.Fatal("material or identity guard lost")
	}
	in.Accounts[0].Password = "do-not-overwrite"
	result, err = a.EnrollRecovery(t.Context(), in)
	if err != nil || result.AlreadyEnabled != 1 || result.Enabled != 0 {
		t.Fatal("replay not idempotent", err)
	}
	state, _ = store.View()
	if state.Recoveries[0].Material.Password != r.Material.Password {
		t.Fatal("overwrote enabled material")
	}
	if err = a.DisableRecovery(42); err != nil {
		t.Fatal(err)
	}
	result, err = a.EnrollRecovery(t.Context(), in)
	if err != nil || result.Skipped != 1 || result.Rows[0].Status != "account_changed" || a.RecoveryEnabled(42) {
		t.Fatal("stale request re-enabled a stopped account", err)
	}
	states, _ := a.EnrollmentStates()
	in.Accounts[0].RecoveryEpoch = states[42].Epoch
	if result, err = a.EnrollRecovery(t.Context(), in); err != nil || result.Enabled != 1 {
		t.Fatal("fresh preview could not enroll", err)
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), in.Accounts[0].Password) || strings.Contains(string(raw), "JBSWY") {
		t.Fatal("material leaked in result")
	}
}

func TestEnrollRecoveryPersonalFreeUsesReturnResult(t *testing.T) {
	a, store, target, in := enrollmentFixture(t, true)
	strict := target.snapshot
	target.snapshot.PersonalFree = true
	if !target.snapshot.SameCredentialVersion(strict) || strict.SameCredentialVersion(target.snapshot) {
		t.Fatal("queued strict jobs must stay strict, and Free jobs must retain their Free eligibility")
	}
	target.snapshot.Identity.ChatGPTAccountID = ""
	in.Accounts[0].CredentialVersion = RecoveryEnrollmentVersion(target.snapshot)
	cap := capabilities()
	cap.Recovery.ReturnResultPolicy = ""
	if checkRecoveryCapability(cap, target.snapshot) == nil {
		t.Fatal("accepted a gateway without return_result capability")
	}
	result, err := a.EnrollRecovery(t.Context(), in)
	if err != nil || result.Queued != 1 {
		t.Fatalf("Free enrollment not queued: %+v %v", result, err)
	}
	if _, err := a.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	state, _ := store.View()
	if len(state.Jobs) != 1 {
		t.Fatal("Free recovery job missing")
	}
	view := drive(t, a, state.Jobs[0].ID)
	if view.Imported != 1 || target.recovered != 1 || target.submits != 1 || target.imports != 0 {
		t.Fatalf("Free recovery did not update the existing account: %+v", view.JobSummary)
	}
	for _, request := range target.requests {
		if request.RequestID == state.Jobs[0].ID && request.IdentityPolicy == upstream.ReturnResultIdentityPolicy && request.Accounts[0].ExpectedIdentity == nil {
			return
		}
	}
	t.Fatal("worker did not submit the declared return_result policy")
}

func TestEnrollRecoveryInvalidAccountReauthorizesAfterRestart(t *testing.T) {
	a, store, target, in := enrollmentFixture(t, true)
	result, err := a.EnrollRecovery(t.Context(), in)
	if err != nil || result.Queued != 1 || result.Enabled != 1 {
		t.Fatal("not queued", result, err)
	}
	state, _ := store.View()
	if len(state.Jobs) != 0 || state.Recoveries[0].State != "pending" || state.Recoveries[0].PendingGeneration != target.snapshot.Generation {
		t.Fatal("pending registration was not durable")
	}
	if _, _, err := a.Create(exampleInput("duplicate-while-pending")); err == nil {
		t.Fatal("ordinary authorization bypassed pending enrollment")
	}
	reopened := store.reopen(t)
	restarted, err := New(reopened, target, true)
	if err != nil {
		t.Fatal(err)
	}
	if !restarted.RecoveryEnabled(42) {
		t.Fatal("restart lost opt-in")
	}
	if _, err := restarted.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	state, _ = reopened.View()
	if len(state.Jobs) != 1 {
		t.Fatal("no automatic job for the already-invalid account")
	}
	job := state.Jobs[0]
	if !job.AutoRecovery || job.Recovery.AccountID != 42 || len(job.GroupIDs) != 0 || job.RuntimeProxy != "" || job.PauseAutoDetection {
		t.Fatal("wrong recovery destination")
	}
	view := drive(t, restarted, job.ID)
	if view.Imported != 1 || target.recovered != 1 || target.submits != 1 || target.imports != 0 || target.refreshCalls != 0 {
		t.Fatalf("reauthorization failed or inserted an account: %+v", view.JobSummary)
	}
	state, _ = reopened.View()
	if state.Recoveries[0].LastOutcome != reauthorizationSucceeded || state.Recoveries[0].Snapshot.Generation != 2 {
		t.Fatal("success did not update enrollment")
	}
}

func TestEnrollRecoveryGuards(t *testing.T) {
	for _, scenario := range []string{"version", "identity", "epoch", "ambiguous", "unavailable", "material", "busy", "storage", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			a, store, target, in := enrollmentFixture(t, true)
			switch scenario {
			case "version":
				target.snapshot.Generation++
			case "identity":
				target.snapshot.Identity.ChatGPTUserID = "someone-else"
			case "epoch":
				in.Accounts[0].RecoveryEpoch = 4
			case "ambiguous", "unavailable":
				target.status = scenario
			case "material":
				in.Accounts[0].TOTPSecret = "bad"
			case "busy":
				if _, _, err := a.Create(exampleInput("busy")); err != nil {
					t.Fatal(err)
				}
			case "storage":
				store.beforeCommit = func(*State) error { return errors.New("synthetic failure") }
			case "duplicate":
				in.Accounts = append(in.Accounts, in.Accounts[0])
			}
			result, err := a.EnrollRecovery(t.Context(), in)
			if err == nil && result.Enabled != 0 {
				t.Fatal("invalid enrollment accepted")
			}
			if (scenario == "storage" || scenario == "duplicate") && err == nil {
				t.Fatal("expected transactional refusal")
			}
			state, _ := store.View()
			if len(state.Recoveries) != 0 || a.RecoveryEnabled(42) || target.submits != 0 {
				t.Fatal("refusal left active material or upstream side effects")
			}
		})
	}
}

func TestEnrollRecoveryClosesUnauthorizedPublicationWindow(t *testing.T) {
	a, store, target, in := enrollmentFixture(t, false)
	store.beforeCommit = func(s *State) error {
		if len(s.Recoveries) == 1 && !a.RecoveryEnabled(42) {
			target.needsRecovery = true
			a.RequestRecovery(42, 1, false) // This signal is intentionally ignored before publication.
		}
		return nil
	}
	result, err := a.EnrollRecovery(t.Context(), in)
	if err != nil || result.Queued != 1 {
		t.Fatal("401 in publication window lost", result, err)
	}
	state, _ := store.View()
	if state.Recoveries[0].State != "pending" {
		t.Fatal("missed 401 was not persisted")
	}
}

func TestEnrollRecoveryWaitsForOrdinaryAuthorization(t *testing.T) {
	a, store, target, in := enrollmentFixture(t, false)
	if _, err := a.EnrollRecovery(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Create(exampleInput("ordinary-first")); err != nil {
		t.Fatal(err)
	}
	a.RequestRecovery(42, 1, false)
	if _, err := a.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	state, _ := store.View()
	if len(state.Jobs) != 1 || state.Jobs[0].ID != "ordinary-first" || state.Recoveries[0].State != "pending" || target.recovered != 0 {
		t.Fatal("created overlapping OAuth job")
	}
}

func TestEnrollRecoveryConcurrentRequestsOnlyEnableOnce(t *testing.T) {
	a, store, _, in := enrollmentFixture(t, true)
	results := make(chan EnrollmentResult, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := a.EnrollRecovery(t.Context(), in)
			if err != nil {
				t.Error(err)
			}
			results <- result
		}()
	}
	wg.Wait()
	close(results)
	enabled, skipped := 0, 0
	for result := range results {
		enabled += result.Enabled
		skipped += result.AlreadyEnabled
	}
	state, _ := store.View()
	if enabled != 1 || skipped != 1 || len(state.Recoveries) != 1 || state.Recoveries[0].Epoch != 1 {
		t.Fatal("concurrent enrollments overwrote the record")
	}
}
