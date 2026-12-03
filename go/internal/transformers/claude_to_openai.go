package transformers

import (
	"regexp"
	"strings"

	"proxy-llms-go/internal/types"
)

// ClaudeToOpenAI converts an Anthropic-compatible request body into an
// OpenAI-compatible request body. It is the Go counterpart of
// transformClaudeToOpenAI: system blocks are flattened into a system message,
// content blocks become OpenAI parts/tool_calls/tool messages and tools are
// rewritten to the OpenAI function schema. Unknown fields (seed, top_k,
// response_format, stream_options, ...) pass through unchanged, except for the
// Claude-only keys thinking, context_management, output_config and metadata.
func ClaudeToOpenAI(payload types.Payload) types.Payload {
	result := types.Payload{}
	if payload == nil {
		return result
	}
	if model, ok := payload["model"]; ok {
		result["model"] = model
	}

	if v, ok := payload["max_tokens"]; ok {
		if _, numeric := asFloat(v); numeric {
			result["max_tokens"] = v
		}
	}
	if v, ok := payload["temperature"]; ok {
		if _, numeric := asFloat(v); numeric {
			result["temperature"] = v
		}
	}
	if v, ok := payload["top_p"]; ok {
		if _, numeric := asFloat(v); numeric {
			result["top_p"] = v
		}
	}
	if v, ok := payload["stream"]; ok {
		if b, isBool := v.(bool); isBool {
			result["stream"] = b
		}
	}

	messages := make([]any, 0)
	if sys, exists := payload["system"]; exists {
		if text := extractSystemContent(sys); text != "" {
			messages = append(messages, map[string]any{"role": "system", "content": text})
		}
	}
	for _, raw := range payload.Messages() {
		for _, msg := range convertClaudeMessage(raw) {
			messages = append(messages, msg)
		}
	}
	result["messages"] = messages

	// Omit `tools` entirely when empty, matching the TypeScript transformer.
	if tools := asSlice(payload["tools"]); len(tools) > 0 {
		converted := make([]any, 0, len(tools))
		for _, tool := range tools {
			converted = append(converted, convertClaudeTool(tool))
		}
		result["tools"] = converted
	}
	if choice, exists := payload["tool_choice"]; exists {
		result["tool_choice"] = convertClaudeToolChoice(choice)
	}

	known := map[string]bool{
		"model": true, "messages": true, "max_tokens": true, "temperature": true,
		"top_p": true, "stream": true, "system": true, "tools": true,
		"tool_choice": true, "provider": true, "content": true,
	}
	excluded := map[string]bool{
		"thinking": true, "context_management": true, "output_config": true,
		"metadata": true,
	}
	for key, value := range payload {
		if !known[key] && !excluded[key] && value != nil {
			result[key] = value
		}
	}
	return result
}

// extractSystemContent flattens a Claude system string or text blocks.
func extractSystemContent(system any) string {
	if s, ok := system.(string); ok {
		return s
	}
	blocks := asSlice(system)
	if blocks == nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, raw := range blocks {
		if s, ok := raw.(string); ok {
			parts = append(parts, s)
			continue
		}
		if block := asMap(raw); block != nil {
			parts = append(parts, asString(block["text"]))
		}
	}
	return strings.Join(parts, "\n")
}

// convertClaudeMessage converts one Claude message into zero or more OpenAI
// messages (tool_result blocks become standalone role=tool messages).
func convertClaudeMessage(raw any) []any {
	msg := asMap(raw)
	if msg == nil {
		return nil
	}
	role := "assistant"
	if msg["role"] == "user" || msg["role"] == "tool" {
		role = "user"
	}

	if text, ok := msg["content"].(string); ok {
		return []any{map[string]any{"role": role, "content": text}}
	}

	blocks := asSlice(msg["content"])
	if blocks == nil {
		return nil
	}

	parts := make([]any, 0)
	toolCalls := make([]any, 0)
	toolResults := make([]any, 0)

	for _, rawBlock := range blocks {
		block := asMap(rawBlock)
		if block == nil {
			continue
		}
		switch asString(block["type"]) {
		case "text":
			if text := asString(block["text"]); text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": text})
			}
		case "image":
			if source := asMap(block["source"]); source != nil {
				if asString(source["type"]) == "base64" {
					media := asString(source["media_type"])
					data := asString(source["data"])
					if media != "" && data != "" {
						parts = append(parts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": "data:" + media + ";base64," + data},
						})
					}
				} else if asString(source["type"]) == "url" && asString(source["url"]) != "" {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": asString(source["url"])},
					})
				}
			}
		case "tool_use":
			id := asString(block["id"])
			name := asString(block["name"])
			if id != "" && name != "" {
				input := block["input"]
				if input == nil {
					input = map[string]any{}
				}
				toolCalls = append(toolCalls, map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{
						"name": name, "arguments": jsonCompact(input),
					},
				})
			}
		case "tool_result":
			id := asString(block["tool_use_id"])
			if id == "" {
				continue
			}
			toolResults = append(toolResults, map[string]any{
				"role": "tool", "tool_call_id": id, "content": toolResultContent(block["content"]),
			})
		}
	}

	if len(toolResults) > 0 {
		out := append([]any{}, toolResults...)
		if content, ok, _ := plainText(parts); ok {
			out = append(out, map[string]any{"role": "user", "content": content})
		}
		return out
	}

	if len(toolCalls) > 0 {
		content, _, _ := plainText(parts)
		if content == nil {
			content = ""
		}
		return []any{map[string]any{
			"role": "assistant", "content": content, "tool_calls": toolCalls,
		}}
	}

	if len(parts) > 0 {
		if content, ok, _ := plainText(parts); ok {
			return []any{map[string]any{"role": role, "content": content}}
		}
		return []any{map[string]any{"role": role, "content": parts}}
	}
	return []any{map[string]any{"role": role, "content": ""}}
}

