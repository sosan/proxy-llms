package utils

import (
	"strings"
	"testing"

	"proxy-llms-go/internal/types"
)

func TestEstimateTokens(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("empty=%d want 0", got)
	}
	if got := EstimateTokens("hola"); got != 1 {
		t.Fatalf("short=%d want 1", got)
	}
	long := strings.Repeat("a", 400)
	if got := EstimateTokens(long); got < 90 || got > 110 {
		t.Fatalf("400 ascii chars ≈ 100 tokens, got %d", got)
	}
	cjk := strings.Repeat("字", 100)
	if got := EstimateTokens(cjk); got != 100 {
		t.Fatalf("100 CJK runes ≈ 100 tokens, got %d", got)
	}
}

func TestEstimateContext(t *testing.T) {
	payload := types.Payload{"messages": []any{
		map[string]any{"role": "user", "content": strings.Repeat("a", 400)},
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "respuesta"},
		}},
		map[string]any{"role": "user", "content": "último mensaje"},
	}}
	est := EstimateContext(payload, 200_000)
	if est.Messages != 3 {
		t.Fatalf("messages=%d want 3", est.Messages)
	}
	if est.Tokens <= est.LastMessageTokens {
		t.Fatalf("total %d must exceed last-message %d", est.Tokens, est.LastMessageTokens)
	}
	if est.MaxTokens != 200_000 {
		t.Fatalf("max=%d", est.MaxTokens)
	}
	// Tool calls and tool results count toward the estimate.
	withTools := types.Payload{"messages": []any{
		map[string]any{"role": "assistant", "tool_calls": []any{
			map[string]any{"function": map[string]any{"name": "Bash", "arguments": `{"command":"ls"}`}},
		}},
		map[string]any{"role": "tool", "content": []any{
			map[string]any{"type": "tool_result", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 800)}}},
		}},
	}}
	est2 := EstimateContext(withTools, 0)
	if est2.Tokens < 200 {
		t.Fatalf("tool content not counted: %+v", est2)
	}
}
