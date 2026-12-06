package controllers

import (
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
)

// ephemeralBreakpoint is the Anthropic cache_control marker that makes the
// provider cache the prompt prefix up to that block.
var ephemeralBreakpoint = map[string]any{"type": "ephemeral"}

// applyPromptCaching injects a provider-side prompt-caching breakpoint on the
// last system block and the last tool definition, but only when the client
// did not set cache_control itself. It applies to the Anthropic wire format
// only: OpenAI-compatible providers have no cache_control field (OpenAI uses
// prompt_cache_key, a different mechanism), so openai-format payloads are
// left untouched.
func applyPromptCaching(payload types.Payload, format string) {
	if format != "anthropic" {
		return
	}
	switch sys := payload["system"].(type) {
	case string:
		if sys != "" {
			payload["system"] = []any{map[string]any{
				"type":          "text",
				"text":          sys,
				"cache_control": ephemeralBreakpoint,
			}}
			logger.Debug("[prompt-cache] cache_control on system (string -> block)")
		}
	case []any:
		if n := len(sys); n > 0 {
			if last, ok := sys[n-1].(map[string]any); ok {
				if _, has := last["cache_control"]; !has {
					last["cache_control"] = ephemeralBreakpoint
					logger.Debug("[prompt-cache] cache_control on last system block")
				}
			}
		}
	}
	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		if last, ok := tools[len(tools)-1].(map[string]any); ok {
			if _, has := last["cache_control"]; !has {
				last["cache_control"] = ephemeralBreakpoint
				logger.Debug("[prompt-cache] cache_control on last tool definition")
			}
		}
	}
}
