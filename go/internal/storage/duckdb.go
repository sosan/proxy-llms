// Package storage provides the local persistent DuckDB store shared by
// metrics and the NVIDIA rate limiter.
package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"proxy-llms-go/internal/types"
)

type RateEvent struct {
	Sequence    int64  `json:"sequence"`
	TimestampMs int64  `json:"timestamp_ms"`
	Provider    string `json:"provider"`
	Event       string `json:"event"`
	SlotKind    string `json:"slot_kind"`
	CircuitTill int64  `json:"circuit_till"`
}

// DB owns one DuckDB connection pool. A single open connection serializes the
// small durable writes from metrics and the rate limiter.
type DB struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

func Open(path string) (*DB, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("empty DUCKDB_PATH")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create DuckDB data directory: %w", err)
	}
	database, err := sql.Open("duckdb", abs)
	if err != nil {
		return nil, fmt.Errorf("open DuckDB at %s: %w", abs, err)
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	db := &DB{db: database, path: abs}
	if err := database.Ping(); err != nil {
		database.Close()
		return nil, fmt.Errorf("connect to DuckDB at %s: %w", abs, err)
	}
	if _, err := database.Exec(`SET threads = 1`); err != nil {
		database.Close()
		return nil, fmt.Errorf("configure DuckDB: %w", err)
	}
	ddl := []string{
		`CREATE TABLE IF NOT EXISTS request_metrics (
			request_id VARCHAR NOT NULL, model VARCHAR NOT NULL, provider VARCHAR NOT NULL,
			is_stream BOOLEAN NOT NULL, upstream_latency_ms DOUBLE NOT NULL,
			total_proxy_ms DOUBLE NOT NULL, ttft_ms DOUBLE NOT NULL,
			generation_time_ms DOUBLE NOT NULL, upstream_status INTEGER NOT NULL,
			timestamp_ms BIGINT NOT NULL, prompt_tokens DOUBLE NOT NULL,
			completion_tokens DOUBLE NOT NULL, total_tokens DOUBLE NOT NULL,
			tokens_per_second DOUBLE NOT NULL, finish_reason VARCHAR NOT NULL,
			max_tokens_requested DOUBLE NOT NULL, error_type VARCHAR NOT NULL,
			error_message VARCHAR NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS request_metrics_timestamp_idx ON request_metrics(timestamp_ms)`,
		`CREATE TABLE IF NOT EXISTS rate_events (
			sequence BIGINT NOT NULL, timestamp_ms BIGINT NOT NULL, provider VARCHAR NOT NULL,
			event VARCHAR NOT NULL, slot_kind VARCHAR NOT NULL, circuit_till BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS rate_events_timestamp_idx ON rate_events(timestamp_ms)`,
	}
	for _, query := range ddl {
		if _, err := database.Exec(query); err != nil {
			database.Close()
			return nil, fmt.Errorf("initialize DuckDB schema: %w", err)
		}
	}
	return db, nil
}

func (db *DB) InsertMetric(m types.RequestMetrics) error {
	if db == nil {
		return errors.New("DuckDB is closed")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.db == nil {
		return errors.New("DuckDB is closed")
	}
	_, err := db.db.Exec(`INSERT INTO request_metrics VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.RequestID, m.Model, m.Provider, m.IsStream, m.UpstreamLatencyMs, m.TotalProxyMs,
		m.TTFTMs, m.GenerationTimeMs, m.UpstreamStatus, m.Timestamp, m.PromptTokens,
		m.CompletionTokens, m.TotalTokens, m.TokensPerSecond, m.FinishReason,
		m.MaxTokensRequested, m.ErrorType, m.ErrorMessage)
	return err
}

const metricColumns = `request_id, model, provider, is_stream, upstream_latency_ms,
	total_proxy_ms, ttft_ms, generation_time_ms, upstream_status, timestamp_ms,
	prompt_tokens, completion_tokens, total_tokens, tokens_per_second, finish_reason,
	max_tokens_requested, error_type, error_message`

func (db *DB) LoadMetrics(limit int) ([]types.RequestMetrics, error) {
	if limit < 1 {
		return []types.RequestMetrics{}, nil
	}
	return db.loadMetrics(`SELECT `+metricColumns+` FROM request_metrics ORDER BY timestamp_ms DESC LIMIT ?`, limit, true)
}

func (db *DB) LoadMetricsSince(sinceMs int64) ([]types.RequestMetrics, error) {
	return db.loadMetrics(`SELECT `+metricColumns+` FROM request_metrics WHERE timestamp_ms > ? ORDER BY timestamp_ms`, sinceMs, false)
}

func (db *DB) loadMetrics(query string, arg any, reverse bool) ([]types.RequestMetrics, error) {
	if db == nil {
		return nil, errors.New("DuckDB is closed")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.db == nil {
		return nil, errors.New("DuckDB is closed")
	}
	rows, err := db.db.Query(query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	metrics := make([]types.RequestMetrics, 0)
	for rows.Next() {
		var m types.RequestMetrics
		if err := rows.Scan(&m.RequestID, &m.Model, &m.Provider, &m.IsStream,
			&m.UpstreamLatencyMs, &m.TotalProxyMs, &m.TTFTMs, &m.GenerationTimeMs,
			&m.UpstreamStatus, &m.Timestamp, &m.PromptTokens, &m.CompletionTokens,
			&m.TotalTokens, &m.TokensPerSecond, &m.FinishReason, &m.MaxTokensRequested,
			&m.ErrorType, &m.ErrorMessage); err != nil {
			return nil, err
		}
		metrics = append(metrics, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if reverse {
		for i, j := 0, len(metrics)-1; i < j; i, j = i+1, j-1 {
			metrics[i], metrics[j] = metrics[j], metrics[i]
		}
	}
	return metrics, nil
}

func (db *DB) InsertRateEvents(events []RateEvent) error {
	if len(events) == 0 {
		return nil
	}
	if db == nil {
		return errors.New("DuckDB is closed")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.db == nil {
		return errors.New("DuckDB is closed")
	}
	tx, err := db.db.Begin()
	if err != nil {
		return err
	}
	statement, err := tx.Prepare(`INSERT INTO rate_events VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer statement.Close()
	for _, event := range events {
		if event.Sequence == 0 {
			event.Sequence = time.Now().UnixNano()
		}
		if _, err := statement.Exec(event.Sequence, event.TimestampMs, event.Provider,
			event.Event, event.SlotKind, event.CircuitTill); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) LoadRateEvents(sinceMs int64) ([]RateEvent, error) {
	if db == nil {
		return nil, errors.New("DuckDB is closed")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.db == nil {
		return nil, errors.New("DuckDB is closed")
	}
	rows, err := db.db.Query(`SELECT sequence, timestamp_ms, provider, event, slot_kind, circuit_till
		FROM rate_events WHERE timestamp_ms >= ? OR event IN ('circuit_open','circuit_close') ORDER BY sequence`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]RateEvent, 0)
	for rows.Next() {
		var event RateEvent
		if err := rows.Scan(&event.Sequence, &event.TimestampMs, &event.Provider,
			&event.Event, &event.SlotKind, &event.CircuitTill); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func (db *DB) Close() {
	if db == nil {
		return
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.db != nil {
		_ = db.db.Close()
		db.db = nil
	}
}

func (db *DB) Path() string {
	if db == nil {
		return ""
	}
	return db.path
}
