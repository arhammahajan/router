package telemetry

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS requests (
	id                 TEXT PRIMARY KEY,
	ts                 INTEGER NOT NULL,
	model              TEXT NOT NULL,
	requested_model    TEXT NOT NULL DEFAULT '',
	provider           TEXT NOT NULL,
	provider_kind      TEXT NOT NULL DEFAULT '',
	account_id         TEXT NOT NULL DEFAULT '',
	ingress            TEXT NOT NULL,
	upstream           TEXT NOT NULL,
	endpoint           TEXT NOT NULL DEFAULT '',
	transport          TEXT NOT NULL DEFAULT 'http',
	stream             INTEGER NOT NULL DEFAULT 0,
	status             INTEGER NOT NULL,
	error_class        TEXT NOT NULL DEFAULT '',
	error_detail       TEXT NOT NULL DEFAULT '',
	retries            INTEGER NOT NULL DEFAULT 0,
	retried_on         TEXT NOT NULL DEFAULT '',
	attempt_count      INTEGER NOT NULL DEFAULT 1,
	fallback_from      TEXT NOT NULL DEFAULT '',
	fallback_chain     TEXT NOT NULL DEFAULT '',
	api_key_id         TEXT NOT NULL DEFAULT '',
	api_key_label      TEXT NOT NULL DEFAULT '',
	client_name        TEXT NOT NULL DEFAULT '',
	effort             TEXT NOT NULL DEFAULT '',
	service_tier       TEXT NOT NULL DEFAULT '',
	params_applied     TEXT NOT NULL DEFAULT '',
	matched_rule       TEXT NOT NULL DEFAULT '',
	prompt_cache_hint  TEXT NOT NULL DEFAULT '',
	session_key        TEXT NOT NULL DEFAULT '',
	session_source     TEXT NOT NULL DEFAULT '',
	routing_ms         INTEGER NOT NULL DEFAULT 0,
	connect_ms         INTEGER NOT NULL DEFAULT 0,
	ttft_ms            INTEGER NOT NULL DEFAULT 0,
	duration_ms        INTEGER NOT NULL DEFAULT 0,
	input_tokens          INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens    INTEGER NOT NULL DEFAULT 0,
	cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens         INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens      INTEGER NOT NULL DEFAULT 0,
	cost_usd              REAL NOT NULL DEFAULT 0.0
);
CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests(ts DESC);
CREATE INDEX IF NOT EXISTS idx_requests_provider_ts ON requests(provider, ts DESC);
CREATE INDEX IF NOT EXISTS idx_requests_model_ts ON requests(model, ts DESC);
CREATE INDEX IF NOT EXISTS idx_requests_status_ts ON requests(status, ts DESC);
CREATE INDEX IF NOT EXISTS idx_requests_account_ts ON requests(account_id, ts DESC);
CREATE INDEX IF NOT EXISTS idx_requests_apikey_ts ON requests(api_key_id, ts DESC);

