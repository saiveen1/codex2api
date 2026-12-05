package proxy

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestPromptArchiveErrorLinksOnResponsesAlias(t *testing.T) {
	h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
	setPromptRequestScopeForTest(store, true, "full")
	r := gin.New()
	r.Use(RequestDiagnosticMiddleware(store, h.db), security.RequestSizeLimiter(1<<20))
	h.RegisterRoutes(r)
	for _, path := range []string{"/responses", "/v1/responses"} {
		// Missing model: a real local error before any upstream dispatch.
		body := `{"input":"private archive fixture ` + path + `","reasoning":{"effort":"minimal"},"tools":[{"type":"web_search"}]}`
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		if w.Code < 400 {
			t.Fatalf("%s did not fail: %d", path, w.Code)
		}
		h.db.FlushUsageLogs()
		rows, err := h.db.ListRecentUsageLogs(t.Context(), 4)
		if err != nil || len(rows) == 0 {
			t.Fatalf("missing usage row: %v", err)
		}
		row := rows[0]
		d := gjson.Parse(row.DiagnosticContext)
		if row.RequestID != w.Header().Get("X-Codex2API-Request-ID") || d.Get("prompt_archive.status").String() != "recorded" || strings.Contains(row.DiagnosticContext, "private archive fixture") {
			t.Fatal("error log did not preserve an isolated archive receipt")
		}
		recordID := d.Get("prompt_archive.record_id").Int()
		fault, err := h.db.PromptDiagnosticBody(t.Context(), recordID, "error_raw", d.Get("prompt_archive.error_digest").String())
		if err != nil || !bytes.Equal(fault, w.Body.Bytes()) {
			t.Fatalf("local response not archived exactly: %v", err)
		}
		record, err := h.db.GetPromptRequest(t.Context(), recordID)
		if err != nil || string(record.Body) != body || record.Endpoint != path {
			t.Fatalf("incorrect archive for %s: %v", path, err)
		}
	}
}

func TestPromptArchiveMatchesActualUpstreamExchange(t *testing.T) {
	fault := []byte("{\n \"error\":{\"type\":\"invalid_request_error\",\"message\":\"fixture error\",\"extra\":[1,2]}\n}")
	observed := make(chan []byte, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		observed <- b
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = w.Write(fault)
	}))
	defer upstream.Close()
	h, store, _ := setupLifecycleTestHandler(t, upstream.URL, auth.UpstreamOpenAIResponses, "gpt-5.5")
	setPromptRequestScopeForTest(store, true, "full")
	r := gin.New()
	r.Use(RequestDiagnosticMiddleware(store, h.db), security.RequestSizeLimiter(1<<20))
	h.RegisterRoutes(r)
	input := " {\"model\":\"gpt-5.5\",\"input\":\"actual private fixture\",\"reasoning\":{\"effort\":\"low\"}}\n"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/responses", strings.NewReader(input)))
	var sent []byte
	select {
	case sent = <-observed:
	default:
		t.Fatalf("fixture never reached upstream: %d", w.Code)
	}
	h.db.FlushUsageLogs()
	rows, err := h.db.ListRecentUsageLogs(t.Context(), 8)
	if err != nil || len(rows) == 0 {
		t.Fatal("missing error rows", err)
	}
	for _, row := range rows {
		d := gjson.Get(row.DiagnosticContext, "prompt_archive")
		id := d.Get("record_id").Int()
		if id == 0 {
			continue
		}
		ing, err := h.db.GetPromptRequest(t.Context(), id)
		if err != nil || string(ing.Body) != input {
			t.Fatal("ingress changed", err)
		}
		egress, err := h.db.PromptDiagnosticBody(t.Context(), id, "submitted", d.Get("submitted_digest").Str)
		if err != nil || !bytes.Equal(egress, sent) {
			continue
		}
		got, err := h.db.PromptDiagnosticBody(t.Context(), id, "error_raw", d.Get("error_digest").Str)
		if err == nil && bytes.Equal(got, fault) {
			return
		}
	}
	t.Fatalf("no single failed row resolved all three matching bodies (%d rows)", len(rows))
}

