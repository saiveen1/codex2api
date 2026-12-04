package admin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/oauthgateway/service"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

const notesTestSecret = "JBSWY3DPEHPK3PXP"

func TestParseImportRecoveryNotesCharacters(t *testing.T) {
	for _, password := range []string{"plain", "a+b++", " quote\"\\中文🔑 ", "＋is-password-not-separator"} {
		raw, _ := json.Marshal(password + "+  " + strings.ToLower(notesTestSecret) + "  ")
		material := parseImportRecoveryNotes(raw)
		if material == nil || material.password != password || material.totp != notesTestSecret {
			t.Fatal("notes parsing changed password or TOTP")
		}
	}
	for _, value := range []any{nil, 123, map[string]string{"password": "synthetic"}, "ordinary note", "+" + notesTestSecret, "pass＋" + notesTestSecret, "pass+123456", "pass+JBSWY3DPEHPK3PX0", "pass+JBSWY3DPEHPK3PXı", "pass+JBSW Y3DPEHPK3PXP", "pass+JBSW\nY3DPEHPK3PXP", "pass+" + notesTestSecret + "+trailing", "pass\nword+" + notesTestSecret, strings.Repeat("a", 1025) + "+" + notesTestSecret} {
		raw, _ := json.Marshal(value)
		if parseImportRecoveryNotes(raw) != nil {
			t.Fatal("ambiguous/non-material note accepted")
		}
	}
}

