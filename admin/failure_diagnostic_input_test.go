package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

func TestFailureDiagnosticInputUUID(t *testing.T) {
	h, db, dbPath := newTestAdminHandlerFixtureWithPath(t)
	ctx := t.Context()
	key, err := db.InsertAPIKey(ctx, "failure archive fixture", "synthetic-failure-diagnostic-key")
	if err != nil {
		t.Fatal(err)
	}
	const capture = "032e432f-0768-4525-baab-c1f1dd8001b4"
	const missing = "032e432f-0768-4525-baab-c1f1dd8001b5"
	const expired = "032e432f-0768-4525-baab-c1f1dd8001b6"
	now := time.Now().UTC()
	ingress := []byte(" { \"input\": \"对话\" }\r\n\x00")
	raw := []byte{0xff, 0xfe, 0, 10}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	parts := []database.FailureDiagnosticPart{{Part: "error_raw", Digest: digest, Body: raw}}
	if err := db.SaveFailureDiagnostic(ctx, capture, 0, key, now, ingress, parts); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveFailureDiagnostic(ctx, expired, 0, key, now.Add(-48*time.Hour), ingress, parts); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPromptRequestRetentionDays(ctx, 1); err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	h.RegisterRoutes(router)
	get := func(id, query, adminKey string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/prompt-filter/requests/"+id+"/diagnostic-input"+query, nil)
		req.Header.Set("X-Admin-Key", adminKey)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status = %d, want %d; cache = %q; response = %s", w.Code, status, w.Header().Get("Cache-Control"), w.Body.String())
		}
		return w
	}
	const adminKey = "admin-secret"
	rawQuery := "?part=error_raw&digest=" + digest
	get(capture, "", "", http.StatusUnauthorized)
	get(missing, "", adminKey, http.StatusNotFound)
	get(expired, "", adminKey, http.StatusNotFound)
	get(expired, rawQuery, adminKey, http.StatusNotFound)
	get(strings.ToUpper(capture), "", adminKey, http.StatusBadRequest)
	get(strings.ReplaceAll(capture, "-", ""), "", adminKey, http.StatusBadRequest)
	get(capture, "?part=ingress&digest=", adminKey, http.StatusBadRequest)
	get(capture, "?part=submitted&digest="+digest, adminKey, http.StatusNotFound)
	get(capture, "?part=error_raw&digest="+strings.Repeat("0", 64), adminKey, http.StatusNotFound)

	for _, tc := range []struct {
		query, encoding string
		want            []byte
	}{{"", "utf-8", ingress}, {"?part=ingress", "utf-8", ingress}, {rawQuery, "base64", raw}} {
		w := get(capture, tc.query, adminKey, http.StatusOK)
		var view promptRequestDiagnosticInput
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.Truncated || view.Encoding != tc.encoding {
			t.Fatalf("wrong archive response: %+v, %v", view, err)
		}
		got := []byte(view.Text)
		if view.Encoding == "base64" {
			got, err = base64.StdEncoding.DecodeString(view.Text)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("archive bytes changed for %s: %q", tc.query, got)
		}
	}
	if _, err := db.SetPromptRequestExcludedKeys(ctx, []int64{key}); err != nil {
		t.Fatal(err)
	}
	get(capture, rawQuery, adminKey, http.StatusNotFound)
	if _, err := db.SetPromptRequestExcludedKeys(ctx, nil); err != nil {
		t.Fatal(err)
	}
	get(capture, "", adminKey, http.StatusNotFound)
	get(capture, rawQuery, adminKey, http.StatusNotFound)

	execAdminOutputGuardTestSQLite(t, dbPath, `DROP TABLE failure_diagnostic_evidence`)
	w := get(capture, "", adminKey, http.StatusInternalServerError)
	var view errorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.Error != "Could not read archived body" {
		t.Fatalf("database read failure was not sanitized: %q, %v", w.Body.String(), err)
	}
}
