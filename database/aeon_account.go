package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const (
	AeonEnabledCredentialKey = "aeon_enabled"
	SchedulerEntityCodexASB  = "codex_asb"
)

var ErrCodexASBUnsupported = errors.New("account does not support the Codex ASB setting")

// CanConfigureCodexASB identifies first-party Codex OAuth accounts, including
// those still waiting for their first access token. Native Aeon rows are not editable.
func (r *AccountRow) CanConfigureCodexASB() bool {
	return r.IsNativeCodexModelRow() &&
		!strings.EqualFold(strings.TrimSpace(r.GetCredential("auth_mode")), "agentIdentity") &&
		strings.TrimSpace(r.GetCredential("base_url")) == "" &&
		strings.TrimSpace(r.GetCredential("api_key")) == "" &&
		(strings.TrimSpace(r.GetCredential("access_token")) != "" ||
			strings.TrimSpace(r.GetCredential("refresh_token")) != "" ||
			strings.TrimSpace(r.GetCredential("session_token")) != "")
}

// CodexASBEnabled accepts only JSON true as an explicit opt-in.
func (r *AccountRow) CodexASBEnabled() bool {
	if r == nil {
		return false
	}
	enabled, _ := r.Credentials[AeonEnabledCredentialKey].(bool)
	return enabled && r.CanConfigureCodexASB()
}

// SetCodexASBEnabled changes only the opt-in, without rotating credentials or
// invalidating unrelated observations. Other instances receive a targeted outbox event.
func (db *DB) SetCodexASBEnabled(ctx context.Context, id int64, enabled bool) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		query := `SELECT COALESCE(platform, ''), COALESCE(type, ''), credentials FROM accounts
			WHERE id = $1 AND status <> 'deleted' AND COALESCE(error_message, '') <> 'deleted'`
		if !db.isSQLite() {
			query += ` FOR UPDATE`
		}
		var row AccountRow
		var raw any
		if err := tx.QueryRowContext(ctx, query, id).Scan(&row.Platform, &row.Type, &raw); err != nil {
			return err
		}
		row.Credentials = decodeCredentials(raw)
		if !row.CanConfigureCodexASB() {
			return ErrCodexASBUnsupported
		}
		if saved, ok := row.Credentials[AeonEnabledCredentialKey].(bool); ok && saved == enabled {
			return nil
		}

		query = `UPDATE accounts SET credentials = jsonb_set(credentials, ARRAY[$1::text], to_jsonb($2::boolean)),
			updated_at = CURRENT_TIMESTAMP WHERE id = $3`
		if db.isSQLite() {
			query = `UPDATE accounts SET credentials = json_set(credentials, '$.' || $1, json(CASE WHEN $2 THEN 'true' ELSE 'false' END)),
				updated_at = CURRENT_TIMESTAMP WHERE id = $3`
		}
		if _, err := tx.ExecContext(ctx, query, AeonEnabledCredentialKey, enabled, id); err != nil {
			return err
		}
		return insertSchedulerOutboxEventTx(ctx, tx, SchedulerEntityCodexASB, id, "updated")
	})
}