// plainText returns (text, true, true) when the parts are exactly one text
// part, (parts, true, false) for a mixed array, and (nil, false, false) when
// there are no parts.
func plainText(parts []any) (any, bool, bool) {
	if len(parts) == 0 {
		return nil, false, false
	}
	if len(parts) == 1 {
		if part := asMap(parts[0]); part != nil && asString(part["type"]) == "text" {
			return asString(part["text"]), true, true
		}
	}
	return parts, true, false
}

func toolResultContent(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if blocks := asSlice(v); blocks != nil {
		lines := make([]string, 0, len(blocks))
		for _, raw := range blocks {
			if block := asMap(raw); block != nil && asString(block["type"]) == "text" {
				lines = append(lines, asString(block["text"]))
			}
		}
		return strings.Join(lines, "\n")
	}
	if v != nil {
		return jsonCompact(v)
	}
	return ""
}

// convertClaudeTool rewrites a Claude tool definition as an OpenAI function.
func convertClaudeTool(raw any) map[string]any {
	tool := asMap(raw)
	if tool == nil {
		return map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "", "description": "",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}
	}
	name := asString(tool["name"])
	description := asString(tool["description"])
	schema := tool["input_schema"]
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": name, "description": description, "parameters": schema,
		},
	}
}

// convertClaudeToolChoice maps Claude's tool_choice to OpenAI's shape.
func convertClaudeToolChoice(choice any) any {
	if choice == nil || choice == "" {
		return "auto"
	}
	if s, ok := choice.(string); ok {
		return s
	}
	c := asMap(choice)
	if c == nil {
		return "auto"
	}
	switch asString(c["type"]) {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "tool":
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": asString(c["name"])},
		}
	default:
		return "auto"
	}
}

var claudeCodeToolCallRE = regexp.MustCompile(`<\|tool_call_begin\|>\s*functions\.(\w+):(\d+)\s*<\|tool_call_argument_begin\|>([\s\S]*?)<\|tool_call_end\|>`)

// ParseClaudeCodeLog parses a Claude Code execution log with internal tool
// delimiters into a small OpenAI-compatible payload (assistant messages with
// text and tool_use blocks), as in the TypeScript helper of the same name.
func ParseClaudeCodeLog(raw string) types.Payload {
	messages := make([]any, 0)
	content := make([]any, 0)

	textBeforeTools := strings.TrimSpace(strings.Split(raw, "<|tool_calls_section_begin|>")[0])
	if textBeforeTools != "" {
		content = append(content, map[string]any{"type": "text", "text": textBeforeTools})
	}
	for _, match := range claudeCodeToolCallRE.FindAllStringSubmatch(raw, -1) {
		name, index, args := match[1], match[2], strings.TrimSpace(match[3])
		input, ok := parseJSONObject(args)
		if !ok {
			input = map[string]any{"_raw": args}
		}
		content = append(content, map[string]any{
			"type": "tool_use", "id": "tool_call_" + index,
			"name": name, "input": input,
		})
	}
	if len(content) > 0 {
		var messageContent any = content
		if len(content) == 1 && asString(asMap(content[0])["type"]) == "text" {
			messageContent = asString(asMap(content[0])["text"])
		}
		messages = append(messages, map[string]any{"role": "assistant", "content": messageContent})
	}
	return types.Payload{"messages": messages}
}
