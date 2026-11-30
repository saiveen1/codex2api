package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

func TestTrainingOptOutAdminRoute(t *testing.T) {
	h, id, serve := trainingOptOutAdminFixture(t, nil)
	calls := 0
	var result string
	var submitErr error
	h.trainingOptOutSubmit = func(ctx context.Context, store *auth.Store, account *auth.Account, token, workspace string) (string, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 15*time.Second {
			t.Fatal("missing or excessive request deadline")
		}
		if account.ID() != id || token != "synthetic-bearer" || workspace != "original-workspace" {
			t.Fatal("submission did not use the original account identity")
		}
		if route, usable := store.ResolveUsableForwardProxyForAccount(account); !usable || route != "http://account-proxy.example:8080" {
			t.Fatal("submission did not receive the original account's egress configuration")
		}
		return result, submitErr
	}
	const confirmed = `{"confirmed":true}`
	for _, tc := range []struct {
		name, method, contentType, body string
		auth                            bool
		status                          int
	}{
		{"get", http.MethodGet, "application/json", confirmed, true, 404},
		{"unauthorized", http.MethodPost, "application/json", confirmed, false, 401},
		{"missing", http.MethodPost, "application/json", "", true, 400},
		{"false", http.MethodPost, "application/json", `{"confirmed":false}`, true, 400},
		{"string", http.MethodPost, "application/json", `{"confirmed":"true"}`, true, 400},
		{"duplicate", http.MethodPost, "application/json", `{"confirmed":false,"confirmed":true}`, true, 400},
		{"extra URL", http.MethodPost, "application/json", `{"confirmed":true,"url":"https://other.example"}`, true, 400},
		{"trailing JSON", http.MethodPost, "application/json", confirmed + `{}`, true, 400},
		{"oversized", http.MethodPost, "application/json", confirmed + strings.Repeat(" ", 512), true, 400},
		{"non JSON", http.MethodPost, "text/plain", confirmed, true, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := serve(tc.method, id, tc.contentType, tc.body, tc.auth); rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
		})
	}
	if rec := serve(http.MethodPost, -1, "application/json", confirmed, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid ID returned %d, want 400", rec.Code)
	}
	if calls != 0 {
		t.Fatal("a request bypassed the method, auth, or confirmation gate")
	}
	for _, tc := range []struct {
		result string
		err    error
		status int
	}{
		{"confirmed", nil, 200},
		{"submitted", nil, 200},
		{"", proxy.ErrTrainingOptOutEgress, 409},
		{"", context.DeadlineExceeded, 504},
		{"confirmed", errors.New("synthetic upstream secret"), 502},
		{"unknown", nil, 502},
	} {
		result, submitErr = tc.result, tc.err
		before := calls
		rec := serve(http.MethodPost, id, "application/json", " { \"confirmed\" : true } ", true)
		var reply map[string]string
		if rec.Code != tc.status || calls != before+1 || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || len(reply) != 1 {
			t.Fatalf("status=%d body=%s calls=%d; want %d and one call", rec.Code, rec.Body.String(), calls-before, tc.status)
		}
		if tc.status == http.StatusOK && reply["status"] != tc.result ||
			tc.status != http.StatusOK && (reply["error"] == "" || strings.Contains(reply["error"], "synthetic")) {
			t.Fatalf("unexpected response: %s", rec.Body.String())
		}
	}
}

