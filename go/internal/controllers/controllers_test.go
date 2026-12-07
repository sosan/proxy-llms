package controllers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/middleware"
	"proxy-llms-go/internal/types"
)

func newTestApp(cfg types.Config) *App { return New(cfg) }

func doJSON(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAccessLogIsWritten(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)

	app := newTestApp(types.Config{})
	h := app.Handler()
	logger.Configure(true, false, false) // after New(), which resets the flags

	rec := doJSON(t, h, http.MethodGet, "/health", "")
	if rec.Code != 200 {
		t.Fatalf("health status=%d", rec.Code)
	}
	rec = doJSON(t, h, http.MethodGet, "/some-token/v1/models", "")
	if rec.Code != 200 {
		t.Fatalf("models status=%d", rec.Code)
	}

	joined := strings.Join(logger.Tail(10_000), "\n")
	if !strings.Contains(joined, "[access] GET /health -> 200") {
		t.Errorf("missing access line for /health: %q", joined)
	}
	if !strings.Contains(joined, "[access] GET /***/v1/models -> 200") {
		t.Errorf("token route must be redacted in access log: %q", joined)
	}
	if strings.Contains(joined, "some-token") {
		t.Errorf("access log leaked the token: %q", joined)
	}

	// /debug/slots is polled by the TUI every couple of seconds: it must not
	// produce access lines (neither in the TUI pane nor in the file log).
	rec = doJSON(t, h, http.MethodGet, "/debug/slots?provider=nvidia", "")
	if rec.Code != 200 {
		t.Fatalf("debug/slots status=%d", rec.Code)
	}
	joined = strings.Join(logger.Tail(10_000), "\n")
	if strings.Contains(joined, "[access] GET /debug/slots") {
		t.Errorf("access line for TUI-polled /debug/slots: %q", joined)
	}
}

func TestPublicEndpoints(t *testing.T) {
	app := newTestApp(types.Config{})
	h := app.Handler()

	cases := []struct {
		method, path, contains string
		status                 int
	}{
		{http.MethodGet, "/health", `"status":"healthy"`, 200},
		{http.MethodGet, "/", `{"status":"ok"}`, 200},
		{http.MethodPost, "/stop", `"cancelled_count":0`, 200},
		{http.MethodGet, "/token/v1/models", `"object":"list"`, 200},
		{http.MethodHead, "/health", "", 204},
		{http.MethodOptions, "/token/v1/messages", "", 204},
	}
	for _, tc := range cases {
		rec := doJSON(t, h, tc.method, tc.path, "")
		if rec.Code != tc.status {
			t.Errorf("%s %s: status=%d want %d", tc.method, tc.path, rec.Code, tc.status)
		}
		if !strings.Contains(rec.Body.String(), tc.contains) {
			t.Errorf("%s %s: body=%q want substring %q", tc.method, tc.path, rec.Body.String(), tc.contains)
		}
	}
}

