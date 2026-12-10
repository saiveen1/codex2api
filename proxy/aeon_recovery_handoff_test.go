package proxy

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestAeonRecoverySnapshotProgress(t *testing.T) {
	v := parkedSnapshot{Calls: []callSnapshot{{ID: "a"}, {ID: "b"}}, ReadRetry: &readRetrySnapshot{}}
	if err := v.validateProgress(); err != nil || v.restore().repliesStarted != 2 {
		t.Fatalf("legacy read-only batch restored with incorrect progress: %v", err)
	}
	v.ReadRetry.BatchProgress = true
	v.ReadRetry.RepliesStarted = 1
	if err := v.validateProgress(); err != nil || v.restore().repliesStarted != 1 {
		t.Fatalf("partial batch restored with incorrect progress: %v", err)
	}
	for _, count := range []int{-1, 0, 3} {
		v.ReadRetry.RepliesStarted = count
		if err := v.validateProgress(); err == nil {
			t.Fatalf("accepted invalid reply count %d", count)
		}
	}
}

func TestAeonReadRetryHandoffAcrossProcesses(t *testing.T) {
	const output = `{"type":"function_call_output","call_id":"c","output":"ok"}`
	body := []byte(`{"previous_response_id":"key","input":[` + output + `]}`)
	usage := map[string]any{"total_tokens": int64(11), "input_tokens_details": map[string]any{"cached_tokens": int64(3)}}
	fingerprint := aeonDigestJSON(output, true)
	if path := os.Getenv("ASB_TEST_READ_RETRY_HANDOFF"); path != "" {
		if err := LoadAeonHandoff(path); err != nil {
			t.Fatal(err)
		}
		for _, claim := range []struct {
			owner, account int64
			credential     string
			body           []byte
		}{
			{3, 2, "cred", body},
			{1, 3, "cred", body},
			{1, 2, "other", body},
			{1, 2, "cred", []byte(`{"previous_response_id":"key","input":[{"type":"function_call_output","call_id":"c","output":"changed"}]}`)},
		} {
			if _, err := aeonLookupContinuation(claim.owner, claim.body, claim.account, claim.credential); err == nil {
				t.Fatal("accepted mismatched recovery claim")
			}
		}
		r, err := aeonLookupContinuation(1, body, 2, "cred")
		if err != nil {
			t.Fatal(err)
		}
		defer r.slot.release()
		if r.park.readRetry == nil || r.park.repliesStarted != 1 || r.repliesStarted != 1 || len(r.answers) != 0 || r.park.thread != "H" || r.park.turn != "T" {
			t.Fatal("expected a read-only resume of the original turn")
		}
		if !reflect.DeepEqual(r.interruptedUsage, usage) || !r.park.usageSeen[fingerprint] {
			t.Fatal("usage or its fingerprint changed during handoff")
		}
		return
	}

	for _, mode := range []string{"checkpoint", "journal"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "handoff")
			old := aeonParkStore
			aeonParkStore = newAeonContinuationStore()
			defer func() { aeonParkStore = old }()
			var outputs aeonHistoryDigest
			outputs.add(fingerprint)
			p := &aeonParked{
				owner: 1, account: 2, credential: "cred", thread: "H", turn: "T",
				calls: []aeonPendingCall{{id: "c", request: "r"}}, expires: time.Now().Add(time.Hour),
				readRetry: &outputs, repliesStarted: 1, unpublishedUsage: usage, usageSeen: map[aeonDigest]bool{fingerprint: true},
			}
			if mode == "journal" {
				if err := aeonParkStore.loadPending(path + ".pending"); err != nil {
					t.Fatal(err)
				}
				initial := *p
				initial.readRetry, initial.repliesStarted = nil, 0
				initial.unpublishedUsage = nil
				if err := aeonParkStore.persistPending("key", &initial); err != nil {
					t.Fatal(err)
				}
				aeonParkStore.entries["key"] = &initial
				resume, err := aeonLookupContinuation(1, body, 2, "cred")
				if err != nil {
					t.Fatal(err)
				}
				resume.interruptedUsage = usage
				if err := resume.checkpointReply(); err != nil {
					t.Fatal(err)
				}
			} else {
				aeonParkStore.entries["key"] = p
				if err := SaveAeonHandoff(path); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAeonReadRetryHandoffAcrossProcesses$")
			cmd.Env = append(os.Environ(), "ASB_TEST_READ_RETRY_HANDOFF="+path)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if mode == "journal" {
				if err := aeonParkStore.writePending("key", snapshotPark(p)); !errors.Is(err, errAeonJournalReplaced) {
					t.Fatalf("old process attempted update: %v", err)
				}
				if err := aeonParkStore.removePending("key"); !errors.Is(err, errAeonJournalReplaced) {
					t.Fatalf("old process attempted deletion: %v", err)
				}
			}
		})
	}
}
