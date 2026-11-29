package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

const testBatchUpdatePath = "/api/admin/accounts/batch-update"

func testBatchUpdateRouter(h *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST(testBatchUpdatePath, h.BatchUpdateAccounts)
	return router
}

func postTestBatchUpdate(t *testing.T, router http.Handler, body string, status int) map[string]json.RawMessage {
	t.Helper()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, testBatchUpdatePath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != status {
		t.Fatalf("batch update %s: status %d, want %d: %s", body, recorder.Code, status, recorder.Body.String())
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode batch response: %v", err)
	}
	return payload
}

func assertTestBatchUpdateSuccess(t *testing.T, payload map[string]json.RawMessage, success, failed int, missed ...int64) {
	t.Helper()
	if string(payload["success"]) != fmt.Sprint(success) || string(payload["failed"]) != fmt.Sprint(failed) {
		t.Fatalf("want success=%d failed=%d: %v", success, failed, payload)
	}
	raw, present := payload["not_updated_ids"]
	if len(missed) == 0 {
		if present {
			t.Fatalf("not_updated_ids must be omitted: %s", raw)
		}
		return
	}
	var got []int64
	if err := json.Unmarshal(raw, &got); err != nil || !slices.Equal(got, missed) {
		t.Fatalf("not_updated_ids = %s, want %v (decode error: %v)", raw, missed, err)
	}
}

func assertTestBatchUpdateError(t *testing.T, payload map[string]json.RawMessage, message string) {
	t.Helper()
	var got string
	if err := json.Unmarshal(payload["error"], &got); err != nil || !strings.Contains(got, message) {
		t.Fatalf("batch error = %s, want a message containing %q (decode error: %v)", payload["error"], message, err)
	}
	for _, field := range []string{"success", "failed", "not_updated_ids"} {
		if _, present := payload[field]; present {
			t.Fatalf("HTTP error must not contain %q: %s", field, payload[field])
		}
	}
}

func TestBatchUpdateAccountsReportsOnlyActuallyMissedIDs(t *testing.T) {
	h, ids, _ := newPagedAccountsHandler(t)
	router := testBatchUpdateRouter(h)
	ctx := context.Background()
	warmRequestCountCache(h, database.UpstreamChannelCodex)
	selector := &accountOperationSelector{Channel: database.UpstreamChannelCodex}
	resolved, err := h.resolveAccountOperationSelector(ctx, selector)
	if err != nil || !slices.Equal(resolved, ids) {
		t.Fatalf("warm selector = %v (%v), want %v", resolved, err, ids)
	}
	deleted, missing := ids[1], ids[2]+1000
	if err := h.db.SoftDeleteAccount(ctx, deleted); err != nil {
		t.Fatal(err)
	}

	// The selector's cached result still includes the concurrently deleted ID.
	payload := postTestBatchUpdate(t, router, `{"selector":{"channel":"codex"},"locked":true}`, http.StatusOK)
	assertTestBatchUpdateSuccess(t, payload, 2, 1, deleted)
	payload = postTestBatchUpdate(t, router, fmt.Sprintf(`{"ids":[%d,%d,%d,%d,0,-1,%d],"locked":false}`,
		missing, ids[0], deleted, ids[0], missing), http.StatusOK)
	assertTestBatchUpdateSuccess(t, payload, 1, 2, missing, deleted)
	payload = postTestBatchUpdate(t, router, fmt.Sprintf(`{"ids":[%d,%d],"locked":true}`, ids[0], ids[2]), http.StatusOK)
	assertTestBatchUpdateSuccess(t, payload, 2, 0)
	payload = postTestBatchUpdate(t, router, fmt.Sprintf(`{"ids":[%d,%d],"locked":true}`, deleted, missing), http.StatusOK)
	assertTestBatchUpdateSuccess(t, payload, 0, 2)
}

