package rtk

import "proxy-llms-go/internal/types"

const cavemanSep = "\n\n"

// InjectCaveman appends the caveman instruction for `level` to the system
// message of a request body, dispatching on the provider format:
//
//   - "claude"/"anthropic": body.system (string or block array; inserted before
//     the last cache_control block)
//   - "gemini"/"google"/"gemini-cli"/"vertex"/"antigravity":
//     system_instruction/systemInstruction parts, including body.request
//   - anything else (OpenAI and OpenAI-shaped formats): messages[]/input[]
//     system/developer message, or the Responses `instructions` string.
//
// The payload is mutated in place. Unknown levels are a no-op.
func InjectCaveman(payload types.Payload, format string, level string) {
	prompt := CavemanPrompts[level]
	if payload == nil || prompt == "" {
		return
	}
	switch format {
	case "claude", "anthropic":
		injectClaudeSystem(payload, prompt)
	case "gemini", "google", "gemini-cli", "vertex", "antigravity":
		injectGeminiSystem(payload, prompt)
	default:
		injectMessagesSystem(payload, prompt)
	}
}

// injectMessagesSystem handles OpenAI chat and Responses bodies.
func injectMessagesSystem(payload types.Payload, prompt string) {
	if instructions, ok := payload["instructions"].(string); ok {
		if instructions != "" {
			payload["instructions"] = instructions + cavemanSep + prompt
		} else {
			payload["instructions"] = prompt
		}
		return
	}

	key := "messages"
	arr := asSlice(payload[key])
	if arr == nil {
		key = "input"
		arr = asSlice(payload[key])
	}
	if arr == nil {
		return
	}
	idx := -1
	for i, raw := range arr {
		msg := asMap(raw)
		if msg != nil && (msg["role"] == "system" || msg["role"] == "developer") {
			idx = i
			break
		}
	}
	if idx >= 0 {
		appendToOpenAIMessage(asMap(arr[idx]), prompt)
		return
	}
	payload[key] = append([]any{map[string]any{"role": "system", "content": prompt}}, arr...)
}

func appendToOpenAIMessage(msg map[string]any, prompt string) {
	if msg == nil {
		return
	}
	switch content := msg["content"].(type) {
	case string:
		msg["content"] = content + cavemanSep + prompt
	case []any:
		msg["content"] = append(content, map[string]any{"type": "input_text", "text": prompt})
	default:
		msg["content"] = prompt
	}
}

// injectClaudeSystem appends to body.system as a string or block array.
func injectClaudeSystem(payload types.Payload, prompt string) {
	if system, ok := payload["system"].(string); ok && system != "" {
		payload["system"] = system + cavemanSep + prompt
		return
	}
	blocks := asSlice(payload["system"])
	if blocks != nil {
		lastCache := -1
		for i := len(blocks) - 1; i >= 0; i-- {
			if block := asMap(blocks[i]); block != nil && block["cache_control"] != nil {
				lastCache = i
				break
			}
		}
		part := map[string]any{"type": "text", "text": prompt}
		if lastCache >= 0 {
			out := make([]any, 0, len(blocks)+1)
			out = append(out, blocks[:lastCache]...)
			out = append(out, part)
			out = append(out, blocks[lastCache:]...)
			payload["system"] = out
		} else {
			payload["system"] = append(append([]any{}, blocks...), part)
		}
		return
	}
	payload["system"] = prompt
}

// injectGeminiSystem appends a text part to Gemini-style system instructions.
func injectGeminiSystem(payload types.Payload, prompt string) {
	target := payload
	if request := asMap(payload["request"]); request != nil {
		target = request
	}
	key := "systemInstruction"
	if _, exists := target["system_instruction"]; exists {
		key = "system_instruction"
	}
	sys := asMap(target[key])
	if sys != nil {
		if parts := asSlice(sys["parts"]); parts != nil {
			sys["parts"] = append(parts, map[string]any{"text": prompt})
			return
		}
	}
	target[key] = map[string]any{
		"parts": []any{map[string]any{"text": prompt}},
	}
}
