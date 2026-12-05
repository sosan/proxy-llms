package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"

	"proxy-llms-go/internal/types"
)

func TestDuckDBStreamDiagnosticsRoundtrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "metrics.duckdb"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	want := types.RequestMetrics{
		RequestID: "r1", Model: "m", Provider: "nvidia", IsStream: true,
		Timestamp: 1_700_000_000_000, UpstreamStatus: 200,
		Chunks: 7, Chars: 321, Retries: 1, FirstContentMs: 900,
		MaxGapMs: 2_500, UpstreamMs: 30_000,
		EOFKind: "incomplete", UpstreamRequestID: "req-abc",
	}
	if err := db.InsertMetric(want); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := db.LoadMetrics(10)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("metrics=%d want 1", len(got))
	}
	m := got[0]
	if m.Chunks != want.Chunks || m.Chars != want.Chars || m.Retries != want.Retries ||
		m.FirstContentMs != want.FirstContentMs || m.MaxGapMs != want.MaxGapMs ||
		m.UpstreamMs != want.UpstreamMs || m.EOFKind != want.EOFKind ||
		m.UpstreamRequestID != want.UpstreamRequestID {
		t.Fatalf("diagnostics lost on roundtrip: %+v", m)
	}
}

func TestDuckDBMigratesLegacyMetricsTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.duckdb")
	raw, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	_, err = raw.Exec(`CREATE TABLE request_metrics (
		request_id VARCHAR NOT NULL, model VARCHAR NOT NULL, provider VARCHAR NOT NULL,
		is_stream BOOLEAN NOT NULL, upstream_latency_ms DOUBLE NOT NULL,
		total_proxy_ms DOUBLE NOT NULL, ttft_ms DOUBLE NOT NULL,
		generation_time_ms DOUBLE NOT NULL, upstream_status INTEGER NOT NULL,
		timestamp_ms BIGINT NOT NULL, prompt_tokens DOUBLE NOT NULL,
		completion_tokens DOUBLE NOT NULL, total_tokens DOUBLE NOT NULL,
		tokens_per_second DOUBLE NOT NULL, finish_reason VARCHAR NOT NULL,
		max_tokens_requested DOUBLE NOT NULL, error_type VARCHAR NOT NULL,
		error_message VARCHAR NOT NULL
	)`)
	if err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	_, err = raw.Exec(`INSERT INTO request_metrics VALUES (
		'old', 'm', 'nvidia', true, 1, 2, 3, 4, 200, 1700000000000,
		0, 0, 0, 0, 'stop', 4096, '', '')`)
	if err != nil {
		t.Fatalf("legacy insert: %v", err)
	}
	_ = raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open after migration: %v", err)
	}
	defer db.Close()
	got, err := db.LoadMetrics(10)
	if err != nil {
		t.Fatalf("load after migration: %v", err)
	}
	if len(got) != 1 || got[0].RequestID != "old" {
		t.Fatalf("legacy row lost: %+v", got)
	}
	if got[0].Chunks != 0 || got[0].Retries != 0 || got[0].EOFKind != "" {
		t.Fatalf("new columns not backfilled: %+v", got[0])
	}
}