func insertBatchTagAccount(t *testing.T, h *Handler, name string, tags []string) *auth.Account {
	t.Helper()
	ctx := context.Background()
	id, err := h.db.InsertAccount(ctx, name, "rt_"+name, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.SetAccountTags(ctx, id, tags); err != nil {
		t.Fatal(err)
	}
	account := &auth.Account{DBID: id, AccessToken: "token_" + name, Status: auth.StatusReady, Tags: slices.Clone(tags)}
	h.store.AddAccount(account)
	return account
}

func assertBatchAccountTags(t *testing.T, h *Handler, account *auth.Account, want []string) *database.AccountRow {
	t.Helper()
	row, err := h.db.GetAccountByID(context.Background(), account.DBID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(row.Tags, want) {
		t.Fatalf("account %d stored tags = %v, want %v", account.DBID, row.Tags, want)
	}
	account.Mu().RLock()
	got := slices.Clone(account.Tags)
	account.Mu().RUnlock()
	if !slices.Equal(got, want) {
		t.Fatalf("account %d runtime tags = %v, want %v", account.DBID, got, want)
	}
	return row
}

func TestBatchUpdateAccountsTagModesPersistAndSyncRuntime(t *testing.T) {
	h := &Handler{db: newTestAdminDB(t), store: auth.NewStore(nil, nil, nil)}
	router := testBatchUpdateRouter(h)
	a := insertBatchTagAccount(t, h, "batch-tags-a", []string{"Only A", "Ops"})
	b := insertBatchTagAccount(t, h, "batch-tags-b", []string{"Only B", " BLUE "})
	ctx := context.Background()
	group, err := h.db.CreateAccountGroup(ctx, "tags group", "", "#2563eb", 0, 0, sql.NullInt64{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	key, err := h.db.InsertAPIKey(ctx, "tags key", "tag-fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	payload := postTestBatchUpdate(t, router, fmt.Sprintf(`{"ids":[%d],"group_ids":[%d],"allowed_api_key_ids":[%d]}`, a.DBID, group, key), http.StatusOK)
	assertTestBatchUpdateSuccess(t, payload, 1, 0)

	// A delta is based on each persisted tag set, not the request or local runtime state.
	h.store.ApplyAccountTags(a.DBID, []string{"stale local value"})
	request := func(fields string) {
		t.Helper()
		body := fmt.Sprintf(`{"ids":[%d,%d],%s}`, a.DBID, b.DBID, fields)
		assertTestBatchUpdateSuccess(t, postTestBatchUpdate(t, router, body, http.StatusOK), 2, 0)
	}
	request(`"tags_mode":"add","tags":[" ops "," Blue ","blue","新标签","  "],"scheduler_priority":7`)
	row := assertBatchAccountTags(t, h, a, []string{"Only A", "Ops", "Blue", "新标签"})
	assertBatchAccountTags(t, h, b, []string{"Only B", " BLUE ", "ops", "新标签"})
	if groups, err := h.db.GetAccountGroupIDs(ctx, a.DBID); err != nil || !slices.Equal(groups, []int64{group}) {
		t.Fatalf("tag update changed group membership: %v (%v)", groups, err)
	}
	a.Mu().RLock()
	runtimeGroups := slices.Clone(a.GroupIDs)
	a.Mu().RUnlock()
	if !slices.Equal(runtimeGroups, []int64{group}) {
		t.Fatalf("tag update changed runtime group membership: %v", runtimeGroups)
	}
	if dbKeys, runtimeKeys := row.GetCredentialInt64Slice("allowed_api_key_ids"), a.GetAllowedAPIKeyIDs(); !slices.Equal(dbKeys, []int64{key}) || !slices.Equal(runtimeKeys, []int64{key}) {
		t.Fatalf("tag update changed key restrictions: db=%v runtime=%v", dbKeys, runtimeKeys)
	}
	if priority, ok := row.GetCredentialInt64("scheduler_priority"); !ok || priority != 7 || a.GetSchedulerPriority() != 7 {
		t.Fatalf("combined priority patch was not applied: db=%d runtime=%d", priority, a.GetSchedulerPriority())
	}

	request(`"tags_mode":"remove","tags":["  bLuE ","OPS","ops","not present"]`)
	assertBatchAccountTags(t, h, a, []string{"Only A", "新标签"})
	assertBatchAccountTags(t, h, b, []string{"Only B", "新标签"})
	request(`"tags_mode":"replace","tags":[" Replace ","replace"]`)
	assertBatchAccountTags(t, h, a, []string{"Replace"})
	assertBatchAccountTags(t, h, b, []string{"Replace"})
	request(`"tags":["Legacy"]`)
	assertBatchAccountTags(t, h, a, []string{"Legacy"})
	assertBatchAccountTags(t, h, b, []string{"Legacy"})
	request(`"tags":null`)
	assertBatchAccountTags(t, h, a, nil)
	assertBatchAccountTags(t, h, b, nil)
}

func TestBatchUpdateAccountsRejectsInvalidTagModesWithoutWrites(t *testing.T) {
	h := &Handler{db: newTestAdminDB(t), store: auth.NewStore(nil, nil, nil)}
	router := testBatchUpdateRouter(h)
	account := insertBatchTagAccount(t, h, "tags-invalid", []string{"keep"})
	for _, tc := range []struct {
		name, fields, message string
	}{
		{"unknown", `"tags_mode":"append","tags":["x"]`, "tags_mode"},
		{"empty-mode", `"tags_mode":"","tags":["x"]`, "tags_mode"},
		{"null-mode", `"tags_mode":null,"tags":["x"]`, "tags_mode"},
		{"non-string-mode", `"tags_mode":1,"tags":["x"]`, "tags_mode"},
		{"replace-without-tags", `"tags_mode":"replace"`, "tags_mode"},
		{"add-without-tags", `"tags_mode":"add"`, "tags_mode"},
		{"add-blank", `"tags_mode":"add","tags":["  "]`, "非空 tags"},
		{"remove-empty", `"tags_mode":"remove","tags":[]`, "非空 tags"},
		{"remove-null", `"tags_mode":"remove","tags":null`, "非空 tags"},
		{"long-tag", fmt.Sprintf(`"tags_mode":"add","tags":[%q]`, strings.Repeat("字", 41)), "40"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"ids":[%d],"enabled":false,%s}`, account.DBID, tc.fields)
			assertTestBatchUpdateError(t, postTestBatchUpdate(t, router, body, http.StatusBadRequest), tc.message)
			if row := assertBatchAccountTags(t, h, account, []string{"keep"}); !row.Enabled {
				t.Fatal("invalid tag patch changed enabled state")
			}
		})
	}
}

func TestBatchUpdateAccountsTagFailureRollsBackWholeBatch(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
	}{
		{"tag-limit", "32", http.StatusBadRequest},
		{"database-error", "forced tag write failure", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "batch-tags.sqlite")
			db, err := database.New("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			h := &Handler{db: db, store: auth.NewStore(nil, nil, nil)}
			router := testBatchUpdateRouter(h)
			a := insertBatchTagAccount(t, h, "rollback-a", []string{"keep-a"})
			bTags := []string{"keep-b"}
			if tc.status == http.StatusBadRequest {
				for len(bTags) < database.MaxAccountTags {
					bTags = append(bTags, fmt.Sprintf("tag-%d", len(bTags)))
				}
			}
			b := insertBatchTagAccount(t, h, "rollback-b", bTags)
			if tc.status == http.StatusInternalServerError {
				raw, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				if _, err := raw.Exec(fmt.Sprintf(`CREATE TRIGGER reject_batch_tag_patch BEFORE UPDATE OF tags ON accounts
					WHEN NEW.id = %d BEGIN SELECT RAISE(ABORT, 'forced tag write failure'); END`, b.DBID)); err != nil {
					t.Fatal(err)
				}
			}
			body := fmt.Sprintf(`{"ids":[%d,%d,%d],"tags_mode":"add","tags":["new"],"enabled":false}`, a.DBID, b.DBID, b.DBID+1000)
			assertTestBatchUpdateError(t, postTestBatchUpdate(t, router, body, tc.status), tc.message)
			if x, y := assertBatchAccountTags(t, h, a, []string{"keep-a"}), assertBatchAccountTags(t, h, b, bTags); !x.Enabled || !y.Enabled {
				t.Fatal("failed tag batch committed non-tag changes")
			}
		})
	}
}
