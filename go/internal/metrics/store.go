// Package metrics ports src/metrics/metrics-collector.ts and
// src/metrics/queries.ts to an in-memory store. The field names of every JSON
// type match the TypeScript interfaces in src/interfaces/metrics.ts.
package metrics

import (
	"sort"
	"strconv"
	"sync"
	"time"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/storage"
	"proxy-llms-go/internal/types"
)

// maxEvents bounds in-memory retention, mirroring a bounded Analytics Engine
// table. Older events are dropped first.
const maxEvents = 100_000

// MetricsSummary mirrors MetricsSummary in src/interfaces/metrics.ts.
type MetricsSummary struct {
	TotalRequests        int     `json:"totalRequests"`
	StreamingRequests    int     `json:"streamingRequests"`
	NonStreamingRequests int     `json:"nonStreamingRequests"`
	AvgLatencyMs         float64 `json:"avgLatencyMs"`
	AvgTTFTMs            float64 `json:"avgTtftMs"`
	AvgTokensPerSecond   float64 `json:"avgTokensPerSecond"`
}

// ModelMetrics mirrors ModelMetrics.
type ModelMetrics struct {
	Model              string  `json:"model"`
	Requests           int     `json:"requests"`
	AvgLatencyMs       float64 `json:"avgLatencyMs"`
	AvgTTFTMs          float64 `json:"avgTtftMs"`
	AvgTokensPerSecond float64 `json:"avgTokensPerSecond"`
}

// StatusMetrics mirrors StatusMetrics.
type StatusMetrics struct {
	Status int `json:"status"`
	Count  int `json:"count"`
}

// ErrorMetrics mirrors ErrorMetrics.
type ErrorMetrics struct {
	ErrorType string `json:"errorType"`
	Count     int    `json:"count"`
}

// Aggregated mirrors AggregatedMetrics.
type Aggregated struct {
	Summary  MetricsSummary  `json:"summary"`
	ByModel  []ModelMetrics  `json:"byModel"`
	ByStatus []StatusMetrics `json:"byStatus"`
	Errors   []ErrorMetrics  `json:"errors"`
}

// TimeSeriesBucket mirrors TimeSeriesBucket.
type TimeSeriesBucket struct {
	Time               string  `json:"time"`
	Requests           int     `json:"requests"`
	AvgLatencyMs       float64 `json:"avgLatencyMs"`
	AvgTTFTMs          float64 `json:"avgTtftMs"`
	AvgTokensPerSecond float64 `json:"avgTokensPerSecond"`
}

// TimeSeries mirrors TimeSeriesMetrics.
type TimeSeries struct {
	Window string             `json:"window"`
	Bucket string             `json:"bucket"`
	Series []TimeSeriesBucket `json:"series"`
}

// ProviderComparison mirrors ProviderComparison.
type ProviderComparison struct {
	Provider           string  `json:"provider"`
	Requests           int     `json:"requests"`
	AvgTTFTMs          float64 `json:"avgTtftMs"`
	ErrorRate          float64 `json:"errorRate"`
	AvgTokensPerSecond float64 `json:"avgTokensPerSecond"`
}

// Health mirrors HealthMetrics. Status is "healthy" or "degraded".
type Health struct {
	Status        string  `json:"status"`
	ErrorRate     float64 `json:"errorRate"`
	P95LatencyMs  float64 `json:"p95LatencyMs"`
	AvgTTFTMs     float64 `json:"avgTtftMs"`
	TotalRequests int     `json:"totalRequests"`
}

// Store is the bounded in-memory replacement for the Analytics Engine dataset.
type Store struct {
	mu     sync.RWMutex
	events []types.RequestMetrics
	limit  int
	db     *storage.DB
}

// NewStore creates an empty store.
func NewStore() *Store {
	return &Store{events: make([]types.RequestMetrics, 0), limit: maxEvents}
}

// NewStoreWithDB loads recent metrics from DuckDB and persists each future event.
func NewStoreWithDB(db *storage.DB) (*Store, error) {
	store := &Store{events: make([]types.RequestMetrics, 0), limit: maxEvents, db: db}
	if db == nil {
		return store, nil
	}
	events, err := db.LoadMetrics(maxEvents)
	if err != nil {
		return nil, err
	}
	store.events = events
	return store, nil
}

