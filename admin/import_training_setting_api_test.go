package admin

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/codex2api/proxy"
)

func TestImportTrainingOptOutSettingsAPI(t *testing.T) {
	previous := proxy.CurrentRuntimeSettings()
	t.Cleanup(func() { proxy.ApplyRuntimeSettings(previous) })
	h, _ := newTestAdminHandlerFixture(t)
	const key = "import_training_opt_out_enabled"
	check := func(method string, body map[string]any, want bool) {
		t.Helper()
		w := invokeAdminSettingsEndpoint(t, h, method, body)
		var response map[string]any
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response[key] != want {
			t.Fatalf("%s settings: HTTP %d, %s = %v, want %t", method, w.Code, key, response[key], want)
		}
	}
	check(http.MethodGet, nil, false)
	if w := invokeAdminSettingsEndpoint(t, h, http.MethodPut, map[string]any{key: true, "site_name": "unrelated"}); w.Code != http.StatusBadRequest {
		t.Fatalf("mixed privacy consent must be rejected, got %d", w.Code)
	}
	check(http.MethodGet, nil, false)
	check(http.MethodPut, map[string]any{key: true}, true)
	check(http.MethodPut, map[string]any{"import_usage_probe_enabled": false}, true)
	check(http.MethodGet, nil, true)
	check(http.MethodPut, map[string]any{key: false}, false)
	check(http.MethodGet, nil, false)
}