CREATE TABLE IF NOT EXISTS target_snapshots (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	ts                 INTEGER NOT NULL,
	target_id          TEXT NOT NULL,
	provider           TEXT NOT NULL,
	provider_kind      TEXT NOT NULL DEFAULT '',
	label              TEXT NOT NULL DEFAULT '',
	tier               TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT 'healthy',
	status_detail      TEXT NOT NULL DEFAULT '',
	window_kind        TEXT NOT NULL DEFAULT '',
	remaining_pct      REAL,
	secondary_kind     TEXT NOT NULL DEFAULT '',
	secondary_pct      REAL,
	reset_at           INTEGER,
	secondary_reset_at INTEGER,
	used_value         REAL NOT NULL DEFAULT 0,
	limit_value        REAL NOT NULL DEFAULT 0,
	cycle_start        INTEGER,
	meta_json          TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_target_snapshots_target_ts ON target_snapshots(target_id, ts DESC);
CREATE INDEX IF NOT EXISTS idx_target_snapshots_ts ON target_snapshots(ts DESC);

CREATE TABLE IF NOT EXISTS target_settings (
	target_id        TEXT PRIMARY KEY,
	priority         INTEGER NOT NULL DEFAULT 1,
	disabled         INTEGER NOT NULL DEFAULT 0,
	alert_below_pct  REAL NOT NULL DEFAULT 20,
	custom_label     TEXT NOT NULL DEFAULT '',
	budget_window    TEXT NOT NULL DEFAULT '',
	budget_limit_usd REAL NOT NULL DEFAULT 0,
	updated_at       INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS pricing_overrides (
	model_pattern        TEXT PRIMARY KEY,
	input_per_m          REAL NOT NULL DEFAULT 0,
	output_per_m         REAL NOT NULL DEFAULT 0,
	cache_read_per_m     REAL NOT NULL DEFAULT 0,
	cache_write_per_m    REAL NOT NULL DEFAULT 0,
	cache_write_1h_per_m REAL NOT NULL DEFAULT 0,
	updated_at           INTEGER NOT NULL
);
`

// Store wraps the SQLite WAL database backing all telemetry persistence and queries.
type Store struct {
	mu   sync.RWMutex
	db   *sql.DB
	path string
}

// OpenStore opens or creates the SQLite database at path in WAL mode and
// applies the schema. Use ":memory:" for ephemeral test stores.
func OpenStore(path string) (*Store, error) {
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("telemetry store mkdir: %w", err)
			}
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("telemetry store open: %w", err)
	}
	// Serialized single connection prevents SQLITE_BUSY under heavy concurrent
	// writes + dashboard reads while keeping WAL throughput very high.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA temp_store = MEMORY;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("telemetry store pragma %q: %w", p, err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store schema: %w", err)
	}
	if err := ensureRequestColumns(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migration: %w", err)
	}
	if err := ensureColumn(db, "requests", "cache_write_1h_tokens", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests: %w", err)
	}
	if err := ensureColumn(db, "requests", "prompt_cache_hint", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests prompt_cache_hint: %w", err)
	}
	if err := ensureColumn(db, "requests", "attempt_count", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests: %w", err)
	}
	if err := ensureColumn(db, "requests", "fallback_from", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests: %w", err)
	}
	if err := ensureColumn(db, "requests", "fallback_chain", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests: %w", err)
	}
	if err := ensureColumn(db, "requests", "session_key", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests session_key: %w", err)
	}
	if err := ensureColumn(db, "requests", "session_source", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate requests session_source: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_requests_session_ts ON requests(session_key, ts DESC);`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store index session_key: %w", err)
	}
	if err := ensureColumn(db, "pricing_overrides", "cache_write_1h_per_m", "REAL NOT NULL DEFAULT 0"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry store migrate pricing_overrides: %w", err)
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		_ = os.Chmod(path, 0o600)
	}
	return &Store{db: db, path: path}, nil
}

