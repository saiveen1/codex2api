package database

import (
	"context"
	"strings"

	"github.com/codex2api/internal/oauthgateway/service"
)

// OAuthGatewayMatch contains only the facts needed for the read-only admin view.
// A matching identifier alone never proves control of the account.
type OAuthGatewayMatch struct {
	AccountID         int64  `json:"account_id,omitempty"`
	Status            string `json:"status"`
	CredentialVersion string `json:"credential_version,omitempty"`
	RecoveryEpoch     int64  `json:"recovery_epoch"`
}

func (db *DB) MatchOAuthGatewayAccounts(ctx context.Context, identifiers []string) (map[string]OAuthGatewayMatch, error) {
	matches := make(map[string]OAuthGatewayMatch, len(identifiers))
	args := make([]any, 0, len(identifiers))
	for _, id := range identifiers {
		id = strings.ToLower(strings.TrimSpace(id))
		if _, seen := matches[id]; !seen {
			args = append(args, id)
			matches[id] = OAuthGatewayMatch{Status: "not_found"}
		}
	}
	if len(args) == 0 {
		return matches, nil
	}
	key := `LOWER(COALESCE(NULLIF(TRIM(credentials->>'email'), ''), TRIM(credentials->>'phone_number')))`
	rows, err := db.conn.QueryContext(ctx, `SELECT `+key+`, id, credentials, credential_generation, credential_family_id, status, enabled FROM accounts WHERE status <> 'deleted' AND COALESCE(error_message,'') <> 'deleted' AND COALESCE(credentials->>'upstream_type','') IN ('','codex') AND COALESCE(credentials->>'auth_mode','')='' AND `+key+` IN (`+strings.Join(dbPlaceholders(db.isSQLite(), 1, len(args)), ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var row AccountRow
		var raw any
		if err := rows.Scan(&key, &row.ID, &raw, &row.CredentialGeneration, &row.CredentialFamilyID, &row.Status, &row.Enabled); err != nil {
			return nil, err
		}
		match := OAuthGatewayMatch{AccountID: row.ID, Status: "matched"}
		if matches[key].Status != "not_found" {
			match = OAuthGatewayMatch{Status: "ambiguous"}
		} else if !row.Enabled || row.Status == "disabled" {
			match.Status = "disabled"
		} else {
			row.Credentials = decodeCredentials(raw)
			// Phone-only delivery cannot yet prove the identifier at recovery writeback.
			if snap, err := OAuthRecoverySnapshot(&row); err != nil || strings.TrimSpace(row.GetCredential("email")) == "" {
				match.Status = "unsupported"
			} else {
				match.CredentialVersion = service.RecoveryEnrollmentVersion(snap)
			}
		}
		matches[key] = match
	}
	return matches, rows.Err()
}