func TestCountTokens(t *testing.T) {
	h := newTestApp(types.Config{}).Handler()
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/messages/count_tokens", `{"model":"x"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"input_tokens":0`) {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodPost, "/tok/v1/messages/count_tokens", `{`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Invalid JSON body") {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestProxyAuth(t *testing.T) {
	h := newTestApp(types.Config{ProxyAPIKey: "secret"}).Handler()
	rec := doJSON(t, h, http.MethodGet, "/wrong/v1/models", "")
	if rec.Code != 401 || strings.TrimSpace(rec.Body.String()) != `{"error":"Unauthorized"}` {
		t.Fatalf("unexpected auth response: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodGet, "/secret/v1/models", "")
	if rec.Code != 200 {
		t.Fatalf("valid token rejected: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMetricsAuth(t *testing.T) {
	h := newTestApp(types.Config{MetricsToken: "mtoken"}).Handler()
	before := len(logger.Tail(10_000))
	if rec := doJSON(t, h, http.MethodGet, "/metrics", ""); rec.Code != 403 {
		t.Fatalf("metrics auth: %d %s", rec.Code, rec.Body.String())
	}
	lines := logger.Tail(10_000)
	if len(lines) <= before || !strings.Contains(lines[len(lines)-1], "[metrics] Unauthorized") {
		t.Fatalf("metrics auth failure not logged: %v", lines[before:])
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Metrics-Token", "mtoken")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"summary"`) {
		t.Fatalf("metrics response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatValidation(t *testing.T) {
	h := newTestApp(types.Config{}).Handler()
	cases := []struct{ body, want string }{
		{`{`, "Invalid or missing request body"},
		{`{}`, "Model not specified in request body"},
		{`{"model":"gpt-oss"}`, "Invalid model format"},
		{`{"model":"bogus/x"}`, "Unknown provider"},
		{`{"model":"claude/x"}`, "Unknown provider type"},
	}
	for _, tc := range cases {
		rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions", tc.body)
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("body %s => %d %s, want %q", tc.body, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestClaudeMessagesMapping(t *testing.T) {
	h := newTestApp(types.Config{}).Handler()
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/messages", `{"model":"claude-3-opus","messages":[]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "not supported") {
		t.Fatalf("unmapped model: %d %s", rec.Code, rec.Body.String())
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","model":"x","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer upstream.Close()
	cfg := types.Config{
		AnthropicSonnetModel: "nvidia/moonshotai/kimi-k3",
		NVIDIABaseURL:        upstream.URL,
	}
	h = newTestApp(cfg).Handler()
	rec = doJSON(t, h, http.MethodPost, "/tok/v1/messages", `{"model":"claude-sonnet","messages":[]}`)
	if rec.Code == 400 && strings.Contains(rec.Body.String(), "not supported") {
		t.Fatalf("mapped model was rejected without upstream: %s", rec.Body.String())
	}
}

func TestProcessStreamSingleEvent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()
	app := newTestApp(types.Config{NVIDIABaseURL: upstream.URL})
	h := app.Handler()
	rec := doJSON(t, h, http.MethodPost, "/api/process", `{"model":"nvidia/moonshotai/kimi-k3","messages":[]}`)
	if rec.Code != 200 {
		t.Fatalf("process start: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "statusUrl") {
		t.Fatalf("missing status URL: %s", rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodGet, "/api/status/not-found", "")
	if rec.Code != 200 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodGet, "/api/stream/not-found", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "data: ") {
		t.Fatalf("stream: %d %s", rec.Code, rec.Body.String())
	}
}

func TestParseWindowBucket(t *testing.T) {
	for input, want := range map[string]int{"": 1, "2": 2, "3h": 3, "1d": 24, "bad": 1, "1|": 1} {
		if got := parseWindow(input); got != want {
			t.Errorf("parseWindow(%q)=%d want %d", input, got, want)
		}
	}
	for input, want := range map[string]int{"": 5, "2": 2, "3h": 180, "1m": 1, "bad": 5, "1|": 1} {
		if got := parseBucket(input); got != want {
			t.Errorf("parseBucket(%q)=%d want %d", input, got, want)
		}
	}
}

func TestAuthMiddlewareDisabledWithoutKey(t *testing.T) {
	handler := middleware.Auth("", nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(202)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/anything", nil))
	if rec.Code != 202 {
		t.Fatalf("auth disabled: %d", rec.Code)
	}
}

func TestModelResolution(t *testing.T) {
	if got, err := config.ResolveModel(config.ProviderConfigs["nvidia"], "nvidia/z-ai/glm5.1"); err != nil || got != "z-ai/glm-5.1" {
		t.Fatalf("resolveModel alias: %q %v", got, err)
	}
	if got, err := config.ResolveModel(config.ProviderConfigs["nvidia"], "moonshotai/kimi-k3"); err != nil || got != "moonshotai/kimi-k3" {
		t.Fatalf("resolveModel full id: %q %v", got, err)
	}
	if got := config.ResolveAnthropicModel(types.Config{AnthropicOpusModel: "nvidia/x"}, "CLAUDE-3-OPUS"); got != "nvidia/x" {
		t.Fatalf("anthropic mapping: %q", got)
	}
}

func TestAccessLogDistinguishesLocalAndUpstream429(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)

	// A local denial carries X-RateLimit-Reason; a real NVIDIA 429 does not.
	for _, tc := range []struct {
		reason, want string
	}{
		{"circuit_open", "[LOCAL 429 reason=circuit_open — no request sent to NVIDIA API]"},
		{"", "[NVIDIA API 429 — denied by NVIDIA API]"},
	} {
		h := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.reason != "" {
				w.Header().Set("X-RateLimit-Reason", tc.reason)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		lines := logger.Tail(5)
		if !strings.Contains(strings.Join(lines, "\n"), tc.want) {
			t.Errorf("missing %q in %v", tc.want, lines)
		}
	}
}

func TestProxySSERetriesEmptyUpstreamOnce(t *testing.T) {
	var got types.RequestMetrics
	c := metrics.NewCollector(nil, types.Config{}, "req-empty", "m", "nvidia", true, 0)
	c.OnMetrics = func(m types.RequestMetrics) { got = m }

	empty := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		// A valid data line with no choices: the first-chunk marker fires but
		// no content is produced, which is the observed NVIDIA failure mode.
		Body: io.NopCloser(strings.NewReader("data: {}\n\n")),
	}
	retries := 0
	retry := func() (*http.Response, error) {
		retries++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"X-Request-Id": []string{"upstream-123"}},
			Body: io.NopCloser(strings.NewReader(
				"data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")),
		}, nil
	}

	rec := httptest.NewRecorder()
	proxySSE(rec, empty, c, 0, false, retry)
	body := rec.Body.String()
	if !strings.Contains(body, "ok") || !strings.Contains(body, "[DONE]") {
		t.Fatalf("client did not receive the retried stream: %q", body)
	}
	if strings.Contains(body, "incomplete_stream") {
		t.Fatalf("client saw an error before the retry: %q", body)
	}
	if retries != 1 {
		t.Fatalf("retry calls=%d want 1", retries)
	}
	if got.Retries != 1 || got.Chunks == 0 || got.EOFKind != "done" || got.UpstreamRequestID != "upstream-123" {
		t.Fatalf("metrics not captured: %+v", got)
	}
}

func TestProxySSEDoesNotRetryWhenStreamHasContent(t *testing.T) {
	c := metrics.NewCollector(nil, types.Config{}, "req-ok", "m", "nvidia", true, 0)
	upstream := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\n")),
	}
	called := false
	proxySSE(httptest.NewRecorder(), upstream, c, 0, false, func() (*http.Response, error) {
		called = true
		return nil, nil
	})
	if called {
		t.Fatal("must not retry a stream that already produced content")
	}
}
