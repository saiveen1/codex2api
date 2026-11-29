package database

import (
	"context"
	"path/filepath"
	"testing"
)

func TestImportTrainingOptOutSettingsSQLite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "settings.db")
	open := func() *DB {
		t.Helper()
		db, err := New("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	check := func(db *DB, want bool) {
		t.Helper()
		if got, err := db.LoadImportTrainingOptOutEnabled(ctx); err != nil || got != want {
			t.Fatalf("opt-out flag = %t, %v; want %t, nil", got, err, want)
		}
	}

	db := open()
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	check(db, false) // No settings row yet.
	if err := db.SaveImportTrainingOptOutEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateSystemSettings(ctx, &SystemSettings{SiteName: "Synthetic settings", MaxConcurrency: 4}); err != nil {
		t.Fatal(err)
	}
	check(db, true) // An unrelated save with a zero-valued flag must not disable it.
	err := db.Close()
	db = nil
	if err != nil {
		t.Fatal(err)
	}
	db = open()
	check(db, true) // A restart must reload the committed flag.
	stale, err := db.GetSystemSettings(ctx)
	if err != nil || stale == nil || !stale.ImportTrainingOptOutEnabled {
		t.Fatalf("settings snapshot did not reload enabled flag: %v", err)
	}

	other := open()
	defer other.Close()
	if err := other.SaveImportTrainingOptOutEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	check(db, false) // A different instance observes the committed disable without restarting.
	settings, err := db.GetSystemSettings(ctx)
	if err != nil || settings == nil || settings.ImportTrainingOptOutEnabled || settings.SiteName != "Synthetic settings" || settings.MaxConcurrency != 4 {
		t.Fatalf("flag-only update did not preserve unrelated settings: %v", err)
	}
	stale.SiteName = "Unrelated settings update"
	if err := db.UpdateSystemSettings(ctx, stale); err != nil {
		t.Fatal(err)
	}
	check(other, false) // A stale true snapshot must not re-enable the flag.
}

func TestImportTrainingOptOutLegacySQLite(t *testing.T) {
	ctx := context.Background()
	db, err := New("sqlite", filepath.Join(t.TempDir(), "legacy-settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.conn.ExecContext(ctx, `INSERT INTO system_settings (id, site_name) VALUES (1, 'Legacy fixture')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.conn.ExecContext(ctx, `ALTER TABLE system_settings DROP COLUMN import_training_opt_out_enabled`); err != nil {
		t.Fatal(err)
	}
	if got, err := db.LoadImportTrainingOptOutEnabled(ctx); got || err == nil {
		t.Fatalf("read without migration = %t, %v; want false and an error", got, err)
	}
	if err := db.migrateSQLite(ctx); err != nil {
		t.Fatal(err)
	}
	settings, err := db.GetSystemSettings(ctx)
	if err != nil || settings == nil || settings.ImportTrainingOptOutEnabled || settings.SiteName != "Legacy fixture" {
		t.Fatalf("legacy migration did not preserve settings with the flag off: %v", err)
	}
}
