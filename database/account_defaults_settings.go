package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
)

type AccountConcurrencyRule struct {
	Channel     string `json:"channel"`
	Plan        string `json:"plan"`
	Concurrency int    `json:"concurrency"`
}

type AccountDefaultsConfig struct {
	ConcurrencyRules      []AccountConcurrencyRule `json:"concurrency_rules"`
	DefaultTimezone       string                   `json:"default_timezone"`
	UseFixedProxyTimezone bool                     `json:"use_fixed_proxy_timezone"`
}

const selectAccountDefaultsConfig = `SELECT COALESCE(NULLIF(account_defaults_config, ''), '{}') FROM system_settings WHERE id = 1`
const autoUnbindDeactivatedProxyKey = "auto_unbind_deactivated_proxy_enabled"

func (db *DB) LoadAccountDefaultsConfig(ctx context.Context) (AccountDefaultsConfig, error) {
	cfg := AccountDefaultsConfig{}
	var raw string
	err := db.conn.QueryRowContext(ctx, selectAccountDefaultsConfig).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return AccountDefaultsConfig{}, err
	}
	return cfg, nil
}

func (db *DB) SaveAccountDefaultsConfig(ctx context.Context, cfg AccountDefaultsConfig) error {
	payload, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return db.patchAccountDefaultsConfig(ctx, payload)
}

// LoadAutoUnbindDeactivatedProxyEnabled defaults to true for older installations.
func (db *DB) LoadAutoUnbindDeactivatedProxyEnabled(ctx context.Context) (bool, error) {
	var raw string
	err := db.conn.QueryRowContext(ctx, selectAccountDefaultsConfig).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return false, err
	}
	var enabled *bool
	if value, ok := fields[autoUnbindDeactivatedProxyKey]; ok {
		if err := json.Unmarshal(value, &enabled); err != nil {
			return false, err
		}
	}
	return enabled == nil || *enabled, nil
}

func (db *DB) SaveAutoUnbindDeactivatedProxyEnabled(ctx context.Context, enabled bool) error {
	return db.patchAccountDefaultsConfig(ctx, []byte(`{"`+autoUnbindDeactivatedProxyKey+`":`+strconv.FormatBool(enabled)+`}`))
}

// Keep independent writers of the existing JSON column from replacing each other's keys.
func (db *DB) patchAccountDefaultsConfig(ctx context.Context, patch []byte) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO system_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
			return err
		}
		query := selectAccountDefaultsConfig
		if !db.isSQLite() {
			query += ` FOR UPDATE`
		}
		var raw string
		if err := tx.QueryRowContext(ctx, query).Scan(&raw); err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &fields); err != nil {
			fields = nil // Preserve the ability to repair malformed config by saving.
		}
		if err := json.Unmarshal(patch, &fields); err != nil {
			return err
		}
		payload, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE system_settings SET account_defaults_config = $1 WHERE id = 1`, string(payload))
		return err
	})
}