func TestTrainingOptOutReceiptFollowsCurrentAccount(t *testing.T) {
	h, id, serve := trainingOptOutAdminFixture(t, nil)
	ctx := t.Context()
	row, err := h.db.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	h.RegisterRoutes(router)
	readReceipt := func(want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/admin/accounts/%d", id), nil)
		req.Header.Set("X-Admin-Key", "admin-secret")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var response accountResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil {
			t.Fatalf("detail response: %d %s", rec.Code, rec.Body.String())
		}
		got := response.TrainingOptOutReceipt
		if want == "" && got != nil || want != "" && (got == nil || got.Status != want || got.ObservedAtMS <= 0) {
			t.Fatalf("receipt = %+v, want %q", got, want)
		}
	}
	readReceipt("")
	for _, step := range []struct {
		upstream, saved string
		httpStatus      int
	}{
		{"submitted", "submitted", 200},
		{"confirmed", "confirmed", 200},
		{"submitted", "confirmed", 200},
		{"malformed", "confirmed", 502},
	} {
		h.trainingOptOutSubmit = func(context.Context, *auth.Store, *auth.Account, string, string) (string, error) {
			return step.upstream, nil
		}
		if rec := serve(http.MethodPost, id, "application/json", `{"confirmed":true}`, true); rec.Code != step.httpStatus {
			t.Fatalf("post response: %d %s", rec.Code, rec.Body.String())
		}
		readReceipt(step.saved)
	}
	if _, applied, err := h.db.UpdateAccountCredentialsCAS(ctx, id, row.CredentialGeneration, map[string]any{"account_id": "replacement"}); err != nil || !applied {
		t.Fatalf("replace credentials: applied=%v err=%v", applied, err)
	}
	if saved, err := h.db.SaveTrainingOptOutReceipt(ctx, id, row.CredentialGeneration, database.TrainingOptOutReceipt{Status: "confirmed", ObservedAtMS: 1}); err != nil || saved {
		t.Fatalf("stale write: saved=%v err=%v", saved, err)
	}
	readReceipt("")
}

func TestTrainingOptOutAccountScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		creds  map[string]any
		alter  func(*Handler, int64) error
		status int
	}{
		{name: "relay", creds: map[string]any{"upstream_type": auth.UpstreamOpenAIResponses}, status: 409},
		{name: "api key", creds: map[string]any{"api_key": "synthetic-api-key"}, status: 409},
		{name: "custom base", creds: map[string]any{"base_url": "https://relay.example"}, status: 409},
		{name: "claude", creds: map[string]any{"upstream_type": auth.UpstreamClaude}, status: 409},
		{name: "grok", creds: map[string]any{"upstream_type": auth.UpstreamGrok}, status: 409},
		{name: "other provider", creds: map[string]any{"upstream_type": "other"}, status: 409},
		{name: "agent identity", creds: map[string]any{"auth_mode": auth.CodexAuthModeAgentIdentity}, status: 409},
		{name: "expired bearer", creds: map[string]any{"expires_at": "2000-01-01T00:00:00Z"}, status: 409},
		{name: "missing workspace", creds: map[string]any{"account_id": ""}, status: 409},
		{name: "disabled in database", alter: func(h *Handler, id int64) error {
			return h.db.SetAccountEnabled(context.Background(), id, false)
		}, status: 409},
		{name: "locked in database", alter: func(h *Handler, id int64) error {
			return h.db.SetAccountLocked(context.Background(), id, true)
		}, status: 409},
		{name: "stale runtime proxy binding", alter: func(h *Handler, id int64) error {
			return h.db.UpdateAccountProxyURL(context.Background(), id, "http://new-proxy.example:8080")
		}, status: 409},
		{name: "removed from runtime", alter: func(h *Handler, id int64) error {
			h.store.RemoveAccount(id)
			return nil
		}, status: 404},
		{name: "deleted in database with stale runtime", alter: func(h *Handler, id int64) error {
			return h.db.SoftDeleteAccount(context.Background(), id)
		}, status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id, serve := trainingOptOutAdminFixture(t, tc.creds)
			h.trainingOptOutSubmit = func(context.Context, *auth.Store, *auth.Account, string, string) (string, error) {
				t.Fatal("ineligible account reached upstream submission")
				return "", nil
			}
			if tc.alter != nil {
				if err := tc.alter(h, id); err != nil {
					t.Fatal(err)
				}
			}
			rec := serve(http.MethodPost, id, "application/json", `{"confirmed":true}`, true)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"error":`) {
				t.Fatalf("status=%d body=%s; want %d and an error", rec.Code, rec.Body.String(), tc.status)
			}
		})
	}
}

func trainingOptOutAdminFixture(t *testing.T, overrides map[string]any) (*Handler, int64, func(string, int64, string, string, bool) *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h, db := newSelfServiceHandler(t, false)
	credentials := map[string]any{
		"access_token":   "synthetic-bearer",
		"account_id":     "original-workspace",
		"custom_headers": map[string]string{"ChatGPT-Account-ID": "overridden-workspace"},
	}
	for key, value := range overrides {
		credentials[key] = value
	}
	ctx := context.Background()
	id, err := db.InsertAccountWithCredentials(ctx, "synthetic-account", credentials, "http://account-proxy.example:8080")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	h.RegisterRoutes(router)
	serve := func(method string, id int64, contentType, body string, authenticate bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/admin/accounts/"+strconv.FormatInt(id, 10)+"/training-opt-out", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		if authenticate {
			req.Header.Set("X-Admin-Key", "admin-secret")
		}
		router.ServeHTTP(rec, req)
		return rec
	}
	return h, id, serve
}

func newImportTrainingOptOutFixture(t *testing.T) *Handler {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h, _ := newTestAdminHandlerFixture(t)
	h.adminSecretEnv = "privacy-import-fixture"
	h.store.SetUsageProbeConcurrency(1)
	h.store.SetImportUsageProbeEnabled(false)
	h.probeUsage = func(context.Context, *auth.Account) error {
		t.Error("the privacy setting must not enable quota probes")
		return nil
	}
	no := false
	if err := h.db.SaveInviteGuideConfig(t.Context(), database.InviteGuideConfig{Enabled: &no}); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestImportTrainingOptOutMixedFilesAndDuplicates(t *testing.T) {
	h := newImportTrainingOptOutFixture(t)
	ctx := t.Context()
	group, err := h.db.CreateAccountGroup(ctx, "privacy-fixture", "", "", 0, 0, sql.NullInt64{})
	if err != nil {
		t.Fatal(err)
	}
	old, err := h.db.InsertAccountWithCredentials(ctx, "older", map[string]any{
		"access_token": "old-at", "workspace_id": "older-workspace", "account_id": "older-workspace", "email": "older@example.invalid",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.LoadAccountByID(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	const egress = "http://import-proxy.example:8080"
	calls := make(chan int64, 10)
	h.trainingOptOutSubmit = func(ctx context.Context, store *auth.Store, account *auth.Account, token, workspace string) (string, error) {
		calls <- account.ID()
		if token != "new-at" || workspace != "native-workspace" || account.ID() == old {
			t.Error("privacy request was not bound to the newly created native workspace")
		}
		if route, usable := store.ResolveUsableForwardProxyForAccount(account); !usable || route != egress {
			t.Error("incorrect or unavailable imported proxy")
		}
		if groups, err := h.db.GetAccountGroupIDs(ctx, account.ID()); err != nil || len(groups) != 1 || groups[0] != group {
			t.Errorf("submission ran before group binding: %v, %v", groups, err)
		}
		return "confirmed", nil
	}
	router := testFolderImportRouter(h)
	importFiles := func(files ...string) importEvent {
		return testFolderImportResult(t, testFolderImportRequest(t, router, h.adminSecretEnv, "", "", 0, files, map[string]string{
			"format": "json", "group_ids": fmt.Sprint(group), "proxy_url": egress,
		}))
	}
	const native = `{"access_token":"new-at","workspace_id":"native-workspace","account_id":"native-workspace","email":"new@example.invalid","custom_headers":{"ChatGPT-Account-ID":"route-override"}}`
	const duplicate = `{"access_token":"old-at","workspace_id":"older-workspace","account_id":"older-workspace","email":"older@example.invalid"}`
	const external = `{"type":"oauth","platform":"anthropic","access_token":"other-at","workspace_id":"other-workspace","account_id":"other-workspace","email":"other@example.invalid"}`
	const personalToken = `{"access_token":"at-personal-fixture","workspace_id":"pat-workspace","account_id":"pat-workspace","email":"pat@example.invalid","plan_type":"plus"}`
	result := importFiles(native, duplicate, external, native, personalToken)
	// Identical rows within the upload collapse before the existing-account duplicate counter.
	if result.Success != 3 || result.Duplicate != 1 || result.Updated != 0 || result.Failed != 0 {
		t.Fatalf("unexpected mixed import counts: %+v", result)
	}
	drainImportProbeQueue(t, h)
	if len(calls) != 1 {
		t.Fatalf("want a single automatic opt-out, got %d", len(calls))
	}
	id := <-calls
	row, err := h.db.GetAccountByID(ctx, id)
	if err != nil || !row.Enabled || row.Status != "active" {
		t.Fatalf("opt-out changed the imported account's scheduling status: %v", err)
	}
	rotated := strings.Replace(duplicate, "old-at", "rotated-at", 1)
	if result := importFiles(rotated); result.Updated != 1 || result.Success != 0 {
		t.Fatalf("expected an update, not an insertion: %+v", result)
	}
	drainImportProbeQueue(t, h)
	if len(calls) != 0 {
		t.Fatal("an existing account update triggered automatic opt-out")
	}
}

func TestImportTrainingOptOutDisabledWhileQueued(t *testing.T) {
	h := newImportTrainingOptOutFixture(t)
	ctx := t.Context()
	calls := make(chan int64, 4)
	h.trainingOptOutSubmit = func(_ context.Context, _ *auth.Store, account *auth.Account, _, _ string) (string, error) {
		calls <- account.ID()
		return "submitted", nil
	}
	importAccount := func(suffix string) {
		payload := map[string]any{"access_token": "fixture-oauth-" + suffix, "account_id": "workspace-" + suffix, "workspace_id": "workspace-" + suffix, "email": suffix + "@example.invalid"}
		if result := testFolderImportResult(t, runWorkspaceFileImport(t, h, ctx, "json", payload)); result.Success != 1 {
			t.Fatalf("expected one new account: %+v", result)
		}
	}
	importAccount("switch-default-off")
	drainImportProbeQueue(t, h)
	if err := h.db.SaveImportTrainingOptOutEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	h.runImportProbeTask(func(context.Context) { close(started); <-release })
	waitImportProbeSignal(t, started)
	importAccount("switch-queued")
	h.importProbeQueueMu.Lock()
	queued := len(h.importProbeQueue)
	h.importProbeQueueMu.Unlock()
	if queued != 1 {
		t.Fatalf("wanted one queued privacy task, got %d", queued)
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	close(release)
	drainImportProbeQueue(t, h)
	if len(calls) != 0 {
		t.Fatal("default-off or disabled queued work submitted a privacy change")
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	importAccount("switch-new-on")
	drainImportProbeQueue(t, h)
	if len(calls) != 1 {
		t.Fatalf("enabling must submit for the new account only, got %d calls", len(calls))
	}
}

func TestImportTrainingOptOutAfterManualRTRefresh(t *testing.T) {
	h := newImportTrainingOptOutFixture(t)
	ctx := t.Context()
	group, err := h.db.CreateAccountGroup(ctx, "refresh-privacy-fixture", "", "", 0, 0, sql.NullInt64{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	const egress = "http://rt-proxy.example:8080"
	var refreshed []int64 // The fixture uses one worker; the queue fence synchronizes reads.
	h.refreshAccount = func(ctx context.Context, id int64) error {
		refreshed = append(refreshed, id)
		account := h.store.FindByID(id)
		if route, usable := h.store.ResolveUsableForwardProxyForAccount(account); !usable || route != egress {
			t.Error("RT refreshed with the wrong account proxy")
		}
		if groups, err := h.db.GetAccountGroupIDs(ctx, id); err != nil || len(groups) != 1 || groups[0] != group {
			t.Errorf("RT refreshed before group binding: %v, %v", groups, err)
		}
		row, err := h.db.GetAccountByID(ctx, id)
		if err != nil || row.GetCredential("refresh_token") == "rt-no-at" {
			return err // No AT is a real skipped result, not a second refresh or fake confirmation.
		}
		if err := h.db.UpdateCredentials(ctx, id, map[string]any{"access_token": "refreshed-at", "account_id": "refreshed-workspace", "workspace_id": "refreshed-workspace"}); err != nil {
			return err
		}
		row, err = h.db.GetAccountByID(ctx, id)
		if err != nil {
			return err
		}
		account.Mu().Lock()
		account.AccessToken = "refreshed-at"
		account.AccountID = "refreshed-workspace"
		account.CredentialGeneration = row.CredentialGeneration
		account.Mu().Unlock()
		return nil
	}
	calls := make(chan int64, 4)
	h.trainingOptOutSubmit = func(_ context.Context, _ *auth.Store, account *auth.Account, token, workspace string) (string, error) {
		calls <- account.ID()
		if token != "refreshed-at" || workspace != "refreshed-workspace" {
			t.Error("privacy request did not use the identity returned by the import refresh")
		}
		return "submitted", nil
	}
	router := testFolderImportRouter(h)
	postRT := func(body string) importEvent {
		req := httptest.NewRequest(http.MethodPost, "/api/admin/accounts?stream=true", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Admin-Key", h.adminSecretEnv)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return testFolderImportResult(t, w)
	}
	result := postRT(fmt.Sprintf(`{"refresh_token":"rt-can-refresh\nrt-no-at","proxy_url":%q,"group_ids":[%d]}`, egress, group))
	if result.Success != 2 || len(result.CreatedIDs) != 2 {
		t.Fatalf("expected two new accounts: %+v", result)
	}
	if result := postRT(`{"refresh_token":"rt-skip","skip_refresh":true}`); result.Success != 1 {
		t.Fatalf("expected a saved account with refresh skipped: %+v", result)
	}
	drainImportProbeQueue(t, h)
	if len(refreshed) != 2 || len(calls) != 1 || <-calls != result.CreatedIDs[0] {
		t.Fatalf("expected two ordinary import refreshes and one opt-out; refreshes %v", refreshed)
	}
}

func TestImportTrainingOptOutGatewayDelivery(t *testing.T) {
	h := newImportTrainingOptOutFixture(t)
	if err := h.db.SaveImportTrainingOptOutEnabled(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	calls := make(chan int64, 2)
	h.trainingOptOutSubmit = func(_ context.Context, _ *auth.Store, a *auth.Account, _, _ string) (string, error) {
		calls <- a.ID()
		return "submitted", nil
	}
	raw := json.RawMessage(`{"platform":"openai","type":"oauth","workspace_name":"Fixture","credentials":{"email":"gateway@example.invalid","access_token":"gateway-fixture-at","refresh_token":"gateway-fixture-rt","chatgpt_user_id":"user-fixture","chatgpt_account_id":"workspace-fixture"}}`)
	target := oauthGatewayTarget{h}
	created, err := target.Import(t.Context(), raw, nil, "", false)
	if err != nil || created.Success != 1 || len(created.CreatedIDs) != 1 {
		t.Fatalf("gateway import: %+v %v", created, err)
	}
	if replay, err := target.Import(t.Context(), raw, nil, "", false); err == nil || replay.Failed != 1 {
		t.Fatalf("unexpected gateway replay: %+v %v", replay, err)
	}
	drainImportProbeQueue(t, h)
	if len(calls) != 1 || <-calls != created.CreatedIDs[0] {
		t.Fatal("gateway privacy submission did not match the only new account")
	}
}
