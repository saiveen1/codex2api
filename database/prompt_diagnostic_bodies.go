package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
)

// Bodies follow exactly the archive's visibility and retention. A retry may
// point to identical bytes, but no lookup can cross an archive boundary.
func (db *DB) ensurePromptDiagnosticBodies(ctx context.Context) error {
	blob := "BYTEA"
	if db.isSQLite() {
		blob = "BLOB"
	}
	_, err := db.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS prompt_diagnostic_bodies (
		request_id BIGINT NOT NULL REFERENCES prompt_request_records(id) ON DELETE CASCADE,
		part TEXT NOT NULL, digest TEXT NOT NULL, body `+blob+` NOT NULL,
		PRIMARY KEY (request_id, part, digest)
	)`)
	if err == nil && db.isSQLite() {
		_, err = db.conn.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS delete_prompt_diagnostic_bodies
			AFTER DELETE ON prompt_request_records BEGIN DELETE FROM prompt_diagnostic_bodies WHERE request_id=OLD.id; END`)
	}
	return err
}

func isPromptDiagnosticPart(part string) bool {
	return part == "submitted" || part == "error_raw"
}

func promptDiagnosticDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func (db *DB) SavePromptDiagnosticBody(ctx context.Context, id int64, part string, body []byte) (string, error) {
	if id <= 0 || !isPromptDiagnosticPart(part) || body == nil {
		return "", errors.New("invalid prompt archive part")
	}
	digest := promptDiagnosticDigest(body)
	err := db.withSQLiteWriteLock(ctx, func() error {
		res, err := db.conn.ExecContext(ctx, `INSERT INTO prompt_diagnostic_bodies (request_id,part,digest,body)
			SELECT id,$2,$3,$4 FROM prompt_request_visible_records WHERE id=$1
			ON CONFLICT (request_id,part,digest) DO NOTHING`, id, part, digest, body)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 0 {
			return err
		}
		// An invisible/expired record and an identical retry both insert no rows.
		var one int
		return db.conn.QueryRowContext(ctx, `SELECT 1 FROM prompt_diagnostic_bodies b JOIN prompt_request_visible_records r ON r.id=b.request_id
			WHERE b.request_id=$1 AND b.part=$2 AND b.digest=$3`, id, part, digest).Scan(&one)
	})
	if err != nil {
		return "", err
	}
	return digest, nil
}

func (db *DB) PromptDiagnosticBody(ctx context.Context, id int64, part, digest string) ([]byte, error) {
	if !isPromptDiagnosticPart(part) {
		return nil, sql.ErrNoRows
	}
	var body []byte
	err := db.conn.QueryRowContext(ctx, `SELECT b.body FROM prompt_diagnostic_bodies b
		JOIN prompt_request_visible_records r ON r.id=b.request_id WHERE b.request_id=$1 AND b.part=$2 AND b.digest=$3
		AND NOT EXISTS (SELECT 1 FROM api_keys k WHERE k.id=r.chat_key_id AND k.prompt_request_excluded=TRUE)`, id, part, digest).Scan(&body)
	if err == nil && promptDiagnosticDigest(body) != digest {
		return nil, sql.ErrNoRows
	}
	return body, err
}
