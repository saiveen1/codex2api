package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func TestImportTrainingOptOutFolderCommitOnly(t *testing.T) {
	h, _ := newTestAdminHandlerFixture(t)
	const key = "folder-privacy-fixture"
	h.adminSecretEnv = key
	h.store.SetUsageProbeConcurrency(1)
	h.store.SetImportUsageProbeEnabled(false)
	no := false
	if err := h.db.SaveInviteGuideConfig(t.Context(), database.InviteGuideConfig{Enabled: &no}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	calls := make(chan int64, 4)
	h.trainingOptOutSubmit = func(_ context.Context, _ *auth.Store, account *auth.Account, _, _ string) (string, error) {
		calls <- account.ID()
		return "submitted", nil
	}
	router := testFolderImportRouter(h)
	file := `{"accounts":[{"name":"folder-fixture","credentials":{"email":"folder@example.invalid","workspace_id":"folder-workspace","account_id":"folder-workspace","access_token":"synthetic-folder-token"}}]}`
	stage := func() string {
		t.Helper()
		w := testFolderImportRequest(t, router, key, "stage-last", "", 0, []string{file}, map[string]string{"format": "json"})
		session := w.Header().Get(accountImportSessionHeader)
		if w.Code != http.StatusNoContent || session == "" {
			t.Fatalf("stage status=%d", w.Code)
		}
		if w := testFolderImportRequest(t, router, key, "prepare", session, 0, nil, nil); w.Code != http.StatusNoContent {
			t.Fatalf("prepare status=%d", w.Code)
		}
		return session
	}
	cancelled := stage()
	if w := testFolderImportRequest(t, router, key, "cancel", cancelled, 0, nil, nil); w.Code != http.StatusNoContent {
		t.Fatalf("cancel status=%d", w.Code)
	}
	session := stage()
	drainImportProbeQueue(t, h)
	if len(calls) != 0 {
		t.Fatal("staging, preparing or cancellation submitted a privacy change")
	}
	result := testFolderImportResult(t, testFolderImportRequest(t, router, key, "commit", session, 0, nil, nil))
	if result.Success != 1 || len(result.CreatedIDs) != 1 {
		t.Fatalf("unexpected new account count: %d", result.Success)
	}
	if w := testFolderImportRequest(t, router, key, "commit", session, 0, nil, nil); w.Code != http.StatusConflict {
		t.Fatalf("commit replay status=%d", w.Code)
	}
	drainImportProbeQueue(t, h)
	if len(calls) != 1 || <-calls != result.CreatedIDs[0] {
		t.Fatal("expected one submission for the account actually created")
	}
}
