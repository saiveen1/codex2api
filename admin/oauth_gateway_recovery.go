package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/oauthgateway/service"
	"github.com/codex2api/internal/oauthgateway/upstream"
	"github.com/codex2api/internal/openaiidentity"
)

func (h *Handler) accountRecoveryStatuses(ids map[int64]struct{}) (map[int64]service.AccountRecoveryStatus, bool) {
	if runtime := h.oauthGateway; runtime != nil && !runtime.stopped.Load() {
		return runtime.app.AccountRecoveryStatuses(ids)
	}
	return nil, true
}

func currentAccountRecoveryStatus(status service.AccountRecoveryStatus, generation int64, family string) *service.AccountRecoveryStatus {
	if status.State == "" || status.Family != family || (status.State != "ready" && status.Generation != generation) {
		return nil
	}
	return &status
}

func (t oauthGatewayTarget) RecoverySnapshot(ctx context.Context, id int64) (service.RecoverySnapshot, error) {
	row, err := t.h.db.GetAccountByIDIncludingDeleted(ctx, id)
	if err != nil {
		return service.RecoverySnapshot{}, service.LocalImportError("recovery_account_unavailable")
	}
	return database.OAuthRecoverySnapshot(row)
}

func (t oauthGatewayTarget) AccountDeactivated(snap service.RecoverySnapshot) {
	if t.h.store != nil {
		t.h.store.MarkRecoveryAccountDeactivated(snap.AccountID, snap.Generation, snap.Family)
		t.h.invalidateAccountSnapshotCaches()
	}
}

func (t oauthGatewayTarget) RefreshBeforeRecovery(ctx context.Context, snap service.RecoverySnapshot) (bool, error) {
	if t.h.store == nil {
		return false, service.LocalImportError("recovery_refresh_requires_review")
	}
	current, err := t.RecoverySnapshot(ctx, snap.AccountID)
	if err != nil {
		return false, err
	}
	if !current.SameCredentialVersion(snap) {
		return false, service.LocalImportError("recovery_credentials_changed")
	}
	err = t.h.store.RefreshOAuthRecoveryAccount(ctx, snap)
	if err == nil {
		t.refreshRecoveredAccountViews(snap.AccountID, snap.Generation+1)
		return false, nil
	}
	if auth.IsOAuthRecoveryRefreshFailure(err) {
		return true, nil
	}
	if code := auth.OAuthRefreshDeactivationCode(err); code != "" {
		return false, service.LocalImportError(code)
	}
	return false, service.LocalImportError("recovery_refresh_requires_review")
}

