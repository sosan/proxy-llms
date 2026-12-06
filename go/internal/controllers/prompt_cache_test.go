package controllers

import (
	"testing"

	"proxy-llms-go/internal/compress"
	"proxy-llms-go/internal/types"
)

func TestApplyPromptCachingSystemString(t *testing.T) {
	p := types.Payload{
		"system":   "You are terse.",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	applyPromptCaching(p, "anthropic")
	blocks, ok := p["system"].([]any)
	if !ok || len(blocks) != 1 {
		t.Fatalf("system = %#v, want one block", p["system"])
	}
	b := blocks[0].(map[string]any)
	if b["text"] != "You are terse." {
		t.Fatalf("text = %v", b["text"])
	}
	cc, ok := b["cache_control"].(map[string]any)
	if !ok || cc["type"] != "ephemeral" {
		t.Fatalf("cache_control = %#v", b["cache_control"])
	}
}

func TestApplyPromptCachingRespectsExistingBreakpoint(t *testing.T) {
	p := types.Payload{
		"system": []any{
			map[string]any{"type": "text", "text": "a"},
			map[string]any{"type": "text", "text": "b", "cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}},
		},
	}
	applyPromptCaching(p, "anthropic")
	last := p["system"].([]any)[1].(map[string]any)
	if last["cache_control"].(map[string]any)["ttl"] != "1h" {
		t.Fatalf("existing cache_control must be preserved, got %#v", last["cache_control"])
	}
	// First block must NOT get a breakpoint (only the last one).
	first := p["system"].([]any)[0].(map[string]any)
	if _, has := first["cache_control"]; has {
		t.Fatal("only the last system block gets the breakpoint")
	}
}

func TestApplyPromptCachingTools(t *testing.T) {
	p := types.Payload{
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "a"}},
			map[string]any{"type": "function", "function": map[string]any{"name": "b"}},
		},
	}
	applyPromptCaching(p, "anthropic")
	tools := p["tools"].([]any)
	if _, has := tools[0].(map[string]any)["cache_control"]; has {
		t.Fatal("only the last tool gets the breakpoint")
	}
	last := tools[1].(map[string]any)
	if cc := last["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("last tool cache_control = %#v", last["cache_control"])
	}
}

func TestApplyPromptCachingSkipsOpenAIFormat(t *testing.T) {
	p := types.Payload{
		"system": "You are terse.",
		"tools":  []any{map[string]any{"type": "function"}},
	}
	applyPromptCaching(p, "openai")
	if p["system"] != "You are terse." {
		t.Fatalf("openai format must be untouched, system=%#v", p["system"])
	}
	if _, has := p["tools"].([]any)[0].(map[string]any)["cache_control"]; has {
		t.Fatal("openai format must not get cache_control on tools")
	}
}

func TestApplyPayloadMiddlewaresPromptCachingFlag(t *testing.T) {
	mk := func() types.Payload {
		return types.Payload{
			"model":    "claude/sonnet",
			"system":   "sys",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
	}
	on := types.Config{PromptCachingEnabled: true}
	out := applyPayloadMiddlewares(mk(), on, "anthropic", compress.NewCcrStore())
	if _, ok := out["system"].([]any); !ok {
		t.Fatalf("enabled: system should become a block, got %#v", out["system"])
	}
	off := types.Config{PromptCachingEnabled: false}
	out = applyPayloadMiddlewares(mk(), off, "anthropic", compress.NewCcrStore())
	if out["system"] != "sys" {
		t.Fatalf("disabled: system must stay a string, got %#v", out["system"])
	}
}
