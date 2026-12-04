package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/internal/oauthgateway/service"
)

func TestRecoveryEnrollmentHealth(t *testing.T) {
	for _, tc := range []struct {
		status, cooldown, diagnostic string
		blocked, queued              bool
	}{
		{"active", "", "", false, false},
		{"active", "unauthorized", "Unauthorized", false, true},
		{"unauthorized", "", "", false, true},
		{"error", "", "refresh_token_invalidated", false, true},
		{"error", "", "token_revoked", false, true},
		{"error", "", "invalid_token", false, true},
		{"error", "", "session_invalidated", false, true},
		{"unauthorized", "unauthorized", "phone_verification_required", true, false},
		{"rate_limited", "rate_limited", "quota exceeded", false, false},
		{"error", "", "network timeout", false, false},
		{"unauthorized", "unauthorized", "account_deactivated", true, false},
		{"disabled", "unauthorized", "refresh_token_expired", true, false},
	} {
		blocked, queued := recoveryEnrollmentHealth(tc.status, tc.cooldown, tc.diagnostic)
		if blocked != tc.blocked || queued != tc.queued {
			t.Errorf("classification %s/%s: blocked=%t queued=%t", tc.status, tc.diagnostic, blocked, queued)
		}
	}
}

func TestOAuthGatewayEnrollmentAPI(t *testing.T) {
	h, router, store := newOAuthGatewayAdminFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/oauth/capabilities" {
			t.Error("enrollment attempted upstream authorization")
			http.Error(w, "unexpected", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"protocol":{"name":"codex-account-gateway.oauth","version":1,"revision":3},"oauth_methods":["password_totp"],"features":{"expected_identity_guard":true,"result_item_mapping":true,"request_id_lookup":true},"countries":["auto"],"environments":["auto"],"proxy_modes":["system"],"workspace_policies":["team_preferred"],"max_batch_size":100,"max_upload_bytes":1048576}}`))
	}))
	defer server.Close()
	if err := store.Update(func(s *service.State) error {
		s.Settings = service.Settings{OAuthURL: server.URL, OAuthToken: "synthetic"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app, err := service.New(store, oauthGatewayTarget{h}, true)
	if err != nil {
		t.Fatal(err)
	}
	h.oauthGateway.app = app
	id, err := h.db.InsertOAuthGatewayAccount(t.Context(), "original", map[string]any{"email": "one@example.invalid", "user_id": "user-original", "workspace_id": "workspace-original", "refresh_token": "original-rt", "access_token": "original-at"}, "http://original.invalid:80", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.store.LoadAccountByID(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	h.store.MarkCooldownWithErrorExactDuration(h.store.FindByID(id), time.Hour, "unauthorized", "token_expired")
	before, _ := h.db.GetAccountByID(t.Context(), id)
	response := oauthGatewayRequest(router, "POST", "recovery/matches", `{"identifiers":["one@example.invalid"]}`)
	var preview struct {
		Data map[string]struct {
			CredentialVersion string `json:"credential_version"`
			RecoveryEpoch     int64  `json:"recovery_epoch"`
		} `json:"data"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &preview); err != nil || response.Code != 200 {
		t.Fatal("matching failed", err, response.Code)
	}
	match := preview.Data["one@example.invalid"]
	input := service.EnrollmentInput{Accounts: []service.EnrollmentAccount{{AccountID: id, Identifier: "one@example.invalid", CredentialVersion: match.CredentialVersion, RecoveryEpoch: match.RecoveryEpoch, Password: "synthetic-password", TOTPSecret: "JBSWY3DPEHPK3PXP"}}}
	raw, _ := json.Marshal(input)
	response = oauthGatewayRequest(router, "POST", "recovery/enroll", string(raw))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"queued":1`) || strings.Contains(response.Body.String(), "synthetic-password") || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("enrollment response", response.Code, response.Body.String())
	}
	state, _ := store.View()
	if len(state.Recoveries) != 1 || state.Recoveries[0].State != "pending" || !app.RecoveryEnabled(id) {
		t.Fatal("invalid account not persisted for immediate OAuth")
	}
	after, _ := h.db.GetAccountByID(t.Context(), id)
	if after.ID != before.ID || after.GetCredential("access_token") != before.GetCredential("access_token") || after.CredentialGeneration != before.CredentialGeneration || after.ProxyURL != before.ProxyURL || after.Name != before.Name {
		t.Fatal("registration changed original account")
	}
	response = oauthGatewayRequest(router, "POST", "recovery/enroll", string(raw))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"already_enabled":1`) {
		t.Fatal("repeat enrollment not deduplicated")
	}
	response = oauthGatewayRequest(router, "POST", "recovery/enroll", `{"accounts":[],"group_ids":[1]}`)
	if response.Code != 400 {
		t.Fatal("enrollment accepted destination change")
	}
	request := httptest.NewRequest("POST", "/api/admin/oauth-gateway/recovery/enroll", strings.NewReader(string(raw)))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, request)
	if rec.Code != 401 {
		t.Fatal("unauthenticated enrollment accepted")
	}
}

func TestRecoveryEnrollmentCandidatesRejectAmbiguityAndDisabled(t *testing.T) {
	h, _, _ := newOAuthGatewayAdminFixture(t)
	insert := func(workspace string) int64 {
		id, err := h.db.InsertOAuthGatewayAccount(t.Context(), "original", map[string]any{"email": "one@example.invalid", "user_id": "user-original", "workspace_id": workspace, "refresh_token": "rt-" + workspace}, "", nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := insert("workspace-one")
	target := oauthGatewayTarget{h}
	if err := h.db.SetAccountEnabled(t.Context(), id, false); err != nil {
		t.Fatal(err)
	}
	candidates, err := target.RecoveryEnrollmentCandidates(t.Context(), []string{"one@example.invalid"})
	if err != nil || candidates["one@example.invalid"].Status == "matched" {
		t.Fatal("disabled candidate accepted", err)
	}
	if err := h.db.SetAccountEnabled(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	insert("workspace-two")
	candidates, err = target.RecoveryEnrollmentCandidates(t.Context(), []string{"one@example.invalid"})
	if err != nil || candidates["one@example.invalid"].Status != "ambiguous" {
		t.Fatal("multiple workspaces were guessed", err)
	}
}
