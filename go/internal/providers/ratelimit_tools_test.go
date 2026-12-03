package providers

import (
	"context"
	"io"
	"strings"
	"testing"

	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/types"
)

func TestToolResultCost(t *testing.T) {
	payload := types.Payload{
		"messages": []any{
			map[string]any{"role": "user", "content": "weather?"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "1", "function": map[string]any{"name": "get_weather"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "1", "content": "sunny"},
		},
	}
	if got := ToolResultCost(payload); got != 1 {
		t.Fatalf("ToolResultCost=%d want 1 (only the new tool result)", got)
	}
}

// Regression: a long history full of old tool results must not inflate the
// cost of a fresh request — only tool results after the last assistant
// message count, otherwise one request can exceed the whole rpm budget and
// be denied quota_full with an empty window.
func TestToolResultCostIgnoresOldHistory(t *testing.T) {
	messages := []any{}
	for i := 0; i < 40; i++ {
		messages = append(messages,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "old", "function": map[string]any{"name": "Bash"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "old", "content": "old output"},
		)
	}
	// Last turn: assistant asked for one tool call, harness sends one result.
	messages = append(messages,
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"id": "new", "function": map[string]any{"name": "Read"}},
		}},
		map[string]any{"role": "tool", "tool_call_id": "new", "content": "new output"},
		map[string]any{"role": "user", "content": "test message"},
	)
	payload := types.Payload{"messages": messages}
	if got := ToolResultCost(payload); got != 1 {
		t.Fatalf("ToolResultCost=%d want 1 (old history must not count)", got)
	}

	// And the limiter must allow the request even with a small budget.
	l := ratelimit.New(types.Config{NVMaxRequestsPerMinute: "4"})
	res, err := l.ReserveWithCost(context.Background(), "nvidia", 1+ToolResultCost(payload))
	if err != nil || !res.Allowed {
		t.Fatalf("request with long history denied: allowed=%v err=%v", res.Allowed, err)
	}
}

func TestToolCallCountingBodyChargesOnce(t *testing.T) {
	l := ratelimit.New(types.Config{NVMaxRequestsPerMinute: "40"})
	// Reserve one slot so the window has a baseline; tool calls add two more.
	r, err := l.ReserveWithCost(context.Background(), "nvidia", 1)
	if err != nil {
		t.Fatal(err)
	}
	l.InflightDone("nvidia", r.Token)

	sse := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\"}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\":1}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_2\"}]}}]}\n\n" +
		"data: [DONE]\n\n"
	body := newToolCallCountingBody(io.NopCloser(strings.NewReader(sse)), l, "nvidia")
	data, err := io.ReadAll(body)
	if err != nil || !strings.Contains(string(data), "[DONE]") {
		t.Fatalf("body passthrough failed: %q %v", data, err)
	}
	status := l.Status("nvidia").SlidingWindow
	if status.RequestsInWindow != 3 {
		t.Fatalf("requests in window=%d want 3 (1 request + 2 tool calls)", status.RequestsInWindow)
	}
	// Closing again must not double-charge.
	body.Close()
	if got := l.Status("nvidia").SlidingWindow.RequestsInWindow; got != 3 {
		t.Fatalf("double charge on close: %d", got)
	}
}
