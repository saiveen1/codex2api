package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

func TestAccountASBSettingLifecycle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	db := newTestAdminDB(t)
	store := auth.NewStore(db, nil, nil)
	t.Cleanup(store.Stop)
	h := &Handler{store: store, db: db, adminSecretEnv: "asb-test-key", adminAuthThrottle: newAdminAuthThrottle()}
	router := gin.New()
	h.RegisterRoutes(router)

	insert := func(name string, creds map[string]any) int64 {
		t.Helper()
		id, err := db.InsertAccountWithCredentials(ctx, name, creds, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.LoadAccountByID(ctx, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := insert("codex-oauth", map[string]any{
		"upstream_type": "codex", "access_token": "oauth-at", "refresh_token": "oauth-rt",
		"custom_headers": map[string]string{"X-Test": "keep"}, "models": []string{"test-model"},
		"aeon_default_model": "keep-asb-model",
	})
	nativeID := insert("native-asb", map[string]any{"upstream_type": auth.UpstreamAeon, "access_token": "native-at"})
	request := func(method string, id int64, body string, adminKey string, want int) *httptest.ResponseRecorder {
		t.Helper()
		path := fmt.Sprintf("/api/admin/accounts/%d", id)
		if method == http.MethodPatch {
			path += "/asb"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Codex-Lang", "zh")
		req.Header.Set("X-Admin-Key", adminKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec
	}
	assertDetail := func(id int64, enabled, configurable bool) {
		t.Helper()
		var detail accountResponse
		rec := request(http.MethodGet, id, "", "asb-test-key", http.StatusOK)
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.ASBEnabled == nil || *detail.ASBEnabled != enabled || detail.ASBConfigurable != configurable {
			t.Fatalf("incorrect ASB detail: enabled=%v configurable=%t, want %t/%t (decode error: %v)", detail.ASBEnabled, detail.ASBConfigurable, enabled, configurable, err)
		}
	}
	before, err := db.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	assertDetail(id, false, true)
	assertDetail(nativeID, true, false)
	request(http.MethodPatch, id, `{"asb_enabled":true}`, "", http.StatusUnauthorized)
	bad := request(http.MethodPatch, id, `{"asb_enabled":"true"}`, "asb-test-key", http.StatusBadRequest)
	if got := bad.Body.String(); !strings.Contains(got, "请求格式错误") {
		t.Fatalf("expected Chinese validation message, got %s", got)
	}
	request(http.MethodPatch, id, `{}`, "asb-test-key", http.StatusBadRequest)
	request(http.MethodPatch, nativeID, `{"asb_enabled":false}`, "asb-test-key", http.StatusBadRequest)
	if !store.FindByID(nativeID).CanUseAeon() {
		t.Fatal("native ASB account lost compatibility")
	}

	live := store.FindByID(id)
	for _, enabled := range []bool{true, false} {
		request(http.MethodPatch, id, fmt.Sprintf(`{"asb_enabled":%t}`, enabled), "asb-test-key", http.StatusOK)
		assertDetail(id, enabled, true)
		if store.FindByID(id) != live || live.CanUseAeon() != enabled {
			t.Fatalf("existing runtime account did not adopt enabled=%t", enabled)
		}
		reloaded, err := store.BuildTransientAccountByID(ctx, id)
		if err != nil || reloaded.CanUseAeon() != enabled {
			t.Fatalf("reloaded runtime account did not adopt enabled=%t: %v", enabled, err)
		}
		row, err := db.GetAccountByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if flag, ok := row.Credentials[database.AeonEnabledCredentialKey].(bool); !ok || flag != enabled {
			t.Fatalf("persisted setting is not the requested boolean %t", enabled)
		}
		delete(row.Credentials, database.AeonEnabledCredentialKey)
		if !reflect.DeepEqual(row.Credentials, before.Credentials) || row.CredentialGeneration != before.CredentialGeneration || row.CredentialFamilyID != before.CredentialFamilyID {
			t.Fatal("ASB setting changed unrelated credentials or rotated identity")
		}
	}
}
