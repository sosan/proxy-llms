package providers

import (
	"encoding/json"
	"strings"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/types"
)

// ResponseKind classifies a successful OpenAI-compatible completion. A single
// response can be plain text, a tool invocation, or both (reasoning text plus
// tool_calls) — the NIM provider used to reject every tool-only response.
type ResponseKind int

const (
	ResponseEmpty ResponseKind = iota
	ResponseText
	ResponseToolCall
	ResponseMixed
)

// ResponseParts is the normalized view of the first choice's message.
type ResponseParts struct {
	Kind         ResponseKind
	Content      string
	ToolCalls    []map[string]any
	FinishReason string
}

// ClassifyOpenAIResponse inspects a decoded 200 response and returns the
// usable parts of its first choice. An absent message, or a message with no
// text and no tool calls, is ResponseEmpty.
func ClassifyOpenAIResponse(value any) ResponseParts {
	var out ResponseParts
	obj, ok := value.(map[string]any)
	if !ok {
		return out
	}
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		return out
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return out
	}
	out.FinishReason, _ = choice["finish_reason"].(string)
	message, ok := choice["message"].(map[string]any)
	if !ok {
		return out
	}
	out.Content, _ = message["content"].(string)
	for _, raw := range asSlice(message["tool_calls"]) {
		call, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		out.ToolCalls = append(out.ToolCalls, call)
	}
	switch {
	case out.Content != "" && len(out.ToolCalls) > 0:
		out.Kind = ResponseMixed
	case len(out.ToolCalls) > 0:
		out.Kind = ResponseToolCall
	case out.Content != "":
		out.Kind = ResponseText
	default:
		out.Kind = ResponseEmpty
	}
	return out
}

func asSlice(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return nil
}

// ValidateOpenAIResponse accepts text, tool-call and mixed responses. It only
// rejects a 200 with no choices or with neither content nor tool_calls.
func ValidateOpenAIResponse(value any) error {
	obj, ok := value.(map[string]any)
	if !ok {
		return malformedResponse("NVIDIA returned empty or invalid JSON")
	}
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		return malformedResponse("NVIDIA returned a response with no choices")
	}
	if ClassifyOpenAIResponse(value).Kind == ResponseEmpty {
		return malformedResponse("NVIDIA returned a response with empty content")
	}
	return nil
}

func malformedResponse(detail string) *apierror.Error {
	return apierror.New(detail, 422, "upstream_malformed_response",
		"NVIDIA returned an empty response. Retry the request or try a different model.", nil)
}

// NormalizeOpenAIResponse makes a tool-call response well-formed for both
// OpenAI clients and the Claude transformer:
//   - content:null becomes "" when tool_calls are present;
//   - every tool call gets id, type:"function", function.name and a JSON-string
//     arguments field (object arguments are marshalled, missing ones -> "{}").
//
// The value is mutated in place and returned for convenience.
func NormalizeOpenAIResponse(value any) any {
	obj, ok := value.(map[string]any)
	if !ok {
		return value
	}
	parts := ClassifyOpenAIResponse(obj)
	if parts.Kind == ResponseEmpty {
		return obj
	}
	choices, _ := obj["choices"].([]any)
	choice, _ := choices[0].(map[string]any)
	message, _ := choice["message"].(map[string]any)
	if message == nil {
		return obj
	}
	if parts.Kind == ResponseToolCall || parts.Kind == ResponseMixed {
		if _, exists := message["content"]; !exists || message["content"] == nil {
			message["content"] = ""
		}
	}
	normalized := make([]any, 0, len(parts.ToolCalls))
	for _, call := range parts.ToolCalls {
		out := copyMap(call)
		if id, _ := out["id"].(string); id == "" {
			out["id"] = generatedID("call_")
		}
		out["type"] = "function"
		fn := copyMap(asMap(out["function"]))
		name, _ := fn["name"].(string)
		if name == "" {
			fn["name"] = "unknown"
		}
		args, exists := fn["arguments"]
		switch v := args.(type) {
		case string:
			if strings.TrimSpace(v) == "" {
				fn["arguments"] = "{}"
			} else if !json.Valid([]byte(v)) {
				b, err := json.Marshal(map[string]any{"raw": v})
				if err != nil {
					fn["arguments"] = "{}"
				} else {
					fn["arguments"] = string(b)
				}
			}
		case nil:
			if !exists {
				fn["arguments"] = "{}"
			} else {
				fn["arguments"] = "{}"
			}
		default:
			b, err := json.Marshal(v)
			if err != nil {
				fn["arguments"] = "{}"
			} else {
				fn["arguments"] = string(b)
			}
		}
		out["function"] = fn
		normalized = append(normalized, out)
	}
	if len(normalized) > 0 {
		message["tool_calls"] = normalized
	}
	return obj
}

// ToolResultCost counts only the tool results the harness is sending back in
// THIS follow-up request — i.e. those after the last assistant message. Old
// tool results earlier in the history were already charged when their tool
// calls were generated (ChargeExtra) and when their own requests were sent;
// counting the whole history again would inflate the cost of every request
// until it exceeds the whole rpm budget and everything is denied quota_full.
func ToolResultCost(payload types.Payload) int {
	messages := payload.Messages()
	lastAssistant := -1
	for i, raw := range messages {
		if message, ok := raw.(map[string]any); ok {
			if role, _ := message["role"].(string); role == "assistant" {
				lastAssistant = i
			}
		}
	}
	count := 0
	for _, raw := range messages[max(0, lastAssistant+1):] {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch content := message["content"].(type) {
		case []any:
			for _, part := range content {
				block, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if kind, _ := block["type"].(string); kind == "tool_result" || kind == "function_call_output" {
					count++
				}
			}
		case string:
			if role, _ := message["role"].(string); role == "tool" {
				count++
			}
		}
	}
	return count
}

func generatedID(prefix string) string { return prefix + newRequestID() }

func copyMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