// Write appends one request record, evicting the oldest when full.
func (s *Store) Write(m types.RequestMetrics) {
	if s == nil {
		return
	}
	if s.db != nil {
		if err := s.db.InsertMetric(m); err != nil {
			logger.Error("[metrics] could not persist requestId=%s: %v", m.RequestID, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, m)
	if limit := s.limit; limit > 0 && len(s.events) > limit {
		copy(s.events, s.events[len(s.events)-limit:])
		s.events = s.events[:limit]
	}
}

// Latest returns the most recently recorded event, if one is loaded.
func (s *Store) Latest() *types.RequestMetrics {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.events) == 0 {
		return nil
	}
	latest := s.events[len(s.events)-1]
	return &latest
}

func safeHours(hours int) int {
	if hours < 1 {
		return 1
	}
	return hours
}

func safeMinutes(minutes int) int {
	if minutes < 1 {
		return 1
	}
	return minutes
}

// inWindow filters events with timestamp > now - hours*3600s, mirroring the
// Analytics Engine SQL time filter. Caller must hold the store lock (or use
// snapshot below).
func inWindow(events []types.RequestMetrics, hours int) []types.RequestMetrics {
	since := time.Now().UnixMilli() - int64(safeHours(hours))*3_600_000
	out := make([]types.RequestMetrics, 0, len(events))
	for _, m := range events {
		if m.Timestamp > since {
			out = append(out, m)
		}
	}
	return out
}

func (s *Store) snapshot(hours int) []types.RequestMetrics {
	if s == nil {
		return []types.RequestMetrics{}
	}
	if s.db != nil {
		since := time.Now().UnixMilli() - int64(safeHours(hours))*3_600_000
		if events, err := s.db.LoadMetricsSince(since); err == nil {
			return events
		} else {
			logger.Error("[metrics] could not read persisted metrics; using memory snapshot: %v", err)
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return inWindow(s.events, hours)
}

func avg(sum float64, count int) float64 {
	if count == 0 {
		return 0
	}
	return sum / float64(count)
}

func isoMilli(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// Aggregated reproduces getAggregatedMetrics: SUM(_sample_interval) is one per
// event, byModel is capped at 10, and errors only count non-empty errorTypes.
func (s *Store) Aggregated(hours int) Aggregated {
	events := s.snapshot(hours)
	out := Aggregated{
		Summary:  MetricsSummary{},
		ByModel:  []ModelMetrics{},
		ByStatus: []StatusMetrics{},
		Errors:   []ErrorMetrics{},
	}
	if len(events) == 0 {
		return out
	}

	var latencySum, ttftSum, tpsSum float64
	type modelAgg struct {
		count              int
		latency, ttft, tps float64
	}
	models := map[string]*modelAgg{}
	statuses := map[int]int{}
	errors := map[string]int{}

	for _, m := range events {
		out.Summary.TotalRequests++
		if m.IsStream {
			out.Summary.StreamingRequests++
		} else {
			out.Summary.NonStreamingRequests++
		}
		latencySum += m.UpstreamLatencyMs
		ttftSum += m.TTFTMs
		tpsSum += m.TokensPerSecond

		ma := models[m.Model]
		if ma == nil {
			ma = &modelAgg{}
			models[m.Model] = ma
		}
		ma.count++
		ma.latency += m.UpstreamLatencyMs
		ma.ttft += m.TTFTMs
		ma.tps += m.TokensPerSecond
		statuses[m.UpstreamStatus]++
		if m.ErrorType != "" {
			errors[m.ErrorType]++
		}
	}
	out.Summary.AvgLatencyMs = avg(latencySum, out.Summary.TotalRequests)
	out.Summary.AvgTTFTMs = avg(ttftSum, out.Summary.TotalRequests)
	out.Summary.AvgTokensPerSecond = avg(tpsSum, out.Summary.TotalRequests)

	for model, ma := range models {
		out.ByModel = append(out.ByModel, ModelMetrics{
			Model: model, Requests: ma.count,
			AvgLatencyMs:       avg(ma.latency, ma.count),
			AvgTTFTMs:          avg(ma.ttft, ma.count),
			AvgTokensPerSecond: avg(ma.tps, ma.count),
		})
	}
	sort.Slice(out.ByModel, func(i, j int) bool {
		if out.ByModel[i].Requests != out.ByModel[j].Requests {
			return out.ByModel[i].Requests > out.ByModel[j].Requests
		}
		return out.ByModel[i].Model < out.ByModel[j].Model
	})
	if len(out.ByModel) > 10 {
		out.ByModel = out.ByModel[:10]
	}

	for status, count := range statuses {
		out.ByStatus = append(out.ByStatus, StatusMetrics{Status: status, Count: count})
	}
	sort.Slice(out.ByStatus, func(i, j int) bool {
		if out.ByStatus[i].Count != out.ByStatus[j].Count {
			return out.ByStatus[i].Count > out.ByStatus[j].Count
		}
		return out.ByStatus[i].Status < out.ByStatus[j].Status
	})

	for errorType, count := range errors {
		out.Errors = append(out.Errors, ErrorMetrics{ErrorType: errorType, Count: count})
	}
	sort.Slice(out.Errors, func(i, j int) bool {
		if out.Errors[i].Count != out.Errors[j].Count {
			return out.Errors[i].Count > out.Errors[j].Count
		}
		return out.Errors[i].ErrorType < out.Errors[j].ErrorType
	})
	return out
}

// TimeSeries reproduces getTimeSeriesMetrics: toStartOfInterval with an
// epoch-aligned floor and ascending time order. Only non-empty buckets appear.
func (s *Store) TimeSeries(hours, bucketMinutes int) TimeSeries {
	hours = safeHours(hours)
	bucketMinutes = safeMinutes(bucketMinutes)
	out := TimeSeries{
		Window: strconv.Itoa(hours) + "h",
		Bucket: strconv.Itoa(bucketMinutes) + "m",
		Series: []TimeSeriesBucket{},
	}
	bucketMS := int64(bucketMinutes) * 60_000
	type bucketAgg struct {
		count              int
		latency, ttft, tps float64
	}
	buckets := map[int64]*bucketAgg{}
	for _, m := range s.snapshot(hours) {
		start := (m.Timestamp / bucketMS) * bucketMS
		b := buckets[start]
		if b == nil {
			b = &bucketAgg{}
			buckets[start] = b
		}
		b.count++
		b.latency += m.UpstreamLatencyMs
		b.ttft += m.TTFTMs
		b.tps += m.TokensPerSecond
	}
	for start, b := range buckets {
		out.Series = append(out.Series, TimeSeriesBucket{
			Time: isoMilli(start), Requests: b.count,
			AvgLatencyMs:       avg(b.latency, b.count),
			AvgTTFTMs:          avg(b.ttft, b.count),
			AvgTokensPerSecond: avg(b.tps, b.count),
		})
	}
	sort.Slice(out.Series, func(i, j int) bool { return out.Series[i].Time < out.Series[j].Time })
	return out
}

// Providers reproduces getProviderComparison: errorRate counts every status
// other than 200 (status != "200" in the SQL query).
func (s *Store) Providers(hours int) []ProviderComparison {
	events := s.snapshot(hours)
	out := make([]ProviderComparison, 0)
	type providerAgg struct {
		count, errors int
		ttft, tps     float64
	}
	byProvider := map[string]*providerAgg{}
	for _, m := range events {
		p := byProvider[m.Provider]
		if p == nil {
			p = &providerAgg{}
			byProvider[m.Provider] = p
		}
		p.count++
		p.ttft += m.TTFTMs
		p.tps += m.TokensPerSecond
		if m.UpstreamStatus != 200 {
			p.errors++
		}
	}
	for provider, p := range byProvider {
		out = append(out, ProviderComparison{
			Provider: provider, Requests: p.count,
			AvgTTFTMs:          avg(p.ttft, p.count),
			ErrorRate:          float64(p.errors) / float64(p.count),
			AvgTokensPerSecond: avg(p.tps, p.count),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}

// Health reproduces getHealthMetrics, including the fail-open healthy default
// and the degraded thresholds (errorRate > 0.05 or p95 > 5000).
func (s *Store) Health(hours int) Health {
	events := s.snapshot(hours)
	out := Health{Status: "healthy"}
	if len(events) == 0 {
		return out
	}
	var ttftSum float64
	errors := 0
	latencies := make([]float64, 0, len(events))
	for _, m := range events {
		ttftSum += m.TTFTMs
		latencies = append(latencies, m.UpstreamLatencyMs)
		if m.UpstreamStatus != 200 {
			errors++
		}
	}
	out.TotalRequests = len(events)
	out.ErrorRate = float64(errors) / float64(len(events))
	out.AvgTTFTMs = avg(ttftSum, len(events))
	out.P95LatencyMs = quantileCont(latencies, 0.95)
	if out.ErrorRate > 0.05 || out.P95LatencyMs > 5000 {
		out.Status = "degraded"
	}
	return out
}

// quantileCont mirrors quantileCont(0.95): linear interpolation between the
// two neighbouring samples (continuous quantile).
func quantileCont(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := q * float64(len(sorted)-1)
	lo := int(rank)
	if lo >= len(sorted)-1 {
		return sorted[len(sorted)-1]
	}
	frac := rank - float64(lo)
	return sorted[lo]*(1-frac) + sorted[lo+1]*frac
}
