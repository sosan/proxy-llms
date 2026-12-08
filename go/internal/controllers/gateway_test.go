package controllers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"proxy-llms-go/internal/types"
)

// usageUpstream answers a valid non-streaming chat completion with usage.
func usageUpstream(t *testing.T, prompt, completion int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c2","model":"moonshotai/kimi-k3","choices":[{"message":{"role":"assistant","content":"hola"},"finish_reason":"stop"}],"usage":{"prompt_tokens":`+
			strconv.Itoa(prompt)+`,"completion_tokens":`+strconv.Itoa(completion)+
			`,"total_tokens":`+strconv.Itoa(prompt+completion)+`}}`)
	}))
}

// failUpstream answers 500: not retried inside the provider (only 400/408/502/
// 503/504 are), but retryable by the fallback chain.
func failUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"boom"}`)
	}))
}

func TestVirtualKeysAuthAndRateLimit(t *testing.T) {
	upstream := usageUpstream(t, 1, 1)
	defer upstream.Close()
	cfg := types.Config{
		ProxyAPIKey:   "master",
		NVIDIABaseURL: upstream.URL,
		VirtualKeys: []types.VirtualKey{
			{Key: "vk-a", Name: "team-a", RequestsPerMinute: 2, Models: []string{"nvidia/"}},
			{Key: "vk-b", Name: "team-b", Models: []string{"openrouter/"}},
		},
	}
	h := New(cfg).Handler()
	body := `{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`

	// Wrong key → 401.
	if rec := doJSON(t, h, http.MethodPost, "/wrong/v1/chat/completions", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key: status=%d", rec.Code)
	}
	// Master key works.
	if rec := doJSON(t, h, http.MethodPost, "/master/v1/chat/completions", body); rec.Code != http.StatusOK {
		t.Fatalf("master key: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Virtual key works twice, third is 429.
	for i := 0; i < 2; i++ {
		if rec := doJSON(t, h, http.MethodPost, "/vk-a/v1/chat/completions", body); rec.Code != http.StatusOK {
			t.Fatalf("vk-a request %d: status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if rec := doJSON(t, h, http.MethodPost, "/vk-a/v1/chat/completions", body); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("vk-a over rpm: status=%d", rec.Code)
	}
	// Model allowlist: vk-b may not call nvidia.
	if rec := doJSON(t, h, http.MethodPost, "/vk-b/v1/chat/completions", body); rec.Code != http.StatusForbidden {
		t.Fatalf("vk-b allowlist: status=%d", rec.Code)
	}
}

func TestFallbackChainNonStream(t *testing.T) {
	fail := failUpstream(t)
	ok := usageUpstream(t, 10, 5)
	defer ok.Close()
	cfg := types.Config{
		NVIDIABaseURL:     fail.URL,
		OpenRouterBaseURL: ok.URL,
		OpenRouterAPIKey:  "x",
	}
	app := New(cfg)
	h := app.Handler()
	body := `{"model":["nvidia/moonshotai/kimi-k3","openrouter/openai/gpt-oss-120b:free"],"messages":[{"role":"user","content":"hi"}],"stream":false}`
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hola") {
		t.Fatalf("expected openrouter response, got: %s", rec.Body.String())
	}
	m := app.LastMetrics()
	if m == nil {
		t.Fatal("no metrics recorded")
	}
	if m.Provider != "openrouter" || m.Attempts != 2 {
		t.Fatalf("metrics provider=%s attempts=%d, want openrouter/2", m.Provider, m.Attempts)
	}
}

func TestFallbackChainAllFail(t *testing.T) {
	fail1 := failUpstream(t)
	fail2 := failUpstream(t)
	cfg := types.Config{
		NVIDIABaseURL:     fail1.URL,
		OpenRouterBaseURL: fail2.URL,
		OpenRouterAPIKey:  "x",
	}
	h := New(cfg).Handler()
	body := `{"model":["nvidia/moonshotai/kimi-k3","openrouter/openai/gpt-oss-120b:free"],"messages":[{"role":"user","content":"hi"}],"stream":false}`
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions", body)
	// The last candidate's upstream status is preserved (500 here).
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("all-fail status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFallbackChainStream(t *testing.T) {
	fail := failUpstream(t)
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"hola\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer stream.Close()
	cfg := types.Config{
		NVIDIABaseURL:     fail.URL,
		OpenRouterBaseURL: stream.URL,
		OpenRouterAPIKey:  "x",
	}
	h := New(cfg).Handler()
	body := `{"model":["nvidia/moonshotai/kimi-k3","openrouter/openai/gpt-oss-120b:free"],"messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions", body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("stream fallback status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCostTracking(t *testing.T) {
	upstream := usageUpstream(t, 1000, 500)
	defer upstream.Close()
	cfg := types.Config{
		ProxyAPIKey:   "master",
		NVIDIABaseURL: upstream.URL,
		ModelPrices: map[string]types.ModelPrice{
			"moonshotai/kimi-k3": {Input: 1.0, Output: 2.0}, // USD per 1M tokens
		},
	}
	app := New(cfg)
	h := app.Handler()
	body := `{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`
	rec := doJSON(t, h, http.MethodPost, "/master/v1/chat/completions", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := app.LastMetrics()
	if m == nil {
		t.Fatal("no metrics recorded")
	}
	// 1000*1/1e6 + 500*2/1e6 = 0.002
	if m.CostUSD < 0.001999 || m.CostUSD > 0.002001 {
		t.Fatalf("cost=%v, want 0.002", m.CostUSD)
	}
	if m.APIKey != "master" {
		t.Fatalf("api key=%q, want master", m.APIKey)
	}
	if m.Attempts != 1 {
		t.Fatalf("attempts=%d, want 1", m.Attempts)
	}
}

func TestGinapseHeartbeat(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/stats" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"total_observations":0}`)
	}))
	defer up.Close()
	cfg := types.Config{
		GinapseEnabled:  true,
		GinapseMode:     "go",
		GinapseLocalURL: up.URL,
		NVIDIABaseURL:   up.URL,
	}
	app := New(cfg)
	defer app.Close()
	app.ginapseHeartbeat()
	h := app.GinapseStatus()
	if h == nil || !h.OK || h.Checks < 1 || h.URL != up.URL {
		t.Fatalf("health after ok: %+v", h)
	}
	before := h.Checks
	app.ginapseHeartbeat()
	if h = app.GinapseStatus(); h == nil || h.Checks <= before {
		t.Fatalf("checks not incremented: before=%d now=%+v", before, h)
	}
	// /debug/slots carries the ginapse block.
	rec := doJSON(t, app.Handler(), http.MethodGet, "/debug/slots", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ginapse"`) {
		t.Fatalf("debug/slots missing ginapse: %d %s", rec.Code, rec.Body.String())
	}
	// Failing upstream flips OK to false with the status in Error.
	up.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	app.ginapseHeartbeat()
	if h = app.GinapseStatus(); h == nil || h.OK || !strings.Contains(h.Error, "500") {
		t.Fatalf("health after 500: %+v", h)
	}
}
