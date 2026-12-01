package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/config"
	"github.com/codex2api/proxy"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
)

func TestPromptRequestRecordingSettingsApplyWithoutRestart(t *testing.T) {
	handler, db := newTestAdminHandlerFixture(t)
	previousRuntime := proxy.CurrentRuntimeSettings()
	t.Cleanup(func() { proxy.ApplyRuntimeSettings(previousRuntime) })
	handler.ConfigurePromptRequestRecords(true)
	model := proxy.NewHandler(handler.store, db, &config.Config{PromptRequestRecording: true}, nil)
	router := gin.New()
	handler.RegisterRoutes(router)
	router.POST("/v1/responses", security.RequestSizeLimiter(1<<20), model.RecordModelRequest, func(c *gin.Context) {
		c.Data(http.StatusOK, "application/json", []byte(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"actual reply"}]}]}`))
	})

	call := func(method, path, body string) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Admin-Key", "admin-secret")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%s %s: status=%d body=%s", method, path, res.Code, res.Body)
		}
		return res.Body.Bytes()
	}
	assertEnabled := func(raw []byte, key string, want bool) {
		t.Helper()
		var result map[string]json.RawMessage
		if err := json.Unmarshal(raw, &result); err != nil || string(result[key]) != strconv.FormatBool(want) {
			t.Fatalf("%s=%s, want %t (decode error: %v)", key, result[key], want, err)
		}
	}
	const settingsPath = "/api/admin/settings"
	const requestBody = `{"model":"fixture","input":"original prompt"}`
	ctx := context.Background()
	assertEnabled(call(http.MethodGet, settingsPath, ""), "prompt_request_recording_enabled", true)
	wantCount := 0
	for _, enabled := range []bool{false, true, false} {
		if enabled {
			wantCount++
		}
		patch, _ := json.Marshal(map[string]bool{"request_recording_enabled": enabled})
		body, _ := json.Marshal(map[string]string{"prompt_filter_advanced_config": string(patch)})
		assertEnabled(call(http.MethodPut, settingsPath, string(body)), "prompt_request_recording_enabled", enabled)
		for _, path := range []string{"/api/admin/prompt-filter/requests", "/api/admin/prompt-filter/request-conversations"} {
			assertEnabled(call(http.MethodGet, path, ""), "enabled", enabled)
		}
		call(http.MethodPost, "/v1/responses", requestBody)
		rows, err := db.ListPromptRequests(ctx, 0, 10)
		if err != nil || len(rows) != wantCount {
			t.Fatalf("recording=%t: %d records, want %d, err=%v", enabled, len(rows), wantCount, err)
		}
		if enabled {
			record, err := db.GetPromptRequest(ctx, rows[0].ID)
			if err != nil || string(record.Body) != requestBody {
				t.Fatalf("recorded request=%s, err=%v", record.Body, err)
			}
			reply, err := db.GetPromptRequestResponse(ctx, rows[0].ID)
			if err != nil || reply == nil || reply.Text != "actual reply" {
				t.Fatalf("recorded reply=%+v, err=%v", reply, err)
			}
		}
	}
	settings, err := db.GetSystemSettings(ctx)
	if err != nil || settings == nil {
		t.Fatalf("reload settings: %v", err)
	}
	restarted := auth.NewStore(db, handler.cache, settings)
	t.Cleanup(restarted.Stop)
	if restarted.GetPromptFilterConfigSnapshot().Advanced.RecordsRequests(true) {
		t.Fatal("restarting restored the environment default despite the saved opt-out")
	}
}
