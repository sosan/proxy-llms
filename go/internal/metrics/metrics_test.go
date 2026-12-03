package metrics

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
)

func metricsCfg(logMetrics bool) types.Config {
	return types.Config{LogMetrics: logMetrics}
}

func TestCollectorStreamingFlush(t *testing.T) {
	store := NewStore()
	c := NewCollector(store, metricsCfg(true), "req-1", "z-ai/glm4.7", "nvidia", true, 512)
	c.ProcessSSELine(`data: {"choices":[{"delta":{"content":"hello"}}]}`)
	time.Sleep(3 * time.Millisecond)
	c.ProcessSSELine(`data: {"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
	time.Sleep(2 * time.Millisecond)
	c.ProcessSSELine("data: [DONE]")
	c.Flush(200)

	if len(store.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(store.events))
	}
	m := store.events[0]
	if !m.IsStream || m.RequestID != "req-1" || m.Model != "z-ai/glm4.7" || m.UpstreamStatus != 200 {
		t.Fatalf("unexpected event identity: %+v", m)
	}
	if m.PromptTokens != 10 || m.CompletionTokens != 2 || m.TotalTokens != 12 {
		t.Fatalf("usage not extracted: %+v", m)
	}
	if m.TTFTMs <= 0 || m.GenerationTimeMs <= 0 || m.TokensPerSecond <= 0 {
		t.Fatalf("timing metrics missing: %+v", m)
	}
	if m.MaxTokensRequested != 512 {
		t.Errorf("max tokens lost: %+v", m)
	}
}

func TestCollectorFragmentedSSELine(t *testing.T) {
	store := NewStore()
	c := NewCollector(store, metricsCfg(true), "req-2", "m", "openrouter", true, 0)
	// The controller passes scanner lines (without newline); simulate a body
	// where one JSON data payload arrives split across two lines.
	c.ProcessSSELine(`data: {"choices":[{"delta":{"content":"ab`)
	if len(store.events) != 0 {
		t.Fatal("partial line should not record metrics yet")
	}
	c.ProcessSSELine(`cd"}}]}`)
	c.Flush(200)
	if len(store.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(store.events))
	}
	if got := store.events[0].CompletionTokens; got != 1 {
		t.Fatalf("expected floor(4/4)=1 token, got %v", got)
	}
}

func TestCollectorNonStreaming(t *testing.T) {
	store := NewStore()
	c := NewCollector(store, metricsCfg(true), "req-3", "m", "nvidia", false, 0)
	response := map[string]any{
		"usage":   map[string]any{"prompt_tokens": float64(4), "completion_tokens": float64(8), "total_tokens": float64(12)},
		"choices": []any{map[string]any{"finish_reason": "stop"}},
	}
	c.RecordNonStreaming(200, response, nil)
	m := store.events[0]
	if m.PromptTokens != 4 || m.CompletionTokens != 8 || m.TotalTokens != 12 {
		t.Fatalf("usage not extracted: %+v", m)
	}
	if m.FinishReason != "stop" {
		t.Fatalf("finish_reason = %q", m.FinishReason)
	}
	if m.TTFTMs != 0 || m.GenerationTimeMs != 0 {
		t.Fatalf("stream-only timings must stay zero: %+v", m)
	}
	if m.TokensPerSecond <= 0 {
		t.Fatalf("expected tokens/s from totalProxyMs: %+v", m)
	}
}

func TestCollectorErrorAndLogMetricsGate(t *testing.T) {
	store := NewStore()
	c := NewCollector(store, metricsCfg(false), "req-4", "m", "nvidia", false, 0)
	c.RecordNonStreaming(429, nil, &ErrorInfo{Type: "upstream_rate_limited", Message: "queue full"})
	if len(store.events) != 0 {
		t.Fatal("LOG_METRICS=false must not persist events")
	}
	c.cfg.LogMetrics = true
	c.RecordNonStreaming(500, nil, &ErrorInfo{Type: "boom", Message: "failed"})
	m := store.events[0]
	if m.ErrorType != "boom" || m.ErrorMessage != "failed" || m.UpstreamStatus != 500 {
		t.Fatalf("error info missing: %+v", m)
	}
}

func sample(ts int64, status int, model, provider, errType string, latency, ttft, tps float64) types.RequestMetrics {
	return types.RequestMetrics{
		RequestID: "r", Model: model, Provider: provider, IsStream: true,
		TotalProxyMs: latency, UpstreamLatencyMs: latency, TTFTMs: ttft, TokensPerSecond: tps,
		UpstreamStatus: status, Timestamp: ts, ErrorType: errType,
	}
}

func TestStoreAggregated(t *testing.T) {
	s := NewStore()
	now := time.Now().UnixMilli()
	s.Write(sample(now, 200, "m1", "nvidia", "", 100, 20, 10))
	s.Write(sample(now-1000, 200, "m1", "nvidia", "", 300, 40, 20))
	s.Write(sample(now-2000, 500, "m2", "openrouter", "boom", 500, 60, 30))

	got := s.Aggregated(1)
	if got.Summary.TotalRequests != 3 || got.Summary.StreamingRequests != 3 || got.Summary.NonStreamingRequests != 0 {
		t.Fatalf("bad summary: %+v", got.Summary)
	}
	if got.Summary.AvgLatencyMs != 300 || got.Summary.AvgTTFTMs != 40 || got.Summary.AvgTokensPerSecond != 20 {
		t.Fatalf("bad averages: %+v", got.Summary)
	}
	if len(got.ByModel) != 2 || got.ByModel[0].Model != "m1" || got.ByModel[0].Requests != 2 {
		t.Fatalf("bad byModel: %+v", got.ByModel)
	}
	if len(got.ByStatus) != 2 || got.ByStatus[0].Status != 200 || got.ByStatus[0].Count != 2 {
		t.Fatalf("bad byStatus: %+v", got.ByStatus)
	}
	if len(got.Errors) != 1 || got.Errors[0].ErrorType != "boom" || got.Errors[0].Count != 1 {
		t.Fatalf("bad errors: %+v", got.Errors)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(data, &decoded)
	for _, key := range []string{"summary", "byModel", "byStatus", "errors"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing field %s in %s", key, data)
		}
	}
}

func TestStoreTimeSeriesProvidersHealth(t *testing.T) {
	s := NewStore()
	now := time.Now().UnixMilli()
	s.Write(sample(now, 200, "m1", "nvidia", "", 100, 20, 10))
	s.Write(sample(now-60_000, 500, "m2", "nvidia", "boom", 6000, 40, 20))
	s.Write(sample(now-120_000, 200, "m1", "openrouter", "", 200, 60, 30))

	series := s.TimeSeries(1, 5)
	if series.Window != "1h" || series.Bucket != "5m" || len(series.Series) == 0 {
		t.Fatalf("bad series: %+v", series)
	}
	if series.Series[0].Time > series.Series[len(series.Series)-1].Time {
		t.Fatal("series must be ordered by time")
	}

	providers := s.Providers(1)
	if len(providers) != 2 || providers[0].Provider != "nvidia" {
		t.Fatalf("bad providers: %+v", providers)
	}
	if providers[0].ErrorRate != 0.5 {
		t.Fatalf("errorRate = %v, want 0.5", providers[0].ErrorRate)
	}

	health := s.Health(1)
	if health.Status != "degraded" || health.TotalRequests != 3 {
		t.Fatalf("bad health: %+v", health)
	}
	if health.P95LatencyMs <= 5000 || health.ErrorRate != 1.0/3 {
		t.Fatalf("bad health numbers: %+v", health)
	}

	// Fail-open healthy default on an empty window.
	empty := NewStore()
	if h := empty.Health(1); h.Status != "healthy" || h.TotalRequests != 0 || h.P95LatencyMs != 0 {
		t.Fatalf("empty health should be healthy: %+v", h)
	}
}

func TestStoreWindowNormalization(t *testing.T) {
	s := NewStore()
	now := time.Now().UnixMilli()
	old := sample(now-3*3_600_000, 200, "m", "nvidia", "", 10, 0, 0)
	s.Write(old)
	if got := s.Aggregated(1).Summary.TotalRequests; got != 0 {
		t.Fatalf("old event should be outside 1h window: %d", got)
	}
	if got := s.Aggregated(0).Summary.TotalRequests; got != 0 {
		t.Fatalf("hours=0 must normalize to 1h: %d", got)
	}
	series := s.TimeSeries(0, 0)
	if series.Window != "1h" || series.Bucket != "1m" {
		t.Fatalf("bad normalization: %+v", series)
	}
}

func TestQuantileCont(t *testing.T) {
	values := []float64{10, 20, 30, 40}
	if got := quantileCont(values, 0.95); got < 38 || got > 40 {
		t.Fatalf("p95 = %v, want ~38.5", got)
	}
	if got := quantileCont(nil, 0.95); got != 0 {
		t.Fatalf("empty quantile = %v", got)
	}
}

func TestCollectorStreamingCapturesFinishReasonAndLogs(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)

	store := NewStore()
	c := NewCollector(store, metricsCfg(true), "req-9", "mistralai/mistral-large-4-1t-a52b", "nvidia", true, 32768)
	var got types.RequestMetrics
	c.OnMetrics = func(m types.RequestMetrics) { got = m }
	c.ProcessSSELine(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"Bash","arguments":"{\"cmd\":\"ls\"}"}}]}}]}`)
	c.ProcessSSELine(`data: {"choices":[{"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":19,"total_tokens":119}}`)
	c.ProcessSSELine("data: [DONE]")
	c.Flush(200)

	if got.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason not captured from SSE: %+v", got)
	}
	if got.CompletionTokens != 19 || got.TokensPerSecond <= 0 {
		t.Fatalf("usage/tps missing: %+v", got)
	}
	lines := logger.Tail(50)
	found := false
	for _, l := range lines {
		if strings.Contains(l, "[metrics]") && strings.Contains(l, "id=req-9") &&
			strings.Contains(l, "finish=tool_calls") && strings.Contains(l, "tok/s=") &&
			strings.Contains(l, "max_tokens=32768") {
			found = true
		}
	}
	if !found {
		t.Fatalf("rich [metrics] line not logged; tail=%v", lines)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"[stream] first SSE data chunk received (requestId=req-9)",
		"[stream] finish_reason=tool_calls (requestId=req-9)",
		"[stream] [DONE] received (requestId=req-9)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing stream marker %q; tail=%v", want, lines)
		}
	}
}

func TestCollectorStreamWithoutFinishReasonWarns(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)

	c := NewCollector(NewStore(), metricsCfg(false), "req-10", "m", "nvidia", true, 0)
	c.ProcessSSELine(`data: {"choices":[{"delta":{"content":"hi"}}]}`)
	c.Flush(200) // stream ends with no finish_reason chunk

	found := false
	for _, l := range logger.Tail(50) {
		if strings.Contains(l, "[WARN]") && strings.Contains(l, "ended without finish_reason") && strings.Contains(l, "req-10") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing WARN for stream without finish_reason; tail=%v", logger.Tail(50))
	}
}

func TestRateLimitErrorSuffixNamesOrigin(t *testing.T) {
	for _, tc := range []struct{ typ, want string }{
		{"local_rate_limited", " err=LOCAL_DENIAL(no request sent to NVIDIA API)"},
		{"upstream_rate_limited", " err=NVIDIA_API_429(denied by NVIDIA API)"},
	} {
		if got := errSuffix(types.RequestMetrics{ErrorType: tc.typ}); got != tc.want {
			t.Errorf("errSuffix(%s)=%q, want %q", tc.typ, got, tc.want)
		}
	}
}
