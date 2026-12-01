package database

import (
	"context"
	"database/sql"
	"errors"
)

// MarkAccountDeactivated quarantines one credential generation. Never edit the
// proxy itself or replace a pin that changed after the runtime snapshot.
func (db *DB) MarkAccountDeactivated(ctx context.Context, id, generation int64, family, pin string, unbind bool) (applied, unbound bool, err error) {
	err = db.withSQLiteWriteLock(ctx, func() error {
		var remaining string
		err := db.conn.QueryRowContext(ctx, `UPDATE accounts SET status='error', error_message='account_deactivated',
			cooldown_reason='', cooldown_until=NULL, updated_at=CURRENT_TIMESTAMP,
			proxy_url=CASE WHEN $1 AND proxy_url=$2 THEN '' ELSE proxy_url END
			WHERE id=$3 AND credential_generation=$4 AND COALESCE(credential_family_id,'')=$5
			AND enabled=TRUE AND status NOT IN ('deleted','disabled') AND deleted_at IS NULL
			RETURNING COALESCE(proxy_url,'')`, unbind, pin, id, generation, family).Scan(&remaining)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		applied = err == nil
		unbound = applied && unbind && pin != "" && remaining == ""
		return err
	})
	return
}
