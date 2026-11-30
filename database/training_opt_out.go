package database

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// TrainingOptOutReceipt records upstream evidence, not the current ChatGPT setting.
type TrainingOptOutReceipt struct {
	Status       string `json:"status"`
	ObservedAtMS int64  `json:"observed_at_ms"`
}

func (db *DB) ensureTrainingOptOutSchema(ctx context.Context) error {
	_, err := db.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS account_training_opt_out_receipts (
		account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
		credential_generation BIGINT NOT NULL,
		status TEXT NOT NULL CHECK (status IN ('confirmed', 'submitted')),
		observed_at_ms BIGINT NOT NULL
	)`)
	return err
}

func (db *DB) SaveTrainingOptOutReceipt(ctx context.Context, id, generation int64, receipt TrainingOptOutReceipt) (bool, error) {
	if receipt.Status != "confirmed" && receipt.Status != "submitted" {
		return false, errors.New("invalid training opt-out receipt")
	}
	result, err := db.conn.ExecContext(ctx, `INSERT INTO account_training_opt_out_receipts
		(account_id, credential_generation, status, observed_at_ms)
		SELECT id, credential_generation, $1, $2 FROM accounts
		WHERE id = $3 AND credential_generation = $4 AND status <> 'deleted' AND COALESCE(error_message, '') <> 'deleted'
		ON CONFLICT(account_id) DO UPDATE SET credential_generation = excluded.credential_generation,
		status = excluded.status, observed_at_ms = excluded.observed_at_ms
		WHERE account_training_opt_out_receipts.credential_generation < excluded.credential_generation
		   OR (account_training_opt_out_receipts.credential_generation = excluded.credential_generation
		       AND (account_training_opt_out_receipts.status = 'submitted' OR excluded.status = 'confirmed'))`,
		receipt.Status, receipt.ObservedAtMS, id, generation)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n > 0 || receipt.Status != "submitted" {
		return n > 0, err
	}
	// A weaker receipt need not overwrite a confirmation for the same identity.
	var confirmed bool
	err = db.conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_training_opt_out_receipts r
		JOIN accounts a ON a.id = r.account_id AND a.credential_generation = r.credential_generation
		WHERE r.account_id = $1 AND r.credential_generation = $2 AND r.status = 'confirmed'
		AND a.status <> 'deleted' AND COALESCE(a.error_message, '') <> 'deleted')`, id, generation).Scan(&confirmed)
	return confirmed, err
}

// AccountTrainingOptOutReceipts reads only the requested rows and filters out
// receipts for superseded credentials, including when a list snapshot is stale.
func (db *DB) AccountTrainingOptOutReceipts(ctx context.Context, accounts []*AccountRow) (map[int64]*TrainingOptOutReceipt, error) {
	generations := make(map[int64]int64)
	ids := make([]int64, 0, len(accounts))
	for _, account := range accounts {
		if account.Platform == "openai" && account.Type == "oauth" {
			ids = append(ids, account.ID)
			generations[account.ID] = account.CredentialGeneration
		}
	}
	receipts := make(map[int64]*TrainingOptOutReceipt)
	for batch := range slices.Chunk(ids, 500) {
		args := make([]any, 0, len(batch))
		placeholders := make([]string, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
		}
		rows, err := db.conn.QueryContext(ctx, `SELECT r.account_id, r.credential_generation, r.status, r.observed_at_ms
			FROM account_training_opt_out_receipts r JOIN accounts a ON a.id = r.account_id AND a.credential_generation = r.credential_generation
			WHERE a.status <> 'deleted' AND COALESCE(a.error_message, '') <> 'deleted' AND r.account_id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, generation int64
			var receipt TrainingOptOutReceipt
			if err := rows.Scan(&id, &generation, &receipt.Status, &receipt.ObservedAtMS); err != nil {
				rows.Close()
				return nil, err
			}
			if generation == generations[id] {
				receipts[id] = &receipt
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return receipts, nil
}
