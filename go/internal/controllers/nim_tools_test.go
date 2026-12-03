package controllers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/types"
)

// nimToolUpstream records the payloads it receives and answers with tool calls
// (or with an OpenAI SSE stream containing tool-call deltas).
func nimToolUpstream(t *testing.T, seen chan<- types.Payload) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload types.Payload
		_ = json.NewDecoder(r.Body).Decode(&payload)
		select {
		case seen <- payload:
		default:
		}
		stream, _ := payload["stream"].(bool)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"c1","model":"kimi-k3","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Madrid\"}"}}]}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c2","model":"kimi-k3","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Madrid\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
}

func recvPayload(t *testing.T, ch <-chan types.Payload) types.Payload {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive a request")
		return nil
	}
}

func TestNIMToolCallNonStreamingChat(t *testing.T) {
	seen := make(chan types.Payload, 4)
	upstream := nimToolUpstream(t, seen)
	defer upstream.Close()
	h := New(types.Config{NVIDIABaseURL: upstream.URL}).Handler()

	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","stream":false,"messages":[{"role":"user","content":"weather?"}],"tools":[{"type":"function","function":{"name":"get_weather"}}]}`)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Choices []struct {
				Message struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Success || len(response.Data.Choices) == 0 {
		t.Fatalf("bad response: %s", rec.Body.String())
	}
	msg := response.Data.Choices[0].Message
	if msg.Content == nil || *msg.Content != "" {
		t.Fatalf("content not normalized: %v", msg.Content)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "get_weather" ||
		msg.ToolCalls[0].Function.Arguments != `{"city":"Madrid"}` {
		t.Fatalf("tool call lost: %+v", msg.ToolCalls)
	}
	sent := recvPayload(t, seen)
	if _, ok := sent["tools"]; !ok {
		t.Fatal("tools were dropped before reaching NIM")
	}
}

func TestNIMToolCallNonStreamingClaude(t *testing.T) {
	seen := make(chan types.Payload, 4)
	upstream := nimToolUpstream(t, seen)
	defer upstream.Close()
	cfg := types.Config{
		AnthropicOpusModel: "nvidia/z-ai/glm5.1", // has supportsToolCalling:false
		NVIDIABaseURL:      upstream.URL,
	}
	h := New(cfg).Handler()
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/messages",
		`{"model":"claude-3-opus","stream":false,"messages":[{"role":"user","content":"weather?"}],"tools":[{"name":"get_weather","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto"}}`)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"type":"tool_use"`) ||
		!strings.Contains(rec.Body.String(), "get_weather") {
		t.Fatalf("tool_use block missing: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Madrid") {
		t.Fatalf("tool input missing: %s", rec.Body.String())
	}
	sent := recvPayload(t, seen)
	if _, ok := sent["tools"]; !ok {
		t.Fatal("tools were stripped despite the harness sending them")
	}
}

func TestNIMToolCallStreaming(t *testing.T) {
	seen := make(chan types.Payload, 4)
	upstream := nimToolUpstream(t, seen)
	defer upstream.Close()
	h := New(types.Config{NVIDIABaseURL: upstream.URL}).Handler()

	// OpenAI endpoint: raw SSE passthrough with tool-call fragments.
	rec := doJSON(t, h, http.MethodPost, "/tok/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","stream":true,"messages":[{"role":"user","content":"weather?"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "get_weather") ||
		!strings.Contains(rec.Body.String(), "tool_calls") {
		t.Fatalf("chat stream: %d %s", rec.Code, rec.Body.String())
	}

	// Claude endpoint: tool-call deltas become Anthropic content blocks.
	cfg := types.Config{AnthropicOpusModel: "nvidia/moonshotai/kimi-k3", NVIDIABaseURL: upstream.URL}
	h = New(cfg).Handler()
	rec = doJSON(t, h, http.MethodPost, "/tok/v1/messages",
		`{"model":"claude-3-opus","stream":true,"messages":[{"role":"user","content":"weather?"}]}`)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "event: content_block_start") ||
		!strings.Contains(body, `"type":"tool_use"`) || !strings.Contains(body, "input_json_delta") ||
		!strings.Contains(body, "event: message_stop") {
		t.Fatalf("claude tool stream: %d %s", rec.Code, body)
	}
}

func TestHarnessRouteWithoutToken(t *testing.T) {
	seen := make(chan types.Payload, 4)
	upstream := nimToolUpstream(t, seen)
	defer upstream.Close()
	h := New(types.Config{NVIDIABaseURL: upstream.URL}).Handler()
	rec := doJSON(t, h, http.MethodPost, "/v1/chat/completions",
		`{"model":"nvidia/moonshotai/kimi-k3","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("tokenless harness route: %d %s", rec.Code, rec.Body.String())
	}

	// With a proxy key configured, the same path must be rejected.
	h = New(types.Config{NVIDIABaseURL: upstream.URL, ProxyAPIKey: "secret"}).Handler()
	rec = doJSON(t, h, http.MethodPost, "/v1/chat/completions", `{}`)
	if rec.Code != 401 {
		t.Fatalf("tokenless route must be protected: %d %s", rec.Code, rec.Body.String())
	}
}