func (t oauthGatewayTarget) Recover(ctx context.Context, snap service.RecoverySnapshot, raw json.RawMessage, jobID string, pauseAutoDetection bool) (upstream.ImportResult, error) {
	var result struct {
		Platform string `json:"platform"`
		Type     string `json:"type"`
		sub2apiAccountEntry
	}
	if len(raw) > 1<<20 || json.Unmarshal(raw, &result) != nil || result.Platform != "openai" || result.Type != "oauth" {
		return oauthGatewayImportFailure("invalid_gateway_account")
	}
	c := result.Credentials
	if c.AuthMode != "" || c.AgentIdentity != nil || c.AgentPrivateKey != "" || c.AgentRuntimeID != "" || strings.TrimSpace(c.RefreshToken) == "" || strings.TrimSpace(c.AccessToken) == "" {
		return oauthGatewayImportFailure("invalid_gateway_account")
	}
	returnedWorkspace := openaiidentity.NormalizeWorkspaceID(c.ChatGPTAccountID)
	if strings.TrimSpace(c.ChatGPTUserID) != snap.Identity.ChatGPTUserID || (!snap.PersonalFree && returnedWorkspace != snap.Identity.ChatGPTAccountID) {
		return oauthGatewayImportFailure("recovery_identity_mismatch")
	}
	tokens := sub2apiAccountEntryToTokens(result.sub2apiAccountEntry)
	if len(tokens) != 1 {
		return oauthGatewayImportFailure("invalid_gateway_account")
	}
	seed := importTokenSeed(tokens[0], nil)
	if !strings.EqualFold(seed.email, snap.Identifier) {
		return oauthGatewayImportFailure("recovery_identity_mismatch")
	}
	workspace := snap.Identity.ChatGPTAccountID
	if snap.PersonalFree {
		if !strings.EqualFold(seed.planType, "free") {
			return oauthGatewayImportFailure("recovery_identity_mismatch")
		}
		seed.planType = "free"
		workspace = firstNonEmpty(returnedWorkspace, seed.workspaceID)
		if workspace != "" && !openaiidentity.ValidWebWorkspaceID(workspace) {
			return oauthGatewayImportFailure("recovery_identity_mismatch")
		}
	}
	loginProven := false
	mismatch := func(user, tokenWorkspace, email, plan string) bool {
		if user == snap.Identity.ChatGPTUserID && strings.EqualFold(email, snap.Identifier) {
			loginProven = true
		}
		id := openaiidentity.NormalizeWorkspaceID(tokenWorkspace)
		return (user != "" && user != snap.Identity.ChatGPTUserID) || (tokenWorkspace != "" && id != workspace) ||
			(email != "" && !strings.EqualFold(email, snap.Identifier)) || (snap.PersonalFree && plan != "" && !strings.EqualFold(plan, "free"))
	}
	if info := auth.ParseIDToken(seed.idToken); info != nil && mismatch(info.UserID, info.ChatGPTAccountID, info.Email, info.PlanType) {
		return oauthGatewayImportFailure("recovery_identity_mismatch")
	}
	if info := auth.ParseAccessToken(seed.accessToken); info != nil && mismatch(info.UserID, info.ChatGPTAccountID, info.Email, info.PlanType) {
		return oauthGatewayImportFailure("recovery_identity_mismatch")
	}
	// The gateway does not assert the old identity in return_result mode.
	if snap.PersonalFree && !loginProven {
		return oauthGatewayImportFailure("recovery_identity_unverified")
	}
	seed.accountID, seed.workspaceID, seed.userID = workspace, workspace, snap.Identity.ChatGPTUserID
	parsed := tokenCredentialMap(seed)
	updates := map[string]any{"user_id": snap.Identity.ChatGPTUserID, "workspace_id": workspace, "account_id": workspace, "session_token": ""}
	if snap.PersonalFree {
		updates["id_token"] = ""
		if workspace != snap.Identity.ChatGPTAccountID {
			updates["workspace_name"] = ""
		}
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "expires_at", "access_token_type", "plan_type"} {
		if value, ok := parsed[key]; ok {
			updates[key] = value
		}
	}
	if name := oauthGatewayWorkspaceName(raw, workspace); name != "" {
		updates["workspace_name"] = name
	}
	setOAuthGatewayEnvironment(updates, raw)
	if err := t.h.db.RecoverOAuthGatewayAccount(ctx, snap, updates, jobID, pauseAutoDetection); err != nil {
		var known *upstream.Error
		if errors.As(err, &known) && !known.Uncertain {
			return upstream.ImportResult{Total: 1, Failed: 1}, known
		}
		return upstream.ImportResult{}, service.LocalImportError("import_outcome_unknown")
	}
	accepted := upstream.ImportResult{Total: 1, Updated: 1}
	t.h.db.InsertAccountEventAsync(snap.AccountID, "oauth_recovered", "oauth_gateway")
	if t.h.store != nil {
		if err := t.h.store.ReloadOAuthRecoveredAccount(ctx, snap.AccountID); err != nil {
			t.h.invalidateAccountSnapshotCaches()
			return accepted, service.LocalImportError("runtime_load_pending")
		}
	}
	t.refreshRecoveredAccountViews(snap.AccountID, snap.Generation+1)
	return accepted, nil
}

func (t oauthGatewayTarget) refreshRecoveredAccountViews(id, generation int64) {
	h := t.h
	// Invalidate after publishing runtime state, then again after real usage is observed.
	h.invalidateAccountSnapshotCaches()
	if h.store == nil || !h.store.ImportUsageProbeEnabled() {
		return
	}
	h.runImportProbeTask(func(ctx context.Context) {
		acc := h.store.FindByID(id)
		if ctx.Err() != nil || !h.store.ImportUsageProbeEnabled() || acc == nil || acc.GetCredentialGeneration() != generation || atomic.LoadInt32(&acc.Disabled) != 0 || acc.GetAccessToken() == "" || !acc.TryBeginUsageProbe() {
			return
		}
		defer acc.FinishUsageProbe()
		defer h.invalidateAccountSnapshotCaches()
		// An existing account must never go through the import-time merge/soft-delete path.
		probeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		if err := h.usageProbeFunc()(probeCtx, acc); err != nil {
			log.Printf("恢复账号 %d 用量采样失败: %v", id, err)
		}
	})
}

var _ service.RecoveryTarget = oauthGatewayTarget{}
