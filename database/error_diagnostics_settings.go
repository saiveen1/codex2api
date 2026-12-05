package database

import "context"

// SaveErrorDiagnosticsEnabled writes the diagnostics flag without overwriting
// other settings. Full settings writes leave this column alone.
func (db *DB) SaveErrorDiagnosticsEnabled(ctx context.Context, enabled bool) error {
	return db.withSQLiteWriteLock(ctx, func() error {
		_, err := db.conn.ExecContext(ctx, `
			INSERT INTO system_settings (id, error_diagnostics_enabled) VALUES (1, $1)
			ON CONFLICT (id) DO UPDATE SET error_diagnostics_enabled = EXCLUDED.error_diagnostics_enabled
		`, enabled)
		return err
	})
}
