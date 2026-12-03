package transformers

import (
	"strings"
	"testing"

	"proxy-llms-go/internal/types"
)

func payloadMessages(msgs ...any) types.Payload {
	return types.Payload{"messages": msgs}
}

func TestOpenAIToClaudeRequest(t *testing.T) {
	in := types.Payload{
		"model": "nvidia/kimi-k2",
		"messages": []any{
			map[string]any{"role": "system", "content": "Be brief"},
			map[string]any{"role": "developer", "content": "Use tools"},
			map[string]any{"role": "user", "content": "Weather?"},
			map[string]any{
				"role": "assistant", "content": "Checking",
				"tool_calls": []any{map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{"name": "get_weather", "arguments": `{"city":"Madrid"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "Sunny"},
		},
		"tools":       []any{map[string]any{"type": "function"}},
		"tool_choice": "auto",
		"max_tokens":  float64(1024),
		"temperature": float64(0.3),
		"stream":      true,
		"stop":        []any{"END"},
	}
	out := OpenAIToClaude(in)

	if got := asString(out["system"]); got != "Be brief\n\nUse tools" {
		t.Fatalf("system = %q", got)
	}
	msgs := out.Messages()
	if len(msgs) != 3 {
		t.Fatalf("message count = %d, want 3", len(msgs))
	}
	assistant := asMap(msgs[1])
	if asString(assistant["role"]) != "assistant" {
		t.Fatalf("role = %v", assistant["role"])
	}
	blocks := asSlice(assistant["content"])
	if len(blocks) != 2 {
		t.Fatalf("assistant blocks = %d, want 2", len(blocks))
	}
	toolUse := asMap(blocks[1])
	if asString(toolUse["type"]) != "tool_use" || asString(toolUse["id"]) != "call_1" || asString(toolUse["name"]) != "get_weather" {
		t.Fatalf("tool_use = %v", toolUse)
	}
	if asString(asMap(toolUse["input"])["city"]) != "Madrid" {
		t.Fatalf("tool input = %v", toolUse["input"])
	}
	toolResult := asMap(asSlice(asMap(msgs[2])["content"])[0])
	if asString(toolResult["type"]) != "tool_result" || asString(toolResult["tool_use_id"]) != "call_1" {
		t.Fatalf("tool_result = %v", toolResult)
	}
	if out["tools"] == nil || asString(out["tool_choice"]) != "auto" {
		t.Fatal("tools/tool_choice were not preserved")
	}
	if v, _ := out.MaxTokens(); v != 1024 {
		t.Fatalf("max_tokens = %v", v)
	}
	if !out.Stream() {
		t.Fatal("stream was not preserved")
	}
	seq, _ := out["stop_sequences"].([]string)
	if len(seq) != 1 || seq[0] != "END" {
		t.Fatalf("stop_sequences = %v", seq)
	}
	// The input payload must not be mutated.
	if len(in.Messages()) != 5 {
		t.Fatal("input payload was mutated")
	}
}

func TestOpenAIToClaudeMultimodalAndInvalidArguments(t *testing.T) {
	out := OpenAIToClaude(payloadMessages(
		map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": "What is this?"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAA"}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/x.png"}},
			},
		},
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"id": "call_bad", "function": map[string]any{"name": "f", "arguments": "not json"},
			}},
		},
	))
	blocks := asSlice(asMap(out.Messages()[0])["content"])
	if len(blocks) != 3 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	image := asMap(asMap(blocks[1])["source"])
	if asString(image["type"]) != "base64" || asString(image["media_type"]) != "image/png" || asString(image["data"]) != "AAA" {
		t.Fatalf("base64 source = %v", image)
	}
	urlSource := asMap(asMap(blocks[2])["source"])
	if asString(urlSource["type"]) != "url" || asString(urlSource["url"]) != "https://example.com/x.png" {
		t.Fatalf("url source = %v", urlSource)
	}
	tool := asMap(asSlice(asMap(out.Messages()[1])["content"])[0])
	if got := asString(asMap(tool["input"])["raw"]); got != "not json" {
		t.Fatalf("invalid arguments fallback = %v", tool["input"])
	}
}

func TestOpenAIToClaudeResponse(t *testing.T) {
	out := OpenAIToClaude(types.Payload{
		"id": "chatcmpl-1", "model": "gpt-4",
		"created": float64(1700000000),
		"usage":   map[string]any{"total_tokens": float64(42)},
		"choices": []any{map[string]any{
			"message": map[string]any{
				"content": "Hello",
				"tool_calls": []any{map[string]any{
					"id": "call_7", "function": map[string]any{"name": "f", "arguments": `{"a":1}`},
				}},
			},
			"finish_reason": "tool_calls",
		}},
	})
	if asString(out["id"]) != "chatcmpl-1" || asString(out["type"]) != "message" || asString(out["role"]) != "assistant" {
		t.Fatalf("envelope = %v", out)
	}
	if got := asString(out["stop_reason"]); got != "tool_use" {
		t.Fatalf("stop_reason = %s", got)
	}
	if _, ok := out["created_at"].(string); !ok {
		t.Fatalf("created_at = %v", out["created_at"])
	}
	blocks := asSlice(out["content"])
	if len(blocks) != 2 || asString(asMap(blocks[0])["text"]) != "Hello" {
		t.Fatalf("content = %v", blocks)
	}
	if _, ok := asMap(asMap(blocks[1])["input"])["a"]; !ok {
		t.Fatalf("tool input = %v", blocks[1])
	}
}

func TestClaudeToOpenAI(t *testing.T) {
	out := ClaudeToOpenAI(types.Payload{
		"model": "nvidia/glm",
		"system": []any{
			map[string]any{"text": "First"}, map[string]any{"text": "Second"},
		},
		"max_tokens": float64(4096), "temperature": float64(0.7),
		"top_p": float64(0.9), "stream": true,
		"seed": float64(7), "top_k": float64(20),
		"thinking": map[string]any{"type": "enabled"},
		"metadata": map[string]any{"user_id": "x"},
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Look"},
				map[string]any{"type": "image", "source": map[string]any{
					"type": "base64", "media_type": "image/jpeg", "data": "AAA",
				}},
				map[string]any{"type": "tool_result", "tool_use_id": "tool_9", "content": "Result"},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "Calling"},
				map[string]any{"type": "tool_use", "id": "tool_9", "name": "f", "input": map[string]any{"a": float64(1)}},
			}},
		},
		"tools": []any{map[string]any{
			"name": "f", "description": "desc",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
		}},
		"tool_choice": map[string]any{"type": "any"},
	})
	msgs := asSlice(out["messages"])
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4", len(msgs))
	}
	if first := asMap(msgs[0]); asString(first["role"]) != "system" || asString(first["content"]) != "First\nSecond" {
		t.Fatalf("system message = %v", first)
	}
	toolMsg := asMap(msgs[1])
	if asString(toolMsg["role"]) != "tool" || asString(toolMsg["tool_call_id"]) != "tool_9" || asString(toolMsg["content"]) != "Result" {
		t.Fatalf("tool message = %v", toolMsg)
	}
	user := asMap(msgs[2])
	if parts := asSlice(user["content"]); len(parts) != 2 || asString(asMap(asMap(parts[1])["image_url"])["url"]) != "data:image/jpeg;base64,AAA" {
		t.Fatalf("user content = %v", user["content"])
	}
	assistant := asMap(msgs[3])
	if asString(assistant["content"]) != "Calling" {
		t.Fatalf("assistant content = %v", assistant["content"])
	}
	call := asMap(asSlice(assistant["tool_calls"])[0])
	if asString(asMap(call["function"])["arguments"]) != `{"a":1}` {
		t.Fatalf("tool arguments = %v", call)
	}
	if tool := asMap(asSlice(out["tools"])[0]); asString(tool["type"]) != "function" || asString(asMap(tool["function"])["name"]) != "f" {
		t.Fatalf("tools = %v", out["tools"])
	}
	if asString(out["tool_choice"]) != "required" {
		t.Fatalf("tool_choice = %v", out["tool_choice"])
	}
	if out["seed"] == nil || out["top_k"] == nil {
		t.Fatal("seed/top_k were not preserved")
	}
	if out["thinking"] != nil || out["metadata"] != nil {
		t.Fatal("Claude-only keys were not excluded")
	}
}

func TestParseClaudeCodeLog(t *testing.T) {
	out := ParseClaudeCodeLog(`Reviewing <|tool_calls_section_begin|>
<|tool_call_begin|> functions.Read:3 <|tool_call_argument_begin|> {"file_path":"a.ts"} <|tool_call_end|>`)
	blocks := asSlice(asMap(out.Messages()[0])["content"])
	if len(blocks) != 2 || asString(asMap(blocks[0])["text"]) != "Reviewing" {
		t.Fatalf("blocks = %v", blocks)
	}
	tool := asMap(blocks[1])
	if asString(tool["id"]) != "tool_call_3" || asString(tool["name"]) != "Read" {
		t.Fatalf("tool = %v", tool)
	}
}

func TestStreamConverterText(t *testing.T) {
	s := NewStreamConverter()
	all := []string{}
	all = append(all, s.ProcessLine(`data: {"id":"chatcmpl-1","model":"gpt-4","choices":[{"delta":{"content":"Hello"},"index":0,"finish_reason":null}]}`)...)
	all = append(all, s.ProcessLine(`data: {"choices":[{"delta":{"content":" world"},"index":0,"finish_reason":null}]}`)...)
	all = append(all, s.ProcessLine(`data: {"choices":[{"delta":{},"index":0,"finish_reason":"stop"}]}`)...)
	all = append(all, s.ProcessLine("data: [DONE]")...)

	names := eventNames(all)
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", names, want)
	}
	if !strings.Contains(all[0], `"id":"chatcmpl-1"`) || !strings.Contains(all[0], `"model":"gpt-4"`) {
		t.Fatalf("message_start = %s", all[0])
	}
	if !strings.Contains(all[2], `"text":"Hello"`) || !strings.Contains(all[3], `"text":" world"`) {
		t.Fatalf("deltas = %s %s", all[2], all[3])
	}
	if !strings.Contains(all[5], `"stop_reason":"end_turn"`) {
		t.Fatalf("message_delta = %s", all[5])
	}
	if got := s.Finish(); got != nil {
		t.Fatalf("Finish after DONE = %v", got)
	}
	if got := s.ProcessLine(`data: {"choices":[{"delta":{"content":"late"}}]}`); got != nil {
		t.Fatalf("events after finish = %v", got)
	}
}

func TestStreamConverterToolCalls(t *testing.T) {
	s := NewStreamConverter()
	all := s.ProcessLine(`data: {"id":"c","model":"m","choices":[{"delta":{"tool_calls":[{"index":2,"id":"call_x","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`)
	all = append(all, s.ProcessLine(`data: {"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}`)...)
	all = append(all, s.ProcessLine(`data: {"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"\"Madrid\"}"}}]},"finish_reason":"tool_calls"}]}`)...)

	names := eventNames(all)
	want := "message_start,content_block_start,content_block_delta,content_block_delta,content_block_stop,message_delta,message_stop"
	if strings.Join(names, ",") != want {
		t.Fatalf("events = %v, want %s", names, want)
	}
	if !strings.Contains(all[1], `"type":"tool_use"`) || !strings.Contains(all[1], `"id":"call_x"`) || !strings.Contains(all[1], `"name":"get_weather"`) {
		t.Fatalf("content_block_start = %s", all[1])
	}
	if !strings.Contains(all[2], `"partial_json":"{\"city\":`) {
		t.Fatalf("input_json_delta = %s", all[2])
	}
	if !strings.Contains(all[5], `"stop_reason":"tool_use"`) {
		t.Fatalf("message_delta = %s", all[5])
	}
}

func TestStreamConverterDoneAndFinish(t *testing.T) {
	s := NewStreamConverter()
	events := s.ProcessLine("data: [DONE]\n\n")
	names := eventNames(events)
	if strings.Join(names, ",") != "message_start,message_delta,message_stop" {
		t.Fatalf("[DONE] events = %v", names)
	}
	if !strings.Contains(events[1], `"stop_reason":"end_turn"`) {
		t.Fatalf("message_delta = %s", events[1])
	}

	other := NewStreamConverter()
	events = other.ProcessLine(`data: {"id":"x","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`)
	events = append(events, other.Finish()...)
	names = eventNames(events)
	if strings.Join(names, ",") != "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop" {
		t.Fatalf("finish events = %v", names)
	}
	if !strings.Contains(events[len(events)-2], `"stop_reason":"tool_use"`) {
		t.Fatalf("final message_delta = %s", events[len(events)-2])
	}
}

func TestStreamConverterUsageErrorPing(t *testing.T) {
	s := NewStreamConverter()
	events := s.ProcessLine(": ping\n\n")
	if len(events) != 1 || !strings.HasPrefix(events[0], "event: ping\n") {
		t.Fatalf("ping = %v", events)
	}
	events = s.ProcessLine(`data: {"usage":{"completion_tokens":5}}`)
	if len(events) != 1 || !strings.Contains(events[0], `"completion_tokens":5`) {
		t.Fatalf("usage delta = %v", events)
	}
	events = s.ProcessLine(`data: {"error":{"message":"boom"}}`)
	if len(events) != 1 || !strings.Contains(events[0], "event: error\n") || !strings.Contains(events[0], "boom") {
		t.Fatalf("error event = %v", events)
	}
	if s.Finish() != nil {
		t.Fatal("Finish after error must be empty")
	}
}

func eventNames(events []string) []string {
	out := make([]string, 0, len(events))
	for _, event := range events {
		line := strings.SplitN(event, "\n", 2)[0]
		out = append(out, strings.TrimPrefix(line, "event: "))
	}
	return out
}