func TestPromptArchiveDispositionAndPrivateError(t *testing.T) {
	h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/responses", nil)
	body := []byte(`{"input":"hello"}`)
	check := func(want string) int64 {
		t.Helper()
		row := &database.UsageLogInput{StatusCode: 400}
		attachPromptArchive(c, row)
		p := gjson.Get(row.DiagnosticContext, "prompt_archive")
		if p.Get("status").String() != want {
			t.Fatalf("receipt %s, want %s", p.Raw, want)
		}
		return p.Get("record_id").Int()
	}
	check("not_reached")
	setPromptRequestScopeForTest(store, false, "full")
	if h.preparePromptArchive(c, body) {
		t.Fatal("inspection off captured")
	}
	check("inspection_off")
	setPromptRequestScopeForTest(store, true, "snippets")
	if h.preparePromptArchive(c, body) {
		t.Fatal("limited scope captured")
	}
	check("scope_limited")
	setPromptRequestScopeForTest(store, true, "full")
	if h.preparePromptArchive(c, nil) {
		t.Fatal("missing bytes captured")
	}
	check("body_unavailable")
	id, err := h.db.InsertAPIKey(t.Context(), "archive-test", "synthetic-key-for-archive")
	if err != nil {
		t.Fatal(err)
	}
	c.Set(contextAPIKeyID, id)
	if _, err := h.db.SetPromptRequestExcludedKeys(t.Context(), []int64{id}); err != nil {
		t.Fatal(err)
	}
	h.beginPromptRequest(c, body, "application/json", "http")(400)
	check("key_excluded")
	if _, err := h.db.SetPromptRequestExcludedKeys(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	finish := h.beginPromptRequest(c, body, "application/json", "http")
	recordID := check("recorded")
	errorBody := []byte(`{"error":{"code":"invalid_request_error","message":"synthetic upstream detail"}}`)
	e := summarizeDiagnosticError(errorBody)
	rememberPromptUpstreamError(c.Request.Context(), &e, errorBody)
	if _, err := h.db.PromptDiagnosticBody(t.Context(), recordID, "error_raw", e.ArchiveDigest); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("attempt was published before final failure", err)
	}
	large := append(bytes.Repeat([]byte("x"), maxUpstreamErrorBodyBytes+24), []byte("UNMODIFIED TAIL\x00")...)
	prefix, err := readUpstreamErrorBody(c.Request.Context(), bytes.NewReader(large))
	if err != nil || len(prefix) != maxUpstreamErrorBodyBytes {
		t.Fatal("changed retry classification input", err)
	}
	largeEvidence := summarizeDiagnosticError(prefix)
	rememberPromptUpstreamError(c.Request.Context(), &largeEvidence, prefix)
	finish(400)
	finishFailureArchive(c, true)
	if got, err := h.db.PromptDiagnosticBody(t.Context(), recordID, "error_raw", e.ArchiveDigest); err != nil || !bytes.Equal(got, errorBody) {
		t.Fatalf("private evidence changed: %v", err)
	}
	if got, err := h.db.PromptDiagnosticBody(t.Context(), recordID, "error_raw", largeEvidence.ArchiveDigest); err != nil || !bytes.Equal(got, large) {
		t.Fatal("upstream error tail was not preserved", err)
	}
	if record2, err := h.db.PromptDiagnosticBody(t.Context(), recordID+1, "error_raw", largeEvidence.ArchiveDigest); !errors.Is(err, sql.ErrNoRows) || len(record2) > 0 {
		t.Fatal("cross request lookup")
	}
	response, err := h.db.GetPromptRequestResponse(t.Context(), recordID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(response)
	if strings.Contains(string(raw), "synthetic upstream detail") {
		t.Fatal("private error reached replay/export")
	}
	if _, err := h.db.SetPromptRequestExcludedKeys(t.Context(), []int64{id}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.PromptDiagnosticBody(t.Context(), recordID, "error_raw", e.ArchiveDigest); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("hidden record disclosed")
	}
	// Force a write error without closing the fixture's shared database.
	closedDB, err := database.New("sqlite", filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := closedDB.Close(); err != nil {
		t.Fatal(err)
	}
	(&Handler{db: closedDB}).beginPromptRequest(c, body, "application/json", "http")(400)
	if check("write_failed") != 0 {
		t.Fatal("failed write retained an old record ID")
	}
}
