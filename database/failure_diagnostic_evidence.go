package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// FailureDiagnosticPart is an immutable, content-addressed submitted or error body.
// Load is optional and is called only if Body is nil, one part at a time during
// publication; it must return the complete bytes for Digest.
type FailureDiagnosticPart struct {
	Part   string
	Digest string
	Body   []byte
	Load   func() ([]byte, error)
}

// IsFailureDiagnosticCaptureID recognizes the canonical form used for standalone receipts.
func IsFailureDiagnosticCaptureID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func (db *DB) ensureFailureDiagnosticEvidence(ctx context.Context) error {
	blob := "BYTEA"
	if db.isSQLite() {
		blob = "BLOB"
	}
	// Only the ingress row owns capture metadata and visibility; each part
	// has its own blob so readers never need to fetch unrelated bytes.
	if _, err := db.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS failure_diagnostic_evidence (
		capture_id TEXT NOT NULL, part TEXT NOT NULL, digest TEXT NOT NULL, body `+blob+` NOT NULL,
		api_key_id BIGINT NOT NULL DEFAULT 0, created_at_us BIGINT NOT NULL DEFAULT 0,
		recording_hidden BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (capture_id, part, digest),
		CHECK ((part='ingress' AND digest='') OR (part IN ('submitted','error_raw') AND LENGTH(digest)=64))
	)`); err != nil {
		return err
	}
	if _, err := db.conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_failure_diagnostic_expiry
		ON failure_diagnostic_evidence (created_at_us, capture_id) WHERE part='ingress'`); err != nil {
		return err
	}
	_, err := db.conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_failure_diagnostic_visible_key
		ON failure_diagnostic_evidence (api_key_id) WHERE part='ingress' AND recording_hidden=FALSE`)
	return err
}

// SaveFailureDiagnostic publishes evidence only after the caller decides the
// request failed. Numeric records already own their ingress; UUID receipts are
// kept entirely outside Prompt history and trace export.
func (db *DB) SaveFailureDiagnostic(ctx context.Context, captureID string, fullRecordID, apiKeyID int64, created time.Time, ingress []byte, parts []FailureDiagnosticPart) error {
	if fullRecordID < 0 || apiKeyID < 0 || (fullRecordID == 0 && !IsFailureDiagnosticCaptureID(captureID)) {
		return errors.New("invalid failure diagnostic receipt")
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.lockPromptRequestRecording(ctx, tx, apiKeyID); err != nil {
			return err
		}
		if fullRecordID > 0 {
			// Lock against hiding or purging the row until every part commits.
			// A supplied key must match the archive so its later exclusion can
			// also hide all of these parts.
			query := `SELECT r.id FROM prompt_request_visible_records r WHERE r.id=$1
				AND (CAST($2 AS BIGINT)=0 OR r.chat_key_id=$2)
				AND NOT EXISTS (SELECT 1 FROM api_keys k WHERE k.id=r.chat_key_id AND k.prompt_request_excluded=TRUE)`
			if !db.isSQLite() {
				query += ` FOR NO KEY UPDATE OF r`
			}
			var id int64
			if err := tx.QueryRowContext(ctx, query, fullRecordID, apiKeyID).Scan(&id); err != nil {
				return err
			}
			return insertFailureDiagnosticParts(ctx, tx, `INSERT INTO prompt_diagnostic_bodies (request_id,part,digest,body)
				VALUES ($1,$2,$3,$4) ON CONFLICT (request_id,part,digest) DO NOTHING`, id, parts)
		}

		excluded, err := promptDiagnosticKeyExcluded(ctx, tx, apiKeyID)
		if err != nil {
			return err
		}
		if excluded {
			return sql.ErrNoRows
		}
		if ingress == nil {
			ingress = []byte{}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO failure_diagnostic_evidence (capture_id,part,digest,body,api_key_id,created_at_us)
			VALUES ($1,'ingress','',$2,$3,$4) ON CONFLICT (capture_id,part,digest) DO NOTHING`, captureID, ingress, apiKeyID, created.UnixMicro())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM failure_diagnostic_evidence e
				WHERE e.capture_id=$1 AND e.part=$2 AND e.digest=$3 AND `+failureDiagnosticVisible,
				captureID, "ingress", "", time.Now().UnixMicro(), DefaultPromptRequestRetentionDays).Scan(&one); err != nil {
				return err
			}
			return errors.New("failure diagnostic receipt already published")
		}
		return insertFailureDiagnosticParts(ctx, tx, `INSERT INTO failure_diagnostic_evidence (capture_id,part,digest,body)
			VALUES ($1,$2,$3,$4) ON CONFLICT (capture_id,part,digest) DO NOTHING`, captureID, parts)
	})
}

func insertFailureDiagnosticParts(ctx context.Context, tx *sql.Tx, query string, id any, parts []FailureDiagnosticPart) error {
	for _, p := range parts {
		if !isPromptDiagnosticPart(p.Part) {
			return errors.New("invalid failure diagnostic part")
		}
		body := p.Body
		if body == nil {
			if p.Load == nil {
				return errors.New("missing failure diagnostic body")
			}
			var err error
			body, err = p.Load()
			if err != nil {
				return err
			}
			if body == nil {
				body = []byte{}
			}
		}
		if promptDiagnosticDigest(body) != p.Digest {
			return errors.New("invalid failure diagnostic body or digest")
		}
		if _, err := tx.ExecContext(ctx, query, id, p.Part, p.Digest, body); err != nil {
			return err
		}
	}
	return nil
}

// Use the current retention setting in the same snapshot as the body read.
// Epoch microseconds keep the cutoff comparison identical across both engines.
const failureDiagnosticVisible = `e.recording_hidden=FALSE
	AND e.created_at_us >= CAST($4 AS BIGINT) - CAST(COALESCE(` + promptRequestStoredRetention + `, $5) AS BIGINT)*86400000000
	AND NOT EXISTS (SELECT 1 FROM api_keys k WHERE k.id=e.api_key_id AND k.prompt_request_excluded=TRUE)`

// FailureDiagnosticBody reads one standalone receipt part; ingress has no URL digest.
func (db *DB) FailureDiagnosticBody(ctx context.Context, captureID, part, digest string) ([]byte, error) {
	if !IsFailureDiagnosticCaptureID(captureID) || (part == "ingress" && digest != "") ||
		(part != "ingress" && (!isPromptDiagnosticPart(part) || len(digest) != 64)) {
		return nil, sql.ErrNoRows
	}
	var body []byte
	err := db.conn.QueryRowContext(ctx, `SELECT b.body FROM failure_diagnostic_evidence b
		JOIN failure_diagnostic_evidence e ON e.capture_id=b.capture_id AND e.part='ingress' AND e.digest=''
		WHERE b.capture_id=$1 AND b.part=$2 AND b.digest=$3 AND `+failureDiagnosticVisible,
		captureID, part, digest, time.Now().UnixMicro(), DefaultPromptRequestRetentionDays).Scan(&body)
	if err == nil && part != "ingress" && promptDiagnosticDigest(body) != digest {
		return nil, sql.ErrNoRows
	}
	return body, err
}

func (db *DB) purgeFailureDiagnosticEvidence(ctx context.Context, cutoff time.Time, days int) error {
	const batchSize = 100
	for {
		var deleted int64
		err := db.withSQLiteWriteLock(ctx, func() error {
			// Delete whole receipts, with a bounded number of captures per batch.
			res, err := db.conn.ExecContext(ctx, `DELETE FROM failure_diagnostic_evidence WHERE capture_id IN
				(SELECT capture_id FROM failure_diagnostic_evidence WHERE part='ingress' AND created_at_us < $1
				 ORDER BY created_at_us,capture_id LIMIT $2)
				AND $3 = COALESCE(`+promptRequestStoredRetention+`, $4)`,
				cutoff.UnixMicro(), batchSize, days, DefaultPromptRequestRetentionDays)
			if err != nil {
				return err
			}
			deleted, err = res.RowsAffected()
			return err
		})
		if err != nil || deleted < batchSize {
			return err
		}
	}
}
