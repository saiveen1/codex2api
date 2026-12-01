package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

func TestAutoUnbindDeactivatedProxySettings(t *testing.T) {
	previousRuntime := proxy.CurrentRuntimeSettings()
	t.Cleanup(func() { proxy.ApplyRuntimeSettings(previousRuntime) })
	h, db, dbPath := newTestAdminHandlerFixtureWithPath(t)
	router := gin.New()
	router.GET("/settings/proxies", h.GetProxySettings)
	router.PUT("/settings/proxies", h.UpdateProxySettings)
	router.PUT("/settings/account-defaults", h.UpdateAccountDefaults)
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, res.Code, status, res.Body)
		}
		return res.Body.Bytes()
	}
	check := func(method, body string, want bool) {
		t.Helper()
		var result struct {
			Enabled *bool `json:"auto_unbind_deactivated_proxy_enabled"`
		}
		raw := request(method, "/settings/proxies", body, http.StatusOK)
		if err := json.Unmarshal(raw, &result); err != nil || result.Enabled == nil || *result.Enabled != want {
			t.Fatalf("proxy settings = %s, want enabled=%t (decode: %v)", raw, want, err)
		}
		if h.store.AutoUnbindDeactivatedProxyEnabled() != want {
			t.Fatalf("runtime proxy setting did not become %t", want)
		}
	}

	check(http.MethodGet, "", true)
	request(http.MethodPut, "/settings/proxies", `{}`, http.StatusBadRequest)
	request(http.MethodPut, "/settings/proxies", `{"auto_unbind_deactivated_proxy_enabled":"false"}`, http.StatusBadRequest)
	request(http.MethodPut, "/settings/account-defaults", `{"concurrency_rules":[],"default_timezone":"UTC","use_fixed_proxy_timezone":true}`, http.StatusOK)
	check(http.MethodPut, `{"auto_unbind_deactivated_proxy_enabled":false}`, false)
	cfg, err := db.LoadAccountDefaultsConfig(t.Context())
	if err != nil || cfg.DefaultTimezone != "UTC" || !cfg.UseFixedProxyTimezone {
		t.Fatalf("proxy update changed account defaults: %+v, %v", cfg, err)
	}

	request(http.MethodPut, "/settings/account-defaults", `{"concurrency_rules":[],"default_timezone":"","use_fixed_proxy_timezone":false}`, http.StatusOK)
	if res := invokeAdminSettingsEndpoint(t, h, http.MethodPut, map[string]any{"site_name": "Proxy settings fixture"}); res.Code != http.StatusOK {
		t.Fatalf("unrelated settings update failed: %d %s", res.Code, res.Body)
	}
	check(http.MethodGet, "", false)
	reloaded := auth.NewStore(db, nil, nil)
	t.Cleanup(reloaded.Stop)
	if reloaded.AutoUnbindDeactivatedProxyEnabled() {
		t.Fatal("saved false was lost when initializing another Store")
	}

	check(http.MethodPut, `{"auto_unbind_deactivated_proxy_enabled":true}`, true)
	execAdminOutputGuardTestSQLite(t, dbPath, `CREATE TRIGGER reject_proxy_settings BEFORE UPDATE OF account_defaults_config ON system_settings BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`)
	request(http.MethodPut, "/settings/proxies", `{"auto_unbind_deactivated_proxy_enabled":false}`, http.StatusInternalServerError)
	check(http.MethodGet, "", true)
}
