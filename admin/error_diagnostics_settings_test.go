package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/codex2api/auth"
)

func TestErrorDiagnosticsStoreDefaultAndSetter(t *testing.T) {
	var store auth.Store
	if !store.ErrorDiagnosticsEnabled() {
		t.Fatal("zero-value Store must enable error diagnostics")
	}
	store.SetErrorDiagnosticsEnabled(false)
	if store.ErrorDiagnosticsEnabled() {
		t.Fatal("Store did not disable error diagnostics")
	}
	store.SetErrorDiagnosticsEnabled(true)
	if !store.ErrorDiagnosticsEnabled() {
		t.Fatal("Store did not re-enable error diagnostics")
	}
}

func TestErrorDiagnosticsSettingsRoundTrip(t *testing.T) {
	handler, db, _ := newImagesSettingsHandler(t)
	check := func(method string, patch map[string]any, enabled, recording bool) {
		t.Helper()
		res := invokeResponseCacheSettingsAdmin(t, handler, method, patch)
		if res.Code != http.StatusOK {
			t.Fatalf("%s settings %v: status=%d, body=%s", method, patch, res.Code, res.Body.String())
		}
		got := decodeResponseCacheSettingsResponse(t, res)
		if got.ErrorDiagnosticsEnabled != enabled || handler.store.ErrorDiagnosticsEnabled() != enabled {
			t.Fatalf("error diagnostics for %v: response=%t, store=%t, want %t", patch, got.ErrorDiagnosticsEnabled, handler.store.ErrorDiagnosticsEnabled(), enabled)
		}
		if got.PromptRequestRecordingEnabled != recording {
			t.Fatalf("Prompt request recording for %v = %t, want %t", patch, got.PromptRequestRecordingEnabled, recording)
		}
	}
	check(http.MethodGet, nil, true, false)
	check(http.MethodPut, map[string]any{
		"prompt_filter_enabled": true, "prompt_filter_advanced_config": `{"record_scope":"full"}`,
	}, true, true)
	check(http.MethodPut, map[string]any{"error_diagnostics_enabled": false}, false, true)
	check(http.MethodPut, map[string]any{"site_name": "Diagnostics fixture"}, false, true)
	mixed := invokeResponseCacheSettingsAdmin(t, handler, http.MethodPut, map[string]any{
		"error_diagnostics_enabled": true, "prompt_filter_enabled": false,
	})
	if mixed.Code != http.StatusBadRequest {
		t.Fatalf("mixed settings status=%d, want 400: %s", mixed.Code, mixed.Body.String())
	}
	check(http.MethodGet, nil, false, true)

	settings, err := db.GetSystemSettings(context.Background())
	if err != nil || settings == nil {
		t.Fatalf("reload settings: %v", err)
	}
	reloaded := auth.NewStore(db, handler.cache, settings)
	defer reloaded.Stop()
	if reloaded.ErrorDiagnosticsEnabled() {
		t.Fatal("reloaded Store did not retain disabled error diagnostics")
	}
	if !reloaded.GetPromptFilterConfigSnapshot().RecordsRequests() {
		t.Fatal("reloaded Store did not retain full Prompt recording")
	}

	check(http.MethodPut, map[string]any{"prompt_filter_enabled": false}, false, false)
	check(http.MethodPut, map[string]any{"error_diagnostics_enabled": true}, true, false)
	check(http.MethodGet, nil, true, false)
}

func TestErrorDiagnosticsSettingsPersistenceFailureDoesNotPublish(t *testing.T) {
	handler, db, path := newTestAdminHandlerFixtureWithPath(t)
	execAdminOutputGuardTestSQLite(t, path, `CREATE TRIGGER reject_error_diagnostics
		BEFORE UPDATE OF error_diagnostics_enabled ON system_settings
		BEGIN SELECT RAISE(ABORT, 'forced diagnostics write failure'); END`)

	res := invokeResponseCacheSettingsAdmin(t, handler, http.MethodPut, map[string]any{"error_diagnostics_enabled": false})
	if res.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d, want 500: %s", res.Code, res.Body.String())
	}
	if !handler.store.ErrorDiagnosticsEnabled() {
		t.Fatal("failed write changed the runtime flag")
	}
	settings, err := db.GetSystemSettings(context.Background())
	if err != nil || settings == nil || settings.ErrorDiagnosticsEnabled == nil || !*settings.ErrorDiagnosticsEnabled {
		t.Fatalf("failed write did not preserve the persisted enabled flag: %v", err)
	}
}