// Path returns the configured database path.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// ensureRequestColumns adds newer optional metadata columns to existing SQLite
// databases in place so upgrading never fails on pre-existing telemetry files.
func ensureRequestColumns(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(requests)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !have["params_applied"] {
		if _, err := db.Exec(`ALTER TABLE requests ADD COLUMN params_applied TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !have["matched_rule"] {
		if _, err := db.Exec(`ALTER TABLE requests ADD COLUMN matched_rule TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// DB exposes the underlying *sql.DB for internal query builders.
func (s *Store) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// Close closes the SQLite connection cleanly.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

// InsertBatch writes a slice of request records in a single transaction.
func (s *Store) InsertBatch(ctx context.Context, recs []RequestRecord) error {
	if s == nil || len(recs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR REPLACE INTO requests (
			id, ts, model, requested_model, provider, provider_kind, account_id,
			ingress, upstream, endpoint, transport, stream, status,
			error_class, error_detail, retries, retried_on, attempt_count, fallback_from, fallback_chain,
			api_key_id, api_key_label, client_name, effort, service_tier, params_applied, matched_rule, prompt_cache_hint,
			session_key, session_source,
			routing_ms, connect_ms, ttft_ms, duration_ms,
			input_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, output_tokens, reasoning_tokens, cost_usd
		) VALUES (
			?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?, ?, ?,
			?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?, ?, ?
		)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()

	for _, r := range recs {
		streamInt := 0
		if r.Stream {
			streamInt = 1
		}
		accountID := r.AccountID
		if accountID == "" {
			accountID = r.Provider
		}
		transport := r.Transport
		if transport == "" {
			transport = "http"
		}
		id := r.ID
		if id == "" {
			id = NewRequestID(time.UnixMilli(r.TS))
		}
		attemptCount := r.AttemptCount
		if attemptCount <= 0 {
			attemptCount = 1
		}
		if _, err := stmt.ExecContext(ctx,
			id, r.TS, r.Model, r.RequestedModel, r.Provider, r.ProviderKind, accountID,
			r.Ingress, r.Upstream, r.Endpoint, transport, streamInt, r.Status,
			r.ErrorClass, r.ErrorDetail, r.Retries, r.RetriedOn, attemptCount, r.FallbackFrom, r.FallbackChain,
			r.APIKeyID, r.APIKeyLabel, r.ClientName, r.Effort, r.ServiceTier, r.ParamsApplied, r.MatchedRule, r.PromptCacheHint,
			r.SessionKey, NormalizeSessionSource(r.SessionSource),
			r.RoutingMS, r.ConnectMS, r.TTFTMS, r.DurationMS,
			r.InputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.CacheWrite1hTokens, r.OutputTokens, r.ReasoningTokens, r.CostUSD,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// InsertTargetSnapshots persists a batch of point-in-time target/quota snapshots.
func (s *Store) InsertTargetSnapshots(ctx context.Context, snaps []TargetSnapshot) error {
	if s == nil || len(snaps) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO target_snapshots (
			ts, target_id, provider, provider_kind, label, tier,
			status, status_detail, window_kind, remaining_pct,
			secondary_kind, secondary_pct, reset_at, secondary_reset_at,
			used_value, limit_value, cycle_start, meta_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()

	for _, snap := range snaps {
		meta := snap.MetaJSON
		if meta == "" {
			meta = "{}"
		}
		if _, err := stmt.ExecContext(ctx,
			snap.TS, snap.TargetID, snap.Provider, snap.ProviderKind, snap.Label, snap.Tier,
			snap.Status, snap.StatusDetail, snap.WindowKind, snap.RemainingPct,
			snap.SecondaryKind, snap.SecondaryPct, snap.ResetAt, snap.SecondaryResetAt,
			snap.UsedValue, snap.LimitValue, snap.CycleStart, meta,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// UpsertTargetSettings saves operator settings for a target.
func (s *Store) UpsertTargetSettings(ctx context.Context, st TargetSettings) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	disabled := 0
	if st.Disabled {
		disabled = 1
	}
	if st.Priority <= 0 {
		st.Priority = 1
	}
	if st.UpdatedAt == 0 {
		st.UpdatedAt = time.Now().UTC().UnixMilli()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO target_settings (
			target_id, priority, disabled, alert_below_pct, custom_label,
			budget_window, budget_limit_usd, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target_id) DO UPDATE SET
			priority = excluded.priority,
			disabled = excluded.disabled,
			alert_below_pct = excluded.alert_below_pct,
			custom_label = excluded.custom_label,
			budget_window = excluded.budget_window,
			budget_limit_usd = excluded.budget_limit_usd,
			updated_at = excluded.updated_at
	`, st.TargetID, st.Priority, disabled, st.AlertBelowPct, st.CustomLabel,
		st.BudgetWindow, st.BudgetLimitUSD, st.UpdatedAt)
	return err
}

// ListTargetSettings returns all persisted target settings keyed by target_id.
func (s *Store) ListTargetSettings(ctx context.Context) (map[string]TargetSettings, error) {
	out := map[string]TargetSettings{}
	if s == nil {
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT target_id, priority, disabled, alert_below_pct, custom_label,
		       budget_window, budget_limit_usd, updated_at
		FROM target_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st TargetSettings
		var dis int
		if err := rows.Scan(&st.TargetID, &st.Priority, &dis, &st.AlertBelowPct,
			&st.CustomLabel, &st.BudgetWindow, &st.BudgetLimitUSD, &st.UpdatedAt); err != nil {
			return nil, err
		}
		st.Disabled = dis != 0
		out[st.TargetID] = st
	}
	return out, rows.Err()
}

// UpsertPricingOverride persists a custom pricing rule.
func (s *Store) UpsertPricingOverride(ctx context.Context, pattern string, rate PriceRate) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO pricing_overrides (model_pattern, input_per_m, output_per_m, cache_read_per_m, cache_write_per_m, cache_write_1h_per_m, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(model_pattern) DO UPDATE SET
			input_per_m = excluded.input_per_m,
			output_per_m = excluded.output_per_m,
			cache_read_per_m = excluded.cache_read_per_m,
			cache_write_per_m = excluded.cache_write_per_m,
			cache_write_1h_per_m = excluded.cache_write_1h_per_m,
			updated_at = excluded.updated_at
	`, strings.ToLower(strings.TrimSpace(pattern)), rate.InputPerM, rate.OutputPerM, rate.CacheReadPerM, rate.CacheWritePerM, rate.CacheWrite1hPerM, time.Now().UTC().UnixMilli())
	return err
}

// LoadPricingOverrides loads all saved pricing overrides from SQLite.
func (s *Store) LoadPricingOverrides(ctx context.Context) (map[string]PriceRate, error) {
	out := map[string]PriceRate{}
	if s == nil {
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT model_pattern, input_per_m, output_per_m, cache_read_per_m, cache_write_per_m, cache_write_1h_per_m
		FROM pricing_overrides`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pat string
		var r PriceRate
		if err := rows.Scan(&pat, &r.InputPerM, &r.OutputPerM, &r.CacheReadPerM, &r.CacheWritePerM, &r.CacheWrite1hPerM); err != nil {
			return nil, err
		}
		out[pat] = r
	}
	return out, rows.Err()
}

// DBStats summarizes SQLite storage footprint and row counts for diagnostics.
type DBStats struct {
	Path          string `json:"path"`
	SizeBytes     int64  `json:"size_bytes"`
	WALSizeBytes  int64  `json:"wal_size_bytes"`
	RequestCount  int64  `json:"request_count"`
	SnapshotCount int64  `json:"snapshot_count"`
	OverrideCount int64  `json:"override_count"`
	OldestTS      int64  `json:"oldest_ts"`
	NewestTS      int64  `json:"newest_ts"`
	RetentionDays int    `json:"retention_days"`
}

// DBStats collects database file sizes and table row counts.
func (s *Store) DBStats(ctx context.Context, retentionDays int) (DBStats, error) {
	st := DBStats{RetentionDays: retentionDays}
	if s == nil {
		return st, nil
	}
	st.Path = s.path
	if info, err := os.Stat(s.path); err == nil {
		st.SizeBytes = info.Size()
	}
	if info, err := os.Stat(s.path + "-wal"); err == nil {
		st.WALSizeBytes = info.Size()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var oldest, newest sql.NullInt64
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(ts), MAX(ts) FROM requests`).Scan(&st.RequestCount, &oldest, &newest)
	if oldest.Valid {
		st.OldestTS = oldest.Int64
	}
	if newest.Valid {
		st.NewestTS = newest.Int64
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM target_snapshots`).Scan(&st.SnapshotCount)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pricing_overrides`).Scan(&st.OverrideCount)
	return st, nil
}

// UpdateRequestAccountID updates the account_id of a single recorded request
// when asynchronous upstream account attribution arrives after insertion.
func (s *Store) UpdateRequestAccountID(ctx context.Context, id, accountID string) error {
	if s == nil || strings.TrimSpace(id) == "" || strings.TrimSpace(accountID) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET account_id = ? WHERE id = ?`, accountID, id)
	return err
}

// DeletePricingOverride deletes one saved pricing override from SQLite.
func (s *Store) DeletePricingOverride(ctx context.Context, pattern string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM pricing_overrides WHERE model_pattern = ?`, strings.ToLower(strings.TrimSpace(pattern)))
	return err
}

// RepriceRequests recalculates cost_usd for historical requests using pricer.
// When modelFilter is non-empty, only requests whose model or stripped model
// contains modelFilter (case-insensitive) are updated.
func (s *Store) RepriceRequests(ctx context.Context, pricer *Pricer, modelFilter string) (int64, error) {
	if s == nil || pricer == nil {
		return 0, nil
	}
	filter := strings.ToLower(strings.TrimSpace(modelFilter))

	type rowUpdate struct {
		id   string
		cost float64
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, model, provider_kind, input_tokens, cache_read_tokens,
		       cache_write_tokens, cache_write_1h_tokens, output_tokens, reasoning_tokens, cost_usd
		FROM requests`)
	if err != nil {
		return 0, err
	}
	var updates []rowUpdate
	for rows.Next() {
		var rec RequestRecord
		var oldCost float64
		if err := rows.Scan(
			&rec.ID, &rec.Model, &rec.ProviderKind,
			&rec.InputTokens, &rec.CacheReadTokens, &rec.CacheWriteTokens, &rec.CacheWrite1hTokens,
			&rec.OutputTokens, &rec.ReasoningTokens, &oldCost,
		); err != nil {
			rows.Close()
			return 0, err
		}
		if filter != "" && !strings.Contains(strings.ToLower(rec.Model), filter) {
			continue
		}
		newCost := pricer.ComputeCost(rec)
		diff := newCost - oldCost
		if diff < 0 {
			diff = -diff
		}
		if diff > 1e-12 {
			updates = append(updates, rowUpdate{id: rec.ID, cost: newCost})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(updates) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	stmt, err := tx.PrepareContext(ctx, `UPDATE requests SET cost_usd = ? WHERE id = ?`)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	defer stmt.Close()
	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.cost, u.id); err != nil {
			_ = tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(updates)), nil
}

// PruneOlderThan deletes request and target_snapshot rows older than cutoffMS.
func (s *Store) PruneOlderThan(ctx context.Context, cutoffMS int64) (int64, error) {
	if s == nil || cutoffMS <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM requests WHERE ts < ?`, cutoffMS)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM target_snapshots WHERE ts < ?`, cutoffMS)
	return n, nil
}

// BackupTo creates a consistent online SQLite backup at destPath via VACUUM INTO.
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	if s == nil {
		return fmt.Errorf("store is nil")
	}
	if dir := filepath.Dir(destPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	_ = os.Remove(destPath)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, destPath)
	return err
}

// legacyJSONLRecord matches the retired [accounting] JSONL line format for
// one-way import into SQLite.
type legacyJSONLRecord struct {
	TS           float64 `json:"ts"`
	Model        string  `json:"model"`
	Provider     string  `json:"provider"`
	Ingress      string  `json:"ingress"`
	Upstream     string  `json:"upstream"`
	Status       int     `json:"status"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	DurationMS   int64   `json:"duration_ms"`
	Stream       bool    `json:"stream"`
}

// ImportJSONL imports legacy [accounting] JSONL records into SQLite, computing
// historical API list prices with pricer. Malformed lines are skipped.
func (s *Store) ImportJSONL(ctx context.Context, path string, pricer *Pricer) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var batch []RequestRecord
	imported := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var leg legacyJSONLRecord
		if json.Unmarshal([]byte(line), &leg) != nil {
			continue
		}
		tsMS := int64(leg.TS * 1000)
		cls, detail := ClassifyError(leg.Status, false)
		rec := RequestRecord{
			ID:              fmt.Sprintf("legacy_%d_%d", tsMS, lineNo),
			TS:              tsMS,
			Model:           leg.Model,
			Provider:        leg.Provider,
			AccountID:       leg.Provider,
			Ingress:         leg.Ingress,
			Upstream:        leg.Upstream,
			Stream:          leg.Stream,
			Status:          leg.Status,
			ErrorClass:      cls,
			ErrorDetail:     detail,
			APIKeyID:        "imported",
			APIKeyLabel:     "imported",
			DurationMS:      leg.DurationMS,
			InputTokens:     leg.InputTokens,
			CacheReadTokens: leg.CachedTokens,
			OutputTokens:    leg.OutputTokens,
		}
		if pricer != nil {
			rec.CostUSD = pricer.ComputeCost(rec)
		}
		batch = append(batch, rec)
		if len(batch) >= 250 {
			if err := s.InsertBatch(ctx, batch); err != nil {
				return imported, err
			}
			imported += len(batch)
			batch = batch[:0]
		}
	}
	if err := sc.Err(); err != nil {
		return imported, err
	}
	if len(batch) > 0 {
		if err := s.InsertBatch(ctx, batch); err != nil {
			return imported, err
		}
		imported += len(batch)
	}
	return imported, nil
}

// ensureColumn idempotently adds column to table when migrating an existing
// SQLite database created before the column existed.
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + ddl)
	return err
}
