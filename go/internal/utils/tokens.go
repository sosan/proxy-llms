package utils

import (
	"encoding/json"
	"strings"

	"proxy-llms-go/internal/types"
)

// EstimateTokens approximates the token count of a text without an external
// tokenizer. Latin text is estimated at ~4 chars/token; CJK and other wide
// runes count as one token each. Good enough for context-window guardrails.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	tokens := 0
	latin := 0
	for _, r := range s {
		if r > 0x2E80 { // CJK, emoji and other wide scripts: ~1 token per rune
			if latin > 0 {
				tokens += (latin + 3) / 4
				latin = 0
			}
			tokens++
		} else {
			latin++
		}
	}
	if latin > 0 {
		tokens += (latin + 3) / 4
	}
	return max(1, tokens)
}

// messageOverheadTokens approximates the per-message structural overhead
// (role, separators) that chat templates add.
const messageOverheadTokens = 4

// messageText extracts the human/tool-readable text of one chat message:
// role, string content, text blocks, tool call names/arguments and tool
// result content.
func messageText(msg any) string {
	m, ok := msg.(map[string]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	if role, ok := m["role"].(string); ok {
		b.WriteString(role)
		b.WriteByte(' ')
	}
	writeContentText(&b, m["content"])
	for _, raw := range asAnySlice(m["tool_calls"]) {
		if call, ok := raw.(map[string]any); ok {
			if fn, ok := call["function"].(map[string]any); ok {
				if name, ok := fn["name"].(string); ok {
					b.WriteString(name)
					b.WriteByte(' ')
				}
				switch args := fn["arguments"].(type) {
				case string:
					b.WriteString(args)
				case nil:
				default:
					if raw, err := json.Marshal(args); err == nil {
						b.Write(raw)
					}
				}
			}
		}
	}
	return b.String()
}

func writeContentText(b *strings.Builder, content any) {
	switch c := content.(type) {
	case string:
		b.WriteString(c)
	case []any:
		for _, block := range c {
			if bm, ok := block.(map[string]any); ok {
				if text, ok := bm["text"].(string); ok {
					b.WriteString(text)
					b.WriteByte(' ')
				}
				writeContentText(b, bm["content"]) // tool_result blocks
			}
		}
	}
}

func asAnySlice(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

// ContextEstimate is the token-based view of a request's context window.
type ContextEstimate struct {
	Messages          int `json:"messages"`
	Tokens            int `json:"tokens"`            // estimated tokens of the whole context
	LastMessageTokens int `json:"lastMessageTokens"` // estimated tokens of the last message only
	MaxTokens         int `json:"maxTokens"`         // configured ceiling (NIM_MAX_CONTEXT_TOKENS)
}

// EstimateContext tokenizes the payload's messages: total context tokens plus
// the last message alone (the one the harness just sent back).
func EstimateContext(payload types.Payload, maxTokens int) ContextEstimate {
	messages := payload.Messages()
	est := ContextEstimate{Messages: len(messages), MaxTokens: maxTokens}
	for i, msg := range messages {
		tokens := messageOverheadTokens + EstimateTokens(messageText(msg))
		est.Tokens += tokens
		if i == len(messages)-1 {
			est.LastMessageTokens = tokens
		}
	}
	return est
}
