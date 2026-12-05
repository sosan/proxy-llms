package controllers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"proxy-llms-go/internal/types"
)

func doJSONWithHeaders(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTraceparentPropagatesUpstream(t *testing.T) {
	var mu sync.Mutex
	var gotTP, gotTS, gotBaggage string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotTP = r.Header.Get("traceparent")
		gotTS = r.Header.Get("tracestate")
		gotBaggage = r.Header.Get("baggage")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	cfg := types.Config{NVIDIABaseURL: upstream.URL}
	h := New(cfg).Handler()
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parent = "00f067aa0ba902b7"
	rec := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{
			"traceparent": "00-" + traceID + "-" + parent + "-01",
			"tracestate":  "vendor=abc",
			"baggage":     "secret=nope",
		})
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	parts := strings.Split(gotTP, "-")
	if len(parts) != 4 || parts[0] != "00" || parts[1] != traceID || parts[3] != "01" {
		t.Fatalf("upstream traceparent = %q", gotTP)
	}
	if len(parts[2]) != 16 || parts[2] == parent {
		t.Fatalf("upstream parent span must be the proxy's fresh span, got %q", parts[2])
	}
	if gotTS != "vendor=abc" {
		t.Fatalf("tracestate not forwarded: %q", gotTS)
	}
	if gotBaggage != "" {
		t.Fatalf("baggage must never be forwarded, got %q", gotBaggage)
	}
	respTP := rec.Header().Get("traceparent")
	rparts := strings.Split(respTP, "-")
	if len(rparts) != 4 || rparts[1] != traceID || rparts[2] != parts[2] {
		t.Fatalf("response traceparent = %q, want same trace and proxy span %q", respTP, parts[2])
	}
}

func TestInvalidTraceparentDroppedNotRefused(t *testing.T) {
	var mu sync.Mutex
	var gotTP string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotTP = r.Header.Get("traceparent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	cfg := types.Config{NVIDIABaseURL: upstream.URL}
	h := New(cfg).Handler()
	rec := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"traceparent": "broken-value"})
	if rec.Code != 200 {
		t.Fatalf("invalid traceparent must not be refused: status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if gotTP != "" {
		t.Fatalf("invalid traceparent must not reach upstream, got %q", gotTP)
	}
	if rec.Header().Get("traceparent") != "" {
		t.Fatal("no traceparent expected in response for invalid input")
	}
}
