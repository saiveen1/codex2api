package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/internal/oauthgateway/upstream"
)

func TestImportRecoveryPersonalFreeWithoutWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name, plan, legacyID   string
		wantEnabled, wantProbe int
	}{
		{"free", "free", "user-legacy", 1, 0},
		{"free-organization-id", "free", "org-not-a-workspace", 1, 0},
		{"unknown", "", "user-legacy", 0, 1},
		{"unknown-organization-id", "", "org-not-a-workspace", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, store, _ := notesImportFixture(t)
			calls := 0
			ctx := auth.WithCodexWorkspaceTransport(t.Context(), importWorkspaceTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("synthetic network failure")
			}))
			payload := map[string]any{"accounts": []any{map[string]any{
				"platform": "openai", "type": "oauth", "name": "legacy", "notes": "synthetic-password+" + notesTestSecret,
				"credentials": map[string]any{
					"chatgpt_account_id": tc.legacyID, "plan_type": tc.plan, "refresh_token": "legacy-rt",
					"access_token": importWorkspaceToken(t, "free-recovery", time.Now().Add(time.Hour)),
				},
			}}}
			w := runWorkspaceFileImport(t, h, ctx, "json", payload, true)
			if w.Code != http.StatusOK || calls != tc.wantProbe {
				t.Fatalf("import HTTP %d, metadata calls %d (want %d)", w.Code, calls, tc.wantProbe)
			}
			state, err := store.View()
			if err != nil || len(state.Recoveries) != tc.wantEnabled {
				t.Fatalf("wrong number of enrolled accounts: %d, err=%v", len(state.Recoveries), err)
			}
			if tc.wantEnabled == 1 {
				r := state.Recoveries[0]
				if !r.Snapshot.PersonalFree || r.Snapshot.Identity.ChatGPTAccountID != "" || r.Material.ExpectedIdentity != nil {
					t.Fatal("Free enrollment was not bound to the original user without a workspace")
				}
			}
		})
	}
}

func TestOAuthGatewayRecoveryPersonalFreeWritesSameLogin(t *testing.T) {
	h, _, _ := newOAuthGatewayAdminFixture(t)
	h.store.SetImportUsageProbeEnabled(false)
	ctx := t.Context()
	target := oauthGatewayTarget{h}
	for _, workspace := range []string{"", "workspace-new"} {
		t.Run("returned-"+workspace, func(t *testing.T) {
			id, err := h.db.InsertOAuthGatewayAccount(ctx, "free", map[string]any{
				"email": "free@example.invalid", "user_id": "user-free", "workspace_id": "workspace-old", "account_id": "workspace-old",
				"workspace_name": "old name", "refresh_token": "old-rt-" + workspace, "access_token": "old-at", "plan_type": "free",
			}, "", nil, false)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := target.RecoverySnapshot(ctx, id)
			if err != nil || !snap.PersonalFree {
				t.Fatal("Free snapshot missing", err)
			}
			result := func(user, claimUser, plan string) json.RawMessage {
				at := "opaque"
				if claimUser != "" {
					at = makeAdminTestJWT(t, map[string]any{
						"exp":                            time.Now().Add(time.Hour).Unix(),
						"https://api.openai.com/profile": map[string]string{"email": "free@example.invalid"},
						"https://api.openai.com/auth":    map[string]string{"chatgpt_user_id": claimUser, "chatgpt_account_id": workspace, "chatgpt_plan_type": plan},
					})
				}
				raw, _ := json.Marshal(map[string]any{"platform": "openai", "type": "oauth", "credentials": map[string]string{
					"email": "free@example.invalid", "chatgpt_user_id": user, "chatgpt_account_id": workspace,
					"plan_type": plan, "refresh_token": "new-rt-" + workspace, "access_token": at,
				}})
				return raw
			}
			for _, raw := range []json.RawMessage{
				result("user-other", "user-other", "free"), result("user-free", "user-other", "free"),
				result("user-free", "", "free"), result("user-free", "user-free", "team"), result("user-free", "user-free", ""),
			} {
				if got, err := target.Recover(ctx, snap, raw, "rejected", false); err == nil || got.Failed != 1 {
					t.Fatal("different or unproven login or non-Free result written back")
				}
			}
			raw := result("user-free", "user-free", "free")
			if got, err := target.Recover(ctx, snap, raw, "accepted", false); err != nil || got.Updated != 1 {
				t.Fatalf("Free writeback failed: %+v %v", got, err)
			}
			row, err := h.db.GetAccountByID(ctx, id)
			if err != nil || row.GetCredential("workspace_id") != workspace || row.GetCredential("account_id") != workspace ||
				row.GetCredential("workspace_name") != "" || row.CredentialFamilyID != snap.Family || row.CredentialGeneration != snap.Generation+1 {
				t.Fatal("writeback did not preserve the original account and publish the new identity", err)
			}
			_, err = target.Recover(ctx, snap, raw, "stale", false)
			var reason *upstream.Error
			if !errors.As(err, &reason) || reason.Code != "recovery_credentials_changed" {
				t.Fatalf("stale writeback did not hit the credential fence: %v", err)
			}
		})
	}
}
