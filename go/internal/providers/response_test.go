package providers

import (
	"encoding/json"
	"testing"
)

func TestClassifyAndNormalizeToolCallResponse(t *testing.T) {
	raw := `{"id":"c1","model":"kimi-k3","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Madrid\"}"}},{"index":1,"type":"function","function":{"name":"search","arguments":{"q":"go"}}}]}}]}`
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	parts := ClassifyOpenAIResponse(value)
	if parts.Kind != ResponseToolCall || len(parts.ToolCalls) != 2 {
		t.Fatalf("kind=%v calls=%d", parts.Kind, len(parts.ToolCalls))
	}
	if err := ValidateOpenAIResponse(value); err != nil {
		t.Fatalf("tool-only response rejected: %v", err)
	}
	NormalizeOpenAIResponse(value)

	obj := value.(map[string]any)
	msg := obj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if content, _ := msg["content"].(string); content != "" {
		t.Fatalf("content should normalize to empty string, got %q", content)
	}
	calls := msg["tool_calls"].([]any)
	if id, _ := calls[0].(map[string]any)["id"].(string); id != "call_1" {
		t.Fatalf("id changed: %q", id)
	}
	if args, _ := calls[1].(map[string]any)["function"].(map[string]any)["arguments"].(string); args != `{"q":"go"}` {
		t.Fatalf("object arguments not marshalled: %q", args)
	}
	missing := `{"choices":[{"message":{"content":null,"tool_calls":[{"type":"function","function":{}}]}}]}`
	var v2 any
	_ = json.Unmarshal([]byte(missing), &v2)
	NormalizeOpenAIResponse(v2)
	call := v2.(map[string]any)["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if id, _ := call["id"].(string); id == "" {
		t.Fatal("missing id was not generated")
	}
	fn := call["function"].(map[string]any)
	if fn["name"] != "unknown" || fn["arguments"] != "{}" {
		t.Fatalf("bad defaults: %v", fn)
	}
}

func TestValidateRejectsOnlyEmptyResponses(t *testing.T) {
	cases := []struct {
		body    string
		wantErr bool
	}{
		{`{"choices":[{"message":{"content":"hola"}}]}`, false},
		{`{"choices":[{"message":{"content":null,"tool_calls":[{"function":{"name":"x","arguments":"{}"}}]}}]}`, false},
		{`{"choices":[{"message":{"content":"thinking","tool_calls":[{"function":{"name":"x","arguments":"{}"}}]}}]}`, false},
		{`{"choices":[{"message":{"content":"","tool_calls":[]}}]}`, true},
		{`{"choices":[{"message":{"content":null}}]}`, true},
		{`{"choices":[]}`, true},
	}
	for _, tc := range cases {
		var value any
		_ = json.Unmarshal([]byte(tc.body), &value)
		err := ValidateOpenAIResponse(value)
		if (err != nil) != tc.wantErr {
			t.Errorf("body=%s err=%v wantErr=%v", tc.body, err, tc.wantErr)
		}
	}
}

func TestMixedResponseKeepsTextAndTools(t *testing.T) {
	raw := `{"choices":[{"finish_reason":"tool_calls","message":{"content":"using tools","tool_calls":[{"function":{"name":"x","arguments":"{}"}}]}}]}`
	var value any
	_ = json.Unmarshal([]byte(raw), &value)
	if got := ClassifyOpenAIResponse(value).Kind; got != ResponseMixed {
		t.Fatalf("kind=%v want Mixed", got)
	}
}
