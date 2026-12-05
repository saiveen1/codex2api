package database

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPromptDiagnosticBodyRetentionAndDedup(t *testing.T) {
	driver, dsn := "sqlite", filepath.Join(t.TempDir(), "archive.sqlite")
	if pg := os.Getenv("CODEX2API_TEST_POSTGRES_DSN"); pg != "" {
		driver, dsn = "postgres", pg
	}
	db, err := New(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.InsertPromptRequest(t.Context(), PromptRequestBody{PromptRequestRecord: PromptRequestRecord{CreatedAt: time.Now().UTC(), Endpoint: "/responses", Transport: "http"}, Body: []byte(`{"input":"before\u0000after"}`)})
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte{0, 255, 2}
	digest, err := db.SavePromptDiagnosticBody(t.Context(), id, "submitted", raw)
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := db.SavePromptDiagnosticBody(t.Context(), id, "submitted", raw)
	if err != nil || repeat != digest {
		t.Fatal("dedup", err)
	}
	got, err := db.PromptDiagnosticBody(t.Context(), id, "submitted", digest)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("binary changed", err)
	}
	if _, err := db.PromptDiagnosticBody(t.Context(), id, "error_raw", digest); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("wrong part was readable", err)
	}
	if _, err := db.conn.ExecContext(t.Context(), `DELETE FROM prompt_request_records WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM prompt_diagnostic_bodies WHERE request_id=$1`, id).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("retention left detached bodies", remaining, err)
	}
}
