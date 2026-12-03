package rtk

import (
	"fmt"
	"strings"

	"proxy-llms-go/internal/types"
)

// CompressionHit records one successfully compressed tool-result blob.
type CompressionHit struct {
	Shape  string `json:"shape"`
	Filter string `json:"filter"`
	Saved  int    `json:"saved"`
}

// CompressionStats mirrors CompressStats from src/interfaces/rtk.ts.
type CompressionStats struct {
	BytesBefore int              `json:"bytesBefore"`
	BytesAfter  int              `json:"bytesAfter"`
	Hits        []CompressionHit `json:"hits"`
}

// CompressMessages compresses tool_result/tool-output content in place inside
// a request payload. The boolean mirrors the TS `enabled` flag: when false a
// zero-value stats object is returned and the payload is untouched.
//
// Supported shapes: OpenAI chat tool messages, OpenAI Responses
// function_call_output, Claude tool_result blocks (string or array) and Kiro
// conversationState histories. Error traces are always preserved.
func CompressMessages(payload types.Payload, verbose bool) CompressionStats {
	stats := CompressionStats{}
	if !verbose || payload == nil {
		return stats
	}
	if state, ok := payload["conversationState"]; ok && state != nil {
		compressKiro(state, &stats)
		return stats
	}
	items := asSlice(payload["messages"])
	if items == nil {
		items = asSlice(payload["input"])
	}
	if items == nil {
		return stats
	}

	for _, raw := range items {
		msg := asMap(raw)
		if msg == nil {
			continue
		}
		// OpenAI Responses: {type:"function_call_output", output: string|parts}
		if msg["type"] == "function_call_output" {
			if text, ok := msg["output"].(string); ok {
				msg["output"] = compressText(text, &stats, "openai-responses-string")
			} else if parts := asSlice(msg["output"]); parts != nil {
				for _, rawPart := range parts {
					part := asMap(rawPart)
					if part != nil && part["type"] == "input_text" {
						if text, ok := part["text"].(string); ok {
							part["text"] = compressText(text, &stats, "openai-responses-array")
						}
					}
				}
			}
			continue
		}
		// OpenAI tool message with string content.
		if msg["role"] == "tool" {
			if text, ok := msg["content"].(string); ok {
				msg["content"] = compressText(text, &stats, "openai-tool")
				continue
			}
			// OpenAI tool message with an array of text parts.
			for _, rawPart := range asSlice(msg["content"]) {
				part := asMap(rawPart)
				if part != nil && part["type"] == "text" {
					if text, ok := part["text"].(string); ok {
						part["text"] = compressText(text, &stats, "openai-tool-array")
					}
				}
			}
			continue
		}
		// Claude blocks array with tool_result entries.
		for _, rawBlock := range asSlice(msg["content"]) {
			block := asMap(rawBlock)
			if block == nil || block["type"] != "tool_result" || block["is_error"] == true {
				continue
			}
			if text, ok := block["content"].(string); ok {
				block["content"] = compressText(text, &stats, "claude-string")
			} else if parts := asSlice(block["content"]); parts != nil {
				for _, rawPart := range parts {
					part := asMap(rawPart)
					if part != nil && part["type"] == "text" {
						if text, ok := part["text"].(string); ok {
							part["text"] = compressText(text, &stats, "claude-array")
						}
					}
				}
			}
		}
	}
	return stats
}

// compressKiro handles conversationState.history + currentMessage.
func compressKiro(state any, stats *CompressionStats) {
	stateMap := asMap(state)
	if stateMap == nil {
		return
	}
	messages := asSlice(stateMap["history"])
	if current := asMap(stateMap["currentMessage"]); current != nil {
		messages = append(append([]any{}, messages...), current)
	}
	for _, rawMsg := range messages {
		msg := asMap(rawMsg)
		if msg == nil {
			continue
		}
		userMessage := asMap(msg["userInputMessage"])
		context := asMap(userMessage["userInputMessageContext"])
		for _, rawResult := range asSlice(context["toolResults"]) {
			result := asMap(rawResult)
			if result == nil || result["status"] == "error" {
				continue
			}
			for _, rawPart := range asSlice(result["content"]) {
				part := asMap(rawPart)
				if part == nil {
					continue
				}
				if text, ok := part["text"].(string); ok {
					part["text"] = compressText(text, stats, "kiro-tool-result")
				}
			}
		}
	}
}

// compressText applies the detected filter and updates stats. The result never
// grows the input and is never empty.
func compressText(text string, stats *CompressionStats, shape string) string {
	bytesIn := len(text)
	stats.BytesBefore += bytesIn
	if bytesIn < MinCompressSize || bytesIn > RawCap {
		stats.BytesAfter += bytesIn
		return text
	}
	filter := AutoDetectFilter(text)
	if filter == nil {
		stats.BytesAfter += bytesIn
		return text
	}
	out := SafeApply(filter, text)
	if out == "" || len(out) >= bytesIn {
		stats.BytesAfter += bytesIn
		return text
	}
	stats.BytesAfter += len(out)
	stats.Hits = append(stats.Hits, CompressionHit{
		Shape: shape, Filter: filter.Name, Saved: bytesIn - len(out),
	})
	return out
}

// FormatRtkLog renders a one-line summary of the compression stats. It returns
// an empty string when no filter produced a hit (TS returns null).
func FormatRtkLog(stats CompressionStats) string {
	if len(stats.Hits) == 0 {
		return ""
	}
	saved := stats.BytesBefore - stats.BytesAfter
	pct := "0"
	if stats.BytesBefore > 0 {
		pct = fmt.Sprintf("%.1f", float64(saved)/float64(stats.BytesBefore)*100)
	}
	seen := make(map[string]bool)
	filters := make([]string, 0)
	for _, hit := range stats.Hits {
		if !seen[hit.Filter] {
			seen[hit.Filter] = true
			filters = append(filters, hit.Filter)
		}
	}
	return fmt.Sprintf("[RTK] saved %dB / %dB (%s%%) via [%s] hits=%d",
		saved, stats.BytesBefore, pct, strings.Join(filters, ","), len(stats.Hits))
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	a, _ := v.([]any)
	return a
}
