package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/types"
)

func TestStreamIdleWatchdog(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"hola\"}}]}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(600 * time.Millisecond) // no further data
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	cfg := types.Config{
		NVIDIABaseURL:          upstream.URL,
		NIMStreamIdleTimeoutMs: 120,
		LogMetrics:             true,
	}
	h := New(cfg).Handler()
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "stream_idle_timeout") {
		t.Fatalf("watchdog response: %d %s", rec.Code, body)
	}
	var aggregated struct {
		Summary struct {
			TotalRequests int `json:"totalRequests"`
		} `json:"summary"`
		Errors []struct {
			ErrorType string `json:"errorType"`
			Count     int    `json:"count"`
		} `json:"errors"`
	}
	metricsRec := doJSON(t, h, http.MethodGet, "/metrics", "")
	if err := json.Unmarshal(metricsRec.Body.Bytes(), &aggregated); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range aggregated.Errors {
		if e.ErrorType == "stream_idle_timeout" {
			found = true
		}
	}
	if !found {
		t.Fatalf("idle timeout not recorded in metrics: %s", metricsRec.Body.String())
	}
}

func TestContextLimits(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()
	cfg := types.Config{NVIDIABaseURL: upstream.URL, NIMMaxContextTokens: 5}
	h := New(cfg).Handler()
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","stream":false,"messages":[{"role":"user","content":"uno"},{"role":"user","content":"dos"},{"role":"user","content":"tres"}]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "estimated context") {
		t.Fatalf("context token limit: %d %s", rec.Code, rec.Body.String())
	}
	// The estimate must be exposed for the TUI/debug endpoint.
	app := New(cfg)
	_ = app.checkContextLimits(types.Payload{"messages": []any{
		map[string]any{"role": "user", "content": "hola mundo"},
	}})
	if est := app.LastContext(); est == nil || est.Tokens <= 0 || est.LastMessageTokens <= 0 || est.Messages != 1 {
		t.Fatalf("context estimate not tracked: %+v", est)
	}
}

func TestSlotDebugEndpoint(t *testing.T) {
	app := New(types.Config{})
	_, _ = app.Limiter.ReserveWithCost(context.Background(), "nvidia", 2)
	app.Limiter.ChargeExtra("nvidia", 1)
	h := app.Handler()
	rec := doJSON(t, h, http.MethodGet, "/debug/slots?provider=nvidia", "")
	if rec.Code != 200 {
		t.Fatalf("debug slots: %d %s", rec.Code, rec.Body.String())
	}
	var snap struct {
		Used   int            `json:"used"`
		ByKind map[string]int `json:"byKind"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Used != 3 || snap.ByKind["request"] != 1 || snap.ByKind["tool_result"] != 1 || snap.ByKind["tool_call"] != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}
