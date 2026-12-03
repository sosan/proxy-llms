package transformers

import (
	"strings"

	"proxy-llms-go/internal/types"
)

// OpenAIToClaude converts an OpenAI-compatible payload into Anthropic format.
//
// Request bodies (those carrying "messages") are converted into an Anthropic
// request: system/developer messages are joined into a single "system" string,
// tool calls become tool_use blocks and OpenAI tool messages become user
// messages holding tool_result blocks. All unknown fields (tools, tool_choice,
// temperature, stop, response_format, ...) are preserved.
//
// Response bodies (those carrying "choices" but no "messages") are converted
// into an Anthropic message response, mirroring transformOpenAIToClaude from
// the TypeScript implementation.
func OpenAIToClaude(payload types.Payload) types.Payload {
	if payload == nil {
		return types.Payload{}
	}
	if _, hasMessages := payload["messages"]; !hasMessages {
		if _, hasChoices := payload["choices"]; hasChoices {
			return openAIResponseToClaude(payload)
		}
		if _, hasDelta := payload["delta"]; hasDelta {
			return openAIStreamChunkToClaude(payload)
		}
	}

	result := clonePayload(payload)

	msgs := result.Messages()
	if msgs == nil {
		return result
	}

	var systemParts []string
	converted := make([]any, 0, len(msgs))

	for _, raw := range msgs {
		msg := asMap(raw)
		if msg == nil {
			continue
		}
		role := asString(msg["role"])

		if role == "system" || role == "developer" {
			if text := messageText(msg["content"]); text != "" {
				systemParts = append(systemParts, text)
			}
			continue
		}

		if role == "tool" || role == "function" {
			converted = append(converted, openAIToolMessageToClaude(msg))
			continue
		}

		if role == "" {
			role = "user"
		}

		out := map[string]any{"role": role}
		content := msg["content"]
		toolCalls := asSlice(msg["tool_calls"])

		blocks := openAIContentToBlocks(content)
		if role == "assistant" {
			for _, rawCall := range toolCalls {
				call := asMap(rawCall)
				if call == nil {
					continue
				}
				fn := asMap(call["function"])
				id := asString(call["id"])
				if id == "" {
					id = toolID()
				}
				name := "unknown"
				if fn != nil && asString(fn["name"]) != "" {
					name = asString(fn["name"])
				}
				args := map[string]any{}
				if fn != nil && fn["arguments"] != nil {
					args = openAIArguments(fn["arguments"])
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  name,
					"input": args,
				})
			}
		}

		switch {
		case len(blocks) == 0:
			// Preserve an empty string content (and nil content) as-is.
			if s, ok := content.(string); ok {
				out["content"] = s
			} else {
				out["content"] = ""
			}
		case len(blocks) == 1 && blocks[0].(map[string]any)["type"] == "text" && toolCalls == nil:
			// Plain text messages stay strings; Anthropic accepts both shapes.
			out["content"] = blocks[0].(map[string]any)["text"]
		default:
			out["content"] = blocks
		}
		converted = append(converted, out)
	}

	result["messages"] = converted
	if len(systemParts) > 0 {
		result["system"] = strings.Join(systemParts, "\n\n")
	}

	// Anthropic uses stop_sequences; keep `stop` too for passthrough parity.
	if seq := stopSequences(payload["stop"]); len(seq) > 0 {
		result["stop_sequences"] = seq
	}
	if _, ok := result["max_tokens"]; !ok {
		if v, ok := payload["max_completion_tokens"]; ok {
			result["max_tokens"] = v
		}
	}
	// Anthropic does not understand OpenAI's strict function schema flag.
	delete(result, "stream_options")

	return result
}

// openAIContentToBlocks converts an OpenAI message content value into
// Anthropic content blocks. Data URLs become base64 image sources, plain URLs
// become URL sources.
func openAIContentToBlocks(content any) []any {
	if s, ok := content.(string); ok {
		if s == "" {
			return nil
		}
		return []any{map[string]any{"type": "text", "text": s}}
	}
	parts := asSlice(content)
	if parts == nil {
		return nil
	}
	out := make([]any, 0, len(parts))
	for _, raw := range parts {
		part := asMap(raw)
		if part == nil {
			continue
		}
		switch asString(part["type"]) {
		case "text", "input_text":
			if text := asString(part["text"]); text != "" {
				out = append(out, map[string]any{"type": "text", "text": text})
			}
		case "image_url", "input_image":
			image := asMap(part["image_url"])
			url := ""
			if image != nil {
				url = asString(image["url"])
			} else if u := asString(part["url"]); u != "" {
				url = u
			}
			if url == "" {
				continue
			}
			source := map[string]any{"type": "url", "url": url}
			if strings.HasPrefix(url, "data:") {
				if media, data, ok := splitDataURL(url); ok {
					source = map[string]any{
						"type":       "base64",
						"media_type": media,
						"data":       data,
					}
				}
			}
			out = append(out, map[string]any{"type": "image", "source": source})
		case "image":
			// Already Anthropic-shaped (rare in OpenAI requests).
			out = append(out, cloneMap(part))
		}
	}
	return out
}

