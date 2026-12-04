package admin

import (
	"context"
	"strings"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/oauthgateway/service"
)

func (t oauthGatewayTarget) RecoveryEnrollmentCandidates(ctx context.Context, identifiers []string) (map[string]service.EnrollmentCandidate, error) {
	matches, err := t.h.db.MatchOAuthGatewayAccounts(ctx, identifiers)
	if err != nil {
		return nil, err
	}
	out := make(map[string]service.EnrollmentCandidate, len(matches))
	for identifier, match := range matches {
		candidate := service.EnrollmentCandidate{Status: match.Status}
		out[identifier] = candidate
		if match.Status != "matched" {
			continue
		}
		row, err := t.h.db.GetAccountByIDIncludingDeleted(ctx, match.AccountID)
		if err != nil {
			return nil, err
		}
		snap, err := database.OAuthRecoverySnapshot(row)
		if err != nil || service.RecoveryEnrollmentVersion(snap) != match.CredentialVersion {
			candidate.Status = "unavailable"
			out[identifier] = candidate
			continue
		}
		status, cooldown, diagnostic := row.Status, row.CooldownReason, row.ErrorMessage+" "+row.GetCredential("codex_refresh_error")
		if t.h.store != nil {
			if account := t.h.store.FindByID(row.ID); account != nil {
				live := account.GetAccountLiveUsageSnapshot()
				if live.CredentialFamilyID != snap.Family || live.CredentialGeneration != snap.Generation {
					candidate.Status = "unavailable"
					out[identifier] = candidate
					continue
				}
				// Runtime cooldown can precede the asynchronous DB projection.
				if live.Status == "unauthorized" || live.CooldownReason == "unauthorized" {
					status, cooldown = live.Status, live.CooldownReason
				}
				diagnostic += " " + live.ErrorMessage
			}
		}
		blocked, needsRecovery := recoveryEnrollmentHealth(status, cooldown, diagnostic)
		if blocked {
			candidate.Status = "unavailable"
		} else {
			candidate.Snapshot, candidate.NeedsRecovery = snap, needsRecovery
		}
		out[identifier] = candidate
	}
	return out, nil
}

func recoveryEnrollmentHealth(status, cooldown, diagnostic string) (blocked, needsRecovery bool) {
	diagnostic = strings.ToLower(diagnostic)
	if auth.OAuthRecoveryDenied(diagnostic) {
		return true, false
	}
	if status == "banned" || status == "disabled" || status == "deleted" {
		return true, false
	}
	if status == "unauthorized" || cooldown == "unauthorized" {
		return false, true
	}
	for _, code := range []string{"invalid_grant", "refresh_token_reused", "refresh_token_invalidated", "refresh_token_expired", "refresh_token_revoked", "token_invalidated", "token_expired", "invalid_access_token", "access_token_expired", "session_expired", "token_revoked", "invalid_token", "session_invalidated"} {
		if strings.Contains(diagnostic, code) {
			return false, true
		}
	}
	return false, false
}
