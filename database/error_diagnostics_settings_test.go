package database

import (
	"context"
	"path/filepath"
	"testing"
)

func TestErrorDiagnosticsSettingsSQLite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "diagnostics-settings.sqlite")
	open := func() *DB {
		t.Helper()
		db, err := New("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	check := func(db *DB, enabled bool, site string) *SystemSettings {
		t.Helper()
		settings, err := db.GetSystemSettings(ctx)
		if err != nil || settings == nil || settings.ErrorDiagnosticsEnabled == nil {
			t.Fatalf("missing diagnostics flag: %v", err)
		}
		if *settings.ErrorDiagnosticsEnabled != enabled || settings.SiteName != site {
			t.Fatalf("settings: error diagnostics=%t, site=%q; want %t, %q", *settings.ErrorDiagnosticsEnabled, settings.SiteName, enabled, site)
		}
		return settings
	}

	db := open()
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpdateSystemSettings(ctx, &SystemSettings{SiteName: "Initial"}); err != nil {
		t.Fatal(err)
	}
	stale := check(db, true, "Initial")
	if err := db.SaveErrorDiagnosticsEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	check(db, false, "Initial")
	stale.SiteName = "Renamed"
	if err := db.UpdateSystemSettings(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	check(db, false, "Renamed")
	if err := db.SaveErrorDiagnosticsEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	check(db, true, "Renamed")
}

func TestErrorDiagnosticsSettingsLegacySQLite(t *testing.T) {
	ctx := context.Background()
	db, err := New("sqlite", filepath.Join(t.TempDir(), "legacy-settings.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpdateSystemSettings(ctx, &SystemSettings{SiteName: "Before migration"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.conn.ExecContext(ctx, `ALTER TABLE system_settings DROP COLUMN error_diagnostics_enabled`); err != nil {
		t.Fatal(err)
	}
	if err := db.migrateSQLite(ctx); err != nil {
		t.Fatal(err)
	}
	settings, err := db.GetSystemSettings(ctx)
	if err != nil || settings == nil || settings.ErrorDiagnosticsEnabled == nil || !*settings.ErrorDiagnosticsEnabled || settings.SiteName != "Before migration" {
		t.Fatalf("legacy migration did not preserve settings and default diagnostics on: %v", err)
	}
}
