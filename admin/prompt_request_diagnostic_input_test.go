package admin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

func TestPromptRequestDiagnosticInputExactBodiesAndAccess(t *testing.T) {
	h, db := newTestAdminHandlerFixture(t)
	key, err := db.InsertAPIKey(t.Context(), "archive fixture", "synthetic-diagnostic-api-key")
	if err != nil {
		t.Fatal(err)
	}
	insert := func(body []byte) int64 {
		t.Helper()
		id, err := db.InsertPromptRequest(t.Context(), database.PromptRequestBody{PromptRequestRecord: database.PromptRequestRecord{CreatedAt: time.Now().UTC(), Endpoint: "/responses", Transport: "http"}, APIKeyID: key, Body: body, ContentType: "application/json"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	input := []byte(" { \"input\": \"" + strings.Repeat("对话", 200000) + "\",\n \"test_field\": \"abc\" }\r\n")
	id := insert(input)
	other := insert([]byte("second"))
	sent := []byte{0xff, 0xfe, 0, 1, 2, 3}
	errorBody := []byte("{\n  \"error\":{\"message\":\"full error\",\"extra\":[5,7],\"other\":true}\n}\n")
	sd, err := db.SavePromptDiagnosticBody(t.Context(), id, "submitted", sent)
	if err != nil {
		t.Fatal(err)
	}
	ed, err := db.SavePromptDiagnosticBody(t.Context(), id, "error_raw", errorBody)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	h.RegisterRoutes(router)
	get := func(id int64, query, key string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest("GET", fmt.Sprintf("/api/admin/prompt-filter/requests/%d/diagnostic-input%s", id, query), nil)
		req.Header.Set("X-Admin-Key", key)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status %d, want %d; cache %q", w.Code, status, w.Header().Get("Cache-Control"))
		}
		if status != 200 {
			return nil
		}
		var view promptRequestDiagnosticInput
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.Truncated {
			t.Fatal("invalid or clipped response", err)
		}
		if view.Encoding == "base64" {
			b, err := base64.StdEncoding.DecodeString(view.Text)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		if view.Encoding != "utf-8" {
			t.Fatal(view.Encoding)
		}
		return []byte(view.Text)
	}
	for _, tc := range []struct {
		query string
		want  []byte
	}{{"", input}, {"?part=submitted&digest=" + sd, sent}, {"?part=error_raw&digest=" + ed, errorBody}} {
		if !bytes.Equal(get(id, tc.query, "admin-secret", 200), tc.want) {
			t.Fatalf("archive bytes changed: %s", tc.query)
		}
	}
	get(id, "", "", 401)
	get(id, "?part=error_raw&digest=oops", "admin-secret", 400)
	get(other, "?part=error_raw&digest="+ed, "admin-secret", 404)
	if _, err := db.SetPromptRequestExcludedKeys(t.Context(), []int64{key}); err != nil {
		t.Fatal(err)
	}
	get(id, "", "admin-secret", 404)
	get(id, "?part=submitted&digest="+sd, "admin-secret", 404)
}