// splitDataURL splits "data:<media>;base64,<payload>" into its components.
func splitDataURL(url string) (media string, data string, ok bool) {
	if !strings.HasPrefix(url, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(url, "data:")
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", false
	}
	header := rest[:comma]
	if !strings.HasSuffix(header, ";base64") {
		return "", "", false
	}
	return strings.TrimSuffix(header, ";base64"), rest[comma+1:], true
}

// openAIToolMessageToClaude converts {role:"tool", tool_call_id, content} into
// a Claude user message with a tool_result block.
func openAIToolMessageToClaude(msg map[string]any) map[string]any {
	id := asString(msg["tool_call_id"])
	if id == "" {
		id = toolID()
	}
	content := msg["content"]
	if content == nil {
		content = ""
	}
	block := map[string]any{
		"type":        "tool_result",
		"tool_use_id": id,
		"content":     content,
	}
	if asBool(msg["is_error"]) {
		block["is_error"] = true
	}
	return map[string]any{
		"role":    "user",
		"content": []any{block},
	}
}

// messageText flattens a string or block-array into plain text.
func messageText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	parts := asSlice(v)
	if parts == nil {
		return ""
	}
	var out []string
	for _, raw := range parts {
		if part := asMap(raw); part != nil {
			if text := asString(part["text"]); text != "" {
				out = append(out, text)
			}
		}
	}
	return strings.Join(out, "\n")
}

// openAIResponseToClaude is the direct port of transformOpenAIToClaude.
func openAIResponseToClaude(payload types.Payload) types.Payload {
	id := asString(payload["id"])
	if id == "" {
		id = messageID()
	}
	model := asString(payload["model"])
	if model == "" {
		model = "unknown"
	}
	usage := payload["usage"]
	if usage == nil {
		usage = map[string]any{}
	}

	choices := asSlice(payload["choices"])
	base := types.Payload{
		"id":          id,
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"content":     []any{},
		"stop_reason": "end_turn",
		"usage":       usage,
	}
	if _, hasCreated := payload["created"]; hasCreated {
		if ts, ok := createdAt(payload["created"]); ok {
			base["created_at"] = ts
		}
	}
	if len(choices) == 0 {
		return base
	}

	choice := asMap(choices[0])
	if choice == nil {
		return base
	}
	message := asMap(choice["message"])
	if message == nil {
		message = map[string]any{}
	}
	content := make([]any, 0)
	if text := asString(message["content"]); text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, rawCall := range asSlice(message["tool_calls"]) {
		call := asMap(rawCall)
		if call == nil {
			continue
		}
		fn := asMap(call["function"])
		id := asString(call["id"])
		if id == "" {
			id = toolID()
		}
		name := "unknown"
		if fn != nil && asString(fn["name"]) != "" {
			name = asString(fn["name"])
		}
		args := map[string]any{}
		if fn != nil && fn["arguments"] != nil {
			args = openAIArguments(fn["arguments"])
		}
		content = append(content, map[string]any{
			"type": "tool_use", "id": id, "name": name, "input": args,
		})
	}
	base["content"] = content
	base["stop_reason"] = mapFinishReason(asString(choice["finish_reason"]))
	return base
}

// mapFinishReason mirrors the TS mapping used for non-streaming responses.
func mapFinishReason(reason string) string {
	switch reason {
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "stop":
		return "end_turn"
	default:
		return "end_turn"
	}
}

// openAIStreamChunkToClaude is the direct port of
// transformOpenAIStreamChunkToClaude (OpenAI chunks without choices).
func openAIStreamChunkToClaude(payload types.Payload) types.Payload {
	delta := asMap(payload["delta"])
	if delta == nil {
		delta = map[string]any{}
	}
	id := asString(payload["id"])
	if id == "" {
		id = messageID()
	}
	content := make([]any, 0)
	if text := asString(delta["content"]); text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, rawCall := range asSlice(delta["tool_calls"]) {
		call := asMap(rawCall)
		if call == nil {
			continue
		}
		fn := asMap(call["function"])
		callID := asString(call["id"])
		if callID == "" {
			callID = toolID()
		}
		name := "unknown"
		if fn != nil && asString(fn["name"]) != "" {
			name = asString(fn["name"])
		}
		content = append(content, map[string]any{
			"type": "tool_use", "id": callID, "name": name, "input": map[string]any{},
		})
	}
	model := asString(payload["model"])
	if model == "" {
		model = "unknown"
	}
	return types.Payload{
		"id": id, "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": payload["finish_reason"],
	}
}
