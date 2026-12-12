package database

import (
	"context"
	"database/sql"
	"errors"
)

func (db *DB) ASBEnabled(ctx context.Context) (bool, error) {
	var enabled bool
	err := db.conn.QueryRowContext(ctx, `SELECT asb_enabled FROM system_settings WHERE id = 1`).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil // Preserve existing deployments until an administrator opts out.
	}
	return enabled, err
}

func (db *DB) SetASBEnabled(ctx context.Context, enabled bool) error {
	return db.withSQLiteWriteLock(ctx, func() error {
		_, err := db.conn.ExecContext(ctx, `INSERT INTO system_settings (id, asb_enabled) VALUES (1, $1)
			ON CONFLICT (id) DO UPDATE SET asb_enabled = excluded.asb_enabled`, enabled)
		return err
	})
}
