package controllers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"proxy-llms-go/internal/types"
)

// fakeUpstream serves both JSON and OpenAI-style SSE completions.
func fakeUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if req["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"model\":\"moonshotai/kimi-k3\",\"choices\":[{\"delta\":{\"content\":\"hola\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c2","model":"moonshotai/kimi-k3","choices":[{"message":{"role":"assistant","content":"hola"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
}

func TestChatCompletionEndToEnd(t *testing.T) {
	upstream := fakeUpstream(t)
	defer upstream.Close()
	app := New(types.Config{NVIDIABaseURL: upstream.URL, LogMetrics: true})
	h := app.Handler()

	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("non-stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"success":true`) || !strings.Contains(rec.Body.String(), "hola") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}

	rec = doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "data: ") ||
		!strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content-type=%q", got)
	}

	rec = doJSON(t, h, http.MethodGet, "/metrics", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"totalRequests":2`) {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body.String())
	}
}

func TestClaudeMessagesEndToEnd(t *testing.T) {
	upstream := fakeUpstream(t)
	defer upstream.Close()
	cfg := types.Config{
		AnthropicOpusModel: "nvidia/moonshotai/kimi-k3",
		NVIDIABaseURL:      upstream.URL,
	}
	h := New(cfg).Handler()

	rec := doJSON(t, h, http.MethodPost, "/tok/v1/messages",
		`{"model":"claude-3-opus","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("messages status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"content"`) || !strings.Contains(rec.Body.String(), "hola") {
		t.Fatalf("unexpected Claude response: %s", rec.Body.String())
	}

	rec = doJSON(t, h, http.MethodPost, "/tok/v1/messages",
		`{"model":"claude-3-opus","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "event: message_start") ||
		!strings.Contains(body, "event: message_stop") || !strings.Contains(body, "hola") {
		t.Fatalf("claude stream status=%d body=%s", rec.Code, body)
	}
}
