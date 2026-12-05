package database

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestFailureDiagnosticEvidence(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := newFailureDiagnosticTestDB(t, driver)
			t.Run("publication", func(t *testing.T) { testFailureDiagnosticPublication(t, db) })
			t.Run("retention", func(t *testing.T) { testFailureDiagnosticRetention(t, db) })
		})
	}
}

func newFailureDiagnosticTestDB(t *testing.T, driver string) *DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "failure-evidence.sqlite")
	var schema string
	if driver == "postgres" {
		original := os.Getenv("CODEX2API_TEST_POSTGRES_DSN")
		if original == "" {
			t.Skip("CODEX2API_TEST_POSTGRES_DSN is not set")
		}
		cfg, err := pgx.ParseConfig(original)
		if err != nil {
			t.Fatal(err)
		}
		schema = "failure_evidence_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		cfg.RuntimeParams["search_path"] = schema + ",public"
		dsn = stdlib.RegisterConnConfig(cfg)
		t.Cleanup(func() {
			stdlib.UnregisterConnConfig(dsn)
			cleanup, err := sql.Open("pgx", original)
			if err != nil {
				t.Error(err)
				return
			}
			defer cleanup.Close()
			if _, err := cleanup.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quotePostgresIdent(schema)+" CASCADE"); err != nil {
				t.Error(err)
			}
		})
	}
	db, err := New(driver, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func testFailureDiagnosticPublication(t *testing.T, db *DB) {
	ctx := t.Context()
	now := time.Now().UTC()
	key, err := db.InsertAPIKey(ctx, "fixture key", "failure-evidence-fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	fullIngress := []byte(" {\"input\":\"numeric\"} \r\n")
	fullID, err := db.InsertPromptRequest(ctx, PromptRequestBody{
		PromptRequestRecord: PromptRequestRecord{CreatedAt: now, Endpoint: "/responses", Transport: "http"},
		APIKeyID:            key, Body: fullIngress,
	})
	if err != nil || fullID <= 0 {
		t.Fatalf("insert numeric: %d, %v", fullID, err)
	}
	old := []byte("preserve old numeric evidence")
	oldDigest, err := db.SavePromptDiagnosticBody(ctx, fullID, "submitted", old)
	if err != nil {
		t.Fatal(err)
	}
	capture, fullCapture := uuid.NewString(), uuid.NewString()
	ingress, submitted, raw := []byte{0xff, 0, 7}, []byte("  submitted\r\n"), []byte{0xfe, 10}
	parts := []FailureDiagnosticPart{
		{Part: "submitted", Digest: promptDiagnosticDigest(submitted), Body: submitted, Load: func() ([]byte, error) {
			t.Fatal("loader used in place of a non-nil Body")
			return nil, nil
		}},
		{Part: "error_raw", Digest: promptDiagnosticDigest(raw), Load: func() ([]byte, error) { return raw, nil }},
	}
	assertMissing := func(err error) {
		t.Helper()
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("want sql.ErrNoRows, got %v", err)
		}
	}
	assertBytes := func(got, want []byte, err error) {
		t.Helper()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("body = %q, want %q; error %v", got, want, err)
		}
	}
	mustExec := func(q string) {
		t.Helper()
		if _, err := db.conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// Fail a real write after ingress and at least one earlier part have been inserted.
	trigger := ` WHEN NEW.part='error_raw' BEGIN SELECT RAISE(ABORT, 'injected diagnostic write failure'); END`
	if !db.isSQLite() {
		mustExec(`CREATE FUNCTION reject_failure_part() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'injected diagnostic write failure'; END; $$`)
		trigger = ` FOR EACH ROW WHEN (NEW.part='error_raw') EXECUTE FUNCTION reject_failure_part()`
	}
	for _, table := range []string{"failure_diagnostic_evidence", "prompt_diagnostic_bodies"} {
		mustExec(`CREATE TRIGGER reject_` + table + ` BEFORE INSERT ON ` + table + trigger)
	}
	for _, target := range []struct {
		capture string
		full    int64
	}{{capture, 0}, {fullCapture, fullID}} {
		if err := db.SaveFailureDiagnostic(ctx, target.capture, target.full, key, now, ingress, parts); err == nil || !strings.Contains(err.Error(), "injected diagnostic write failure") {
			t.Fatalf("expected write fault for %d: %v", target.full, err)
		}
	}
	var count int
	if err := db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM failure_diagnostic_evidence WHERE capture_id=$1`, capture).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed receipt left %d rows: %v", count, err)
	}
	_, err = db.PromptDiagnosticBody(ctx, fullID, parts[0].Part, parts[0].Digest)
	assertMissing(err)
	stored, err := db.GetPromptRequest(ctx, fullID)
	assertBytes(stored.Body, fullIngress, err)
	got, err := db.PromptDiagnosticBody(ctx, fullID, "submitted", oldDigest)
	assertBytes(got, old, err)
	if db.isSQLite() {
		mustExec(`DROP TRIGGER reject_failure_diagnostic_evidence`)
		mustExec(`DROP TRIGGER reject_prompt_diagnostic_bodies`)
	} else {
		mustExec(`DROP FUNCTION reject_failure_part() CASCADE`)
	}

	bad := append([]FailureDiagnosticPart(nil), parts...)
	loadErr := errors.New("injected spool read failure")
	bad[1].Load = func() ([]byte, error) { return nil, loadErr }
	if err := db.SaveFailureDiagnostic(ctx, capture, 0, key, now, ingress, bad); !errors.Is(err, loadErr) {
		t.Fatalf("missing spool read failure: %v", err)
	}
	_, err = db.FailureDiagnosticBody(ctx, capture, "ingress", "")
	assertMissing(err)
	bad[1] = parts[1]
	bad[1].Digest = parts[0].Digest
	if err := db.SaveFailureDiagnostic(ctx, capture, 0, key, now, ingress, bad); err == nil {
		t.Fatal("digest mismatch published evidence")
	}
	_, err = db.FailureDiagnosticBody(ctx, capture, "ingress", "")
	assertMissing(err)
	if err := db.SaveFailureDiagnostic(ctx, capture, 0, key, now, ingress, parts); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveFailureDiagnostic(ctx, fullCapture, fullID, key, now, ingress, parts); err != nil {
		t.Fatal(err)
	}
	stored, err = db.GetStoredPromptRequest(ctx, fullID)
	assertBytes(stored.Body, fullIngress, err)
	_, err = db.FailureDiagnosticBody(ctx, fullCapture, "ingress", "")
	assertMissing(err)
	if err := db.SaveFailureDiagnostic(ctx, capture, 0, key, now, []byte("replacement"), nil); err == nil {
		t.Fatal("duplicate UUID replaced a receipt")
	}
	got, err = db.FailureDiagnosticBody(ctx, capture, "ingress", "")
	assertBytes(got, ingress, err)
	got, err = db.FailureDiagnosticBody(ctx, capture, parts[1].Part, parts[1].Digest)
	assertBytes(got, raw, err)
	got, err = db.PromptDiagnosticBody(ctx, fullID, parts[0].Part, parts[0].Digest)
	assertBytes(got, submitted, err)
	_, err = db.FailureDiagnosticBody(ctx, capture, parts[1].Part, parts[0].Digest)
	assertMissing(err)
	rows, err := db.ListPromptRequests(ctx, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != fullID {
		t.Fatalf("failure-only receipt entered Prompt history: %v, %v", rows, err)
	}
	if err := db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM prompt_request_trace_exports`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failure diagnostic publication created %d export jobs: %v", count, err)
	}

	if _, err := db.SetPromptRequestExcludedKeys(ctx, []int64{key}); err != nil {
		t.Fatal(err)
	}
	if excluded, err := db.PromptDiagnosticKeyExcluded(ctx, key); err != nil || !excluded {
		t.Fatalf("preflight exclusion = %v, %v", excluded, err)
	}
	assertMissing(db.SaveFailureDiagnostic(ctx, uuid.NewString(), 0, key, now, nil, parts))
	assertMissing(db.SaveFailureDiagnostic(ctx, fullCapture, fullID, key, now, nil, parts))
	for _, excluded := range []bool{true, false} {
		if !excluded {
			if _, err := db.SetPromptRequestExcludedKeys(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
		_, err = db.FailureDiagnosticBody(ctx, capture, "ingress", "")
		assertMissing(err)
		_, err = db.FailureDiagnosticBody(ctx, capture, parts[1].Part, parts[1].Digest)
		assertMissing(err)
		_, err = db.PromptDiagnosticBody(ctx, fullID, parts[1].Part, parts[1].Digest)
		assertMissing(err)
	}
	assertMissing(db.SaveFailureDiagnostic(ctx, capture, 0, key, now, ingress, parts))
	assertMissing(db.SaveFailureDiagnostic(ctx, fullCapture, fullID, key, now, ingress, parts))
	fresh := uuid.NewString()
	empty := FailureDiagnosticPart{Part: "error_raw", Digest: promptDiagnosticDigest(nil), Load: func() ([]byte, error) { return nil, nil }}
	if err := db.SaveFailureDiagnostic(ctx, fresh, 0, key, now, nil, []FailureDiagnosticPart{empty}); err != nil {
		t.Fatalf("unexcluded key cannot publish a new receipt: %v", err)
	}
	got, err = db.FailureDiagnosticBody(ctx, fresh, empty.Part, empty.Digest)
	assertBytes(got, nil, err)
	stored, err = db.GetStoredPromptRequest(ctx, fullID)
	assertBytes(stored.Body, fullIngress, err)
}

func testFailureDiagnosticRetention(t *testing.T, db *DB) {
	ctx := t.Context()
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	body := []byte("body")
	part := FailureDiagnosticPart{Part: "submitted", Digest: promptDiagnosticDigest(body), Body: body}
	fresh, expired := uuid.NewString(), uuid.NewString()
	for i := 0; i <= 100; i++ {
		id := expired
		if i > 0 {
			id = uuid.NewString()
		}
		if err := db.SaveFailureDiagnostic(ctx, id, 0, 0, old, body, []FailureDiagnosticPart{part}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SaveFailureDiagnostic(ctx, fresh, 0, 0, now, body, []FailureDiagnosticPart{part}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPromptRequestRetentionDays(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FailureDiagnosticBody(ctx, expired, part.Part, part.Digest); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired evidence served before the sweep: %v", err)
	}
	if err := db.PurgeExpiredPromptRequests(ctx, now); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM failure_diagnostic_evidence
		WHERE (part='ingress' AND created_at_us=$1) OR (part<>'ingress' AND capture_id NOT IN
			(SELECT capture_id FROM failure_diagnostic_evidence WHERE part='ingress'))`, old.UnixMicro()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("purge left %d expired or detached rows: %v", count, err)
	}
	if got, err := db.FailureDiagnosticBody(ctx, fresh, part.Part, part.Digest); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("fresh part lost: %q, %v", got, err)
	}
}
