package controllers

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"proxy-llms-go/internal/types"
)

// replayUpstream counts requests and can delay stream responses to simulate an
// in-flight request.
func replayUpstream(t *testing.T, streamDelay time.Duration) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			if streamDelay > 0 {
				time.Sleep(streamDelay)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func replayCfg(upstream string) types.Config {
	return types.Config{
		NVIDIABaseURL:        upstream,
		IdempotencyEnabled:   true,
		ResponseCacheEnabled: true,
		PromptCachingEnabled: true,
	}
}

const replayBody = `{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}]}`

func TestIdempotencyReplaysNonStream(t *testing.T) {
	srv, calls := replayUpstream(t, 0)
	h := New(replayCfg(srv.URL)).Handler()

	rec1 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody,
		map[string]string{"Idempotency-Key": "k1"})
	if rec1.Code != 200 {
		t.Fatalf("first: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	rec2 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody,
		map[string]string{"Idempotency-Key": "k1"})
	if rec2.Code != 200 {
		t.Fatalf("replay: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("replay missing X-Idempotency-Replayed, headers=%v", rec2.Header())
	}
	if rec1.Body.String() != rec2.Body.String() {
		t.Fatalf("replayed body differs:\n%s\n%s", rec1.Body.String(), rec2.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestIdempotencyConflictOnDifferentBody(t *testing.T) {
	srv, calls := replayUpstream(t, 0)
	h := New(replayCfg(srv.URL)).Handler()

	doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody,
		map[string]string{"Idempotency-Key": "k2"})
	rec := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"other"}]}`,
		map[string]string{"Idempotency-Key": "k2"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (conflict must not reach upstream)", got)
	}
}

func TestIdempotencyStreamNeverReplayed(t *testing.T) {
	srv, calls := replayUpstream(t, 0)
	h := New(replayCfg(srv.URL)).Handler()
	streamBody := `{"model":"nvidia/moonshotai/kimi-k3","stream":true,"messages":[{"role":"user","content":"hi"}]}`

	rec1 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", streamBody,
		map[string]string{"Idempotency-Key": "ks"})
	if rec1.Code != 200 {
		t.Fatalf("stream: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	// Same key after the stream finished: 409, never a replay.
	rec2 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", streamBody,
		map[string]string{"Idempotency-Key": "ks"})
	if rec2.Code != http.StatusConflict {
		t.Fatalf("replayed stream: status=%d, want 409", rec2.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestIdempotencyInFlightStreamConflict(t *testing.T) {
	srv, calls := replayUpstream(t, 300*time.Millisecond)
	h := New(replayCfg(srv.URL)).Handler()
	streamBody := `{"model":"nvidia/moonshotai/kimi-k3","stream":true,"messages":[{"role":"user","content":"hi"}]}`

	var wg sync.WaitGroup
	wg.Add(1)
	var rec1 *httptest.ResponseRecorder
	go func() {
		defer wg.Done()
		rec1 = doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", streamBody,
			map[string]string{"Idempotency-Key": "kif"})
	}()
	time.Sleep(80 * time.Millisecond) // let the first request go in-flight
	rec2 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", streamBody,
		map[string]string{"Idempotency-Key": "kif"})
	wg.Wait()
	if rec1.Code != 200 {
		t.Fatalf("first stream: status=%d", rec1.Code)
	}
	if rec2.Code != http.StatusConflict {
		t.Fatalf("concurrent stream: status=%d, want 409", rec2.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestIdempotencyInFlightWaitThenReplay(t *testing.T) {
	srv, calls := replayUpstream(t, 300*time.Millisecond)
	h := New(replayCfg(srv.URL)).Handler()

	var wg sync.WaitGroup
	wg.Add(1)
	var rec1 *httptest.ResponseRecorder
	go func() {
		defer wg.Done()
		rec1 = doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody,
			map[string]string{"Idempotency-Key": "kw"})
	}()
	time.Sleep(80 * time.Millisecond)
	rec2 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody,
		map[string]string{"Idempotency-Key": "kw"})
	wg.Wait()
	if rec1.Code != 200 || rec2.Code != 200 {
		t.Fatalf("statuses = %d, %d; want 200, 200", rec1.Code, rec2.Code)
	}
	if rec2.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("second request should be a replay, headers=%v", rec2.Header())
	}
	if rec1.Body.String() != rec2.Body.String() {
		t.Fatal("replayed body differs from original")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestExactMatchCacheHitAndMiss(t *testing.T) {
	srv, calls := replayUpstream(t, 0)
	h := New(replayCfg(srv.URL)).Handler()

	rec1 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody, nil)
	rec2 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody, nil)
	if rec1.Code != 200 || rec2.Code != 200 {
		t.Fatalf("statuses = %d, %d", rec1.Code, rec2.Code)
	}
	if rec2.Header().Get("X-Cache") != "hit" {
		t.Fatalf("second identical request should be X-Cache: hit, headers=%v", rec2.Header())
	}
	if rec1.Body.String() != rec2.Body.String() {
		t.Fatal("cached body differs")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}

	// Different body: cache miss, goes upstream.
	other := `{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"bye"}]}`
	rec3 := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", other, nil)
	if rec3.Code != 200 || rec3.Header().Get("X-Cache") == "hit" {
		t.Fatalf("different body: status=%d cache=%q, want 200 miss", rec3.Code, rec3.Header().Get("X-Cache"))
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}
}

func TestExactMatchCacheSkipsStreams(t *testing.T) {
	srv, calls := replayUpstream(t, 0)
	h := New(replayCfg(srv.URL)).Handler()
	streamBody := `{"model":"nvidia/moonshotai/kimi-k3","stream":true,"messages":[{"role":"user","content":"hi"}]}`

	for i := 0; i < 2; i++ {
		rec := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", streamBody, nil)
		if rec.Code != 200 {
			t.Fatalf("stream %d: status=%d", i, rec.Code)
		}
		if rec.Header().Get("X-Cache") == "hit" {
			t.Fatalf("stream %d must never be served from cache", i)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (streams not cached)", got)
	}
}

func TestReplayDisabledByFlag(t *testing.T) {
	srv, calls := replayUpstream(t, 0)
	cfg := replayCfg(srv.URL)
	cfg.IdempotencyEnabled = false
	cfg.ResponseCacheEnabled = false
	h := New(cfg).Handler()

	for i := 0; i < 2; i++ {
		rec := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", replayBody,
			map[string]string{"Idempotency-Key": "kd"})
		if rec.Code != 200 {
			t.Fatalf("req %d: status=%d", i, rec.Code)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (replay disabled)", got)
	}
}

func TestFingerprintIgnoresStreamFlag(t *testing.T) {
	fp1, s1, ok1 := fingerprintBody([]byte(replayBody))
	fp2, s2, ok2 := fingerprintBody([]byte(`{"stream":true,` + replayBody[1:]))
	if !ok1 || !ok2 {
		t.Fatal("both bodies must fingerprint")
	}
	if fp1 != fp2 {
		t.Fatal("fingerprint must ignore the stream flag")
	}
	if s1 || !s2 {
		t.Fatalf("stream flags = %v, %v; want false, true", s1, s2)
	}
}