func notesImportJSON(t *testing.T, notes any) string {
	t.Helper()
	claims, _ := json.Marshal(map[string]any{"email": "notes@example.invalid", "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "workspace-notes", "chatgpt_user_id": "user-notes"}})
	jwt := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(claims) + ".synthetic"
	data, err := json.Marshal(map[string]any{"type": "sub2api-data", "version": 1, "proxies": []any{}, "accounts": []any{map[string]any{
		"name": "notes-fixture", "notes": notes, "platform": "openai", "type": "oauth", "extra": map[string]any{},
		"credentials": map[string]any{"refresh_token": "fixture-notes-rt", "access_token": "fixture-notes-at", "id_token": jwt, "chatgpt_account_id": "workspace-notes", "chatgpt_user_id": "user-notes", "expires_at": "2099-01-01T00:00:00Z"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParseImportRecoveryNotesWholeAndStreaming(t *testing.T) {
	data := notesImportJSON(t, "p+a+s+s+"+notesTestSecret)
	for _, stream := range []bool{false, true} {
		var tokens []importToken
		var err error
		if stream {
			tokens, err = parseImportJSONTokensStream(strings.NewReader(data))
		} else {
			tokens, err = parseImportJSONTokens([]byte(data))
		}
		if err != nil || len(tokens) != 1 || tokens[0].recoveryMaterial == nil || tokens[0].recoveryMaterial.password != "p+a+s+s" {
			t.Fatal("Sub2API notes did not survive parser", err)
		}
		seed := importTokenSeed(tokens[0], nil)
		if seed.email != "notes@example.invalid" || seed.userID != "user-notes" {
			t.Fatal("export token identity was not retained")
		}
	}
}

func notesImportFixture(t *testing.T) (*Handler, *gin.Engine, *oauthGatewayMemoryStore, *atomic.Int32) {
	t.Helper()
	h, router, store := newOAuthGatewayAdminFixture(t)
	h.store.SetLazyMode(true)
	h.store.SetImportUsageProbeEnabled(false)
	h.queryImportRecoveryUsage = func(ctx context.Context, acc *auth.Account, _ string) (*proxy.WhamUsage, *http.Response, error) {
		row, err := h.db.GetAccountByID(ctx, acc.ID())
		if err != nil {
			return nil, nil, err
		}
		return &proxy.WhamUsage{PlanType: "team", Email: acc.Email, UserID: row.GetCredential("user_id"), AccountID: acc.EffectiveAccountID()}, nil, nil
	}
	no := false
	if err := h.db.SaveInviteGuideConfig(t.Context(), database.InviteGuideConfig{Enabled: &no}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.SaveImportTrainingOptOutEnabled(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	calls := &atomic.Int32{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/oauth/capabilities" {
			t.Error("import enrollment attempted login")
			http.Error(w, "unexpected", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"protocol":{"name":"codex-account-gateway.oauth","version":1,"revision":3},"oauth_methods":["password_totp"],"features":{"expected_identity_guard":true,"result_item_mapping":true,"request_id_lookup":true},"recovery":{"return_result_policy":"return_result"},"countries":["auto"],"environments":["auto"],"proxy_modes":["system"],"workspace_policies":["team_preferred"],"max_batch_size":100,"max_upload_bytes":1048576}}`))
	}))
	t.Cleanup(remote.Close)
	if err := store.Update(func(s *service.State) error {
		s.Settings = service.Settings{OAuthURL: remote.URL, OAuthToken: "synthetic"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app, err := service.New(store, oauthGatewayTarget{h}, true)
	if err != nil {
		t.Fatal(err)
	}
	h.oauthGateway.app = app
	return h, router, store, calls
}

func importNotesResponse(t *testing.T, router *gin.Engine, data, format, flag string) (*importRecoverySummary, string) {
	t.Helper()
	opts := map[string]string{"format": format}
	if flag != "" {
		opts["enable_auto_recovery"] = flag
	}
	w := testFolderImportRequest(t, router, "synthetic-admin", "", "", 0, []string{data}, opts)
	if w.Code != http.StatusOK {
		t.Fatalf("import HTTP %d", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "data: ") {
		return lastImportEvent(t, body).AutoRecovery, body
	}
	var response struct {
		AutoRecovery *importRecoverySummary `json:"auto_recovery"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.AutoRecovery, body
}

func TestImportRecoveryNotesEnrollmentAndDuplicate(t *testing.T) {
	h, router, store, _ := notesImportFixture(t)
	password := " p+a+\"\\中文 "
	data := notesImportJSON(t, password+"+"+notesTestSecret)
	summary, response := importNotesResponse(t, router, data, "json", "true")
	if summary == nil || summary.Recognized != 1 || summary.Enabled != 1 || summary.Failed != 0 || summary.Skipped != 0 {
		t.Fatalf("enrollment counts: %+v", summary)
	}
	state, _ := store.View()
	if len(state.Recoveries) != 1 || state.Recoveries[0].Material.Password != password || state.Recoveries[0].State != "ready" {
		t.Fatal("import material not retained")
	}
	id := state.Recoveries[0].Snapshot.AccountID
	row, err := h.db.GetAccountByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	live := h.store.FindByID(id).GetAccountLiveUsageSnapshot()
	if live.CredentialFamilyID != row.CredentialFamilyID || live.CredentialGeneration != row.CredentialGeneration {
		t.Fatal("import published an incomplete recovery fence")
	}
	raw, _ := json.Marshal(row.Credentials)
	if row.Note != "" || bytes.Contains(raw, []byte(notesTestSecret)) || strings.Contains(response, notesTestSecret) || strings.Contains(response, "p+a+") {
		t.Fatal("notes material leaked outside encrypted recovery store")
	}
	summary, _ = importNotesResponse(t, router, notesImportJSON(t, "do-not-overwrite+"+notesTestSecret), "json", "true")
	if summary == nil || summary.AlreadyEnabled != 1 || summary.Enabled != 0 {
		t.Fatalf("duplicate enrollment: %+v", summary)
	}
	state, _ = store.View()
	if len(state.Recoveries) != 1 || state.Recoveries[0].Material.Password != password || state.Recoveries[0].Snapshot.AccountID != id {
		t.Fatal("duplicate replaced existing material/account")
	}
}

func TestImportRecoveryNotesOffUnsupportedAndUnavailable(t *testing.T) {
	for _, scenario := range []string{"off", "absent", "ordinary-note", "at-only", "gateway-unavailable", "missing-user"} {
		t.Run(scenario, func(t *testing.T) {
			h, router, store, calls := notesImportFixture(t)
			data := notesImportJSON(t, "synthetic-password+"+notesTestSecret)
			format, flag := "json", "true"
			switch scenario {
			case "off":
				flag = "false"
			case "absent":
				flag = ""
			case "ordinary-note":
				data = notesImportJSON(t, "not login material")
			case "at-only":
				format = "json_at"
			case "gateway-unavailable":
				h.oauthGateway = nil
			case "missing-user":
				var payload map[string]any
				_ = json.Unmarshal([]byte(data), &payload)
				credentials := payload["accounts"].([]any)[0].(map[string]any)["credentials"].(map[string]any)
				delete(credentials, "chatgpt_user_id")
				delete(credentials, "id_token")
				credentials["email"] = "notes@example.invalid"
				credentials["workspace_id"] = "workspace-notes"
				raw, _ := json.Marshal(payload)
				data = string(raw)
			}
			summary, _ := importNotesResponse(t, router, data, format, flag)
			state, _ := store.View()
			if len(state.Recoveries) != 0 || calls.Load() != 0 {
				t.Fatal("unsupported/off import saved material or contacted gateway")
			}
			rows, err := h.db.ListActive(t.Context())
			if err != nil || len(rows) != 1 {
				t.Fatal("ordinary import was blocked", err)
			}
			if scenario == "off" || scenario == "absent" {
				if summary != nil {
					t.Fatal("off option exposed enabled summary")
				}
				return
			}
			if summary == nil || summary.Enabled != 0 {
				t.Fatal("false enrollment success")
			}
			if scenario == "gateway-unavailable" && summary.Failed != 1 {
				t.Fatal("missing gateway was not reported")
			}
			if scenario == "at-only" && summary.Skipped != 1 {
				t.Fatal("AT-only account not skipped")
			}
			if scenario == "missing-user" && summary.Unverified != 1 {
				t.Fatal("missing identity not reported as unverified")
			}
		})
	}
}

func TestImportRecoveryNotesDuplicateUnauthorizedQueuesOAuth(t *testing.T) {
	h, router, store, _ := notesImportFixture(t)
	data := notesImportJSON(t, "synthetic-password+"+notesTestSecret)
	_, _ = importNotesResponse(t, router, data, "json", "false")
	rows, err := h.db.ListActive(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	id := rows[0].ID
	h.store.MarkCooldownWithErrorExactDuration(h.store.FindByID(id), time.Hour, "unauthorized", "token_expired")
	summary, _ := importNotesResponse(t, router, data, "json", "true")
	state, _ := store.View()
	if summary == nil || summary.Enabled != 1 || summary.Queued != 1 || len(state.Recoveries) != 1 || state.Recoveries[0].State != "pending" || state.Recoveries[0].Snapshot.AccountID != id {
		t.Fatalf("existing invalid account not queued: %+v", summary)
	}
}

func TestImportRecoveryNotesConflictsDoNotBlockImport(t *testing.T) {
	h, router, store, _ := notesImportFixture(t)
	var payload map[string]any
	_ = json.Unmarshal([]byte(notesImportJSON(t, "first+"+notesTestSecret)), &payload)
	first := payload["accounts"].([]any)[0].(map[string]any)
	second := map[string]any{}
	for k, v := range first {
		second[k] = v
	}
	second["notes"] = "different+" + notesTestSecret
	payload["accounts"] = []any{first, second}
	raw, _ := json.Marshal(payload)
	summary, _ := importNotesResponse(t, router, string(raw), "json", "true")
	state, _ := store.View()
	rows, err := h.db.ListActive(t.Context())
	if err != nil || len(rows) != 1 || len(state.Recoveries) != 0 || summary == nil || summary.Recognized != 2 || summary.Skipped != 2 {
		t.Fatalf("conflicting notes guessed or blocked tokens: %+v %v", summary, err)
	}
}

func TestImportRecoveryNotesSiblingRoutesDoNotRejectOtherAccounts(t *testing.T) {
	h, _, store, _ := notesImportFixture(t)
	collector := h.newImportRecoveryCollector(true, nil)
	for i, entry := range []struct{ email, workspace string }{{"same@example.invalid", "workspace-first"}, {"same@example.invalid", "workspace-second"}, {"unique@example.invalid", "workspace-third"}} {
		token := importToken{refreshToken: "fixture-rt-" + entry.workspace, accessToken: "fixture-at-" + entry.workspace, email: entry.email, workspaceID: entry.workspace, chatgptUserID: "user-fixture", recoveryMaterial: &importRecoveryMaterial{password: "synthetic", totp: notesTestSecret}}
		id, err := h.db.InsertAccountWithCredentials(t.Context(), "fixture", map[string]any{"email": entry.email, "workspace_id": entry.workspace, "user_id": "user-fixture", "refresh_token": token.refreshToken, "access_token": "fixture-at-" + entry.workspace}, "")
		if err != nil {
			t.Fatal(err)
		}
		collector.add(id, token)
		collector.recognized = i + 1
	}
	summary := h.finishImportedRecovery(collector)
	state, _ := store.View()
	if summary.Enabled != 1 || summary.Skipped != 2 || summary.Failed != 0 || len(state.Recoveries) != 1 || state.Recoveries[0].Snapshot.Identifier != "unique@example.invalid" {
		t.Fatalf("sibling routes rejected unrelated enrollment: %+v", summary)
	}
}

func TestImportRecoveryNotesDifferentUsersNeverBorrowMaterial(t *testing.T) {
	h, _, store, _ := notesImportFixture(t)
	first := importToken{refreshToken: "fixture-rt-users", accessToken: "fixture-at-users", email: "users@example.invalid", workspaceID: "workspace-users", chatgptUserID: "user-first"}
	second := first
	second.chatgptUserID = "user-second"
	second.recoveryMaterial = &importRecoveryMaterial{password: "second-user-password", totp: notesTestSecret}
	w := runImportAccountsCommon(t, h, []importToken{first, second}, importSettings{autoRecovery: true})
	if w.Code != 200 {
		t.Fatal("ordinary token import failed")
	}
	summary := lastImportEvent(t, w.Body.String()).AutoRecovery
	state, _ := store.View()
	if summary == nil || summary.Enabled != 0 || len(state.Recoveries) != 0 {
		t.Fatal("borrowed material across different users")
	}
}

func TestImportRecoveryNotesStopDuringImportWins(t *testing.T) {
	h, router, store, _ := notesImportFixture(t)
	data := notesImportJSON(t, "synthetic-password+"+notesTestSecret)
	_, _ = importNotesResponse(t, router, data, "json", "true")
	state, _ := store.View()
	id := state.Recoveries[0].Snapshot.AccountID
	tokens, err := parseImportJSONTokens([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	collector := h.newImportRecoveryCollector(true, tokens)
	collector.add(id, tokens[0])
	if err := h.oauthGateway.app.DisableRecovery(id); err != nil {
		t.Fatal(err)
	}
	summary := h.finishImportedRecovery(collector)
	state, _ = store.View()
	if summary.Enabled != 0 || summary.Skipped != 1 || state.Recoveries[0].Enabled {
		t.Fatal("older import re-enabled a stopped record")
	}
}

func TestImportRecoveryNotesFolderLaterMaterialCountedOnce(t *testing.T) {
	_, router, store, _ := notesImportFixture(t)
	first := notesImportJSON(t, nil)
	second := notesImportJSON(t, "later-material+"+notesTestSecret)
	opts := map[string]string{"format": "json", "enable_auto_recovery": "true"}
	w := testFolderImportRequest(t, router, "synthetic-admin", "stage", "", 0, []string{first}, opts)
	if w.Code != 204 {
		t.Fatal("first stage", w.Code)
	}
	session := w.Header().Get(accountImportSessionHeader)
	w = testFolderImportRequest(t, router, "synthetic-admin", "stage-last", session, 1, []string{second}, opts)
	if w.Code != 204 {
		t.Fatal("second stage", w.Code)
	}
	for i := range 2 {
		w = testFolderImportRequest(t, router, "synthetic-admin", "prepare", session, i, nil, nil)
		if w.Code != 204 {
			t.Fatal("prepare", w.Code)
		}
	}
	for i := range 2 {
		w = testFolderImportRequest(t, router, "synthetic-admin", "commit", session, i, nil, nil)
		if w.Code != 200 {
			t.Fatal("commit", w.Code)
		}
		var summary *importRecoverySummary
		if strings.Contains(w.Body.String(), "data: ") {
			summary = lastImportEvent(t, w.Body.String()).AutoRecovery
		} else {
			var response struct {
				AutoRecovery *importRecoverySummary `json:"auto_recovery"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			summary = response.AutoRecovery
		}
		if summary == nil || summary.Recognized != i || summary.Enabled != i || summary.Skipped != 0 {
			t.Fatalf("wrong source attribution in batch %d: %+v", i, summary)
		}
	}
	state, _ := store.View()
	if len(state.Recoveries) != 1 || state.Recoveries[0].Material.Password != "later-material" {
		t.Fatal("later batch lost material")
	}
}

func TestImportRecoveryNotesFolderKeepsConsentAndPreflight(t *testing.T) {
	_, router, store, _ := notesImportFixture(t)
	data := notesImportJSON(t, "folder-password+"+notesTestSecret)
	w := testFolderImportRequest(t, router, "synthetic-admin", "stage-last", "", 0, []string{data}, map[string]string{"format": "json", "enable_auto_recovery": "true"})
	if w.Code != 204 {
		t.Fatalf("stage: %d", w.Code)
	}
	session := w.Header().Get(accountImportSessionHeader)
	state, _ := store.View()
	if len(state.Recoveries) != 0 {
		t.Fatal("staging enrolled material")
	}
	w = testFolderImportRequest(t, router, "synthetic-admin", "prepare", session, 0, nil, nil)
	if w.Code != 204 {
		t.Fatalf("prepare: %d", w.Code)
	}
	w = testFolderImportRequest(t, router, "synthetic-admin", "commit", session, 0, nil, nil)
	if w.Code != 200 {
		t.Fatalf("commit: %d", w.Code)
	}
	summary := lastImportEvent(t, w.Body.String()).AutoRecovery
	state, _ = store.View()
	if summary == nil || summary.Enabled != 1 || len(state.Recoveries) != 1 {
		t.Fatal("folder lost opt-in")
	}
}
