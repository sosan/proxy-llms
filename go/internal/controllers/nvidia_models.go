package controllers

import (
	"fmt"
	"strings"

	"proxy-llms-go/internal/types"
)

func cloneProviderConfig(src types.ProviderConfig) types.ProviderConfig {
	dst := src
	dst.Models = make(map[string]string, len(src.Models))
	for k, v := range src.Models {
		dst.Models[k] = v
	}
	dst.ModelOrder = append([]string(nil), src.ModelOrder...)
	return dst
}

// nvidiaReasoningEfforts are the only reasoning_effort values NVIDIA NIM
// accepts on non-DeepSeek models. Harnesses like oh-my-pi send harness-level
// levels (xhigh, minimal, max, none) that NIM rejects with a bare 400
// "Invalid request", so they are normalized here instead of passed through.
var nvidiaReasoningEfforts = map[string]bool{"low": true, "medium": true, "high": true}

// normalizeNvidiaReasoningEffort maps or drops a client-sent reasoning_effort
// for non-DeepSeek NVIDIA models so NIM never sees an unsupported value.
func normalizeNvidiaReasoningEffort(out types.Payload, model string) {
	if strings.Contains(strings.ToLower(model), "deepseek") {
		return // handled by applyDeepSeekThinking
	}
	v, ok := out["reasoning_effort"]
	if !ok {
		return
	}
	s, isStr := v.(string)
	if !isStr {
		delete(out, "reasoning_effort")
		return
	}
	switch strings.ToLower(s) {
	case "low", "medium", "high":
		out["reasoning_effort"] = strings.ToLower(s)
	case "xhigh", "max":
		out["reasoning_effort"] = "high"
	case "minimal":
		out["reasoning_effort"] = "low"
	default: // "none" and anything unknown: NIM 400s on "none" for these models
		delete(out, "reasoning_effort")
	}
}

func applyDeepSeekThinking(out, in types.Payload, model string) error {
	if !strings.Contains(strings.ToLower(model), "deepseek") {
		return nil
	}
	var mode string
	if v, ok := in["reasoning_effort"].(string); ok {
		mode = strings.ToLower(v)
	} else if _, exists := in["reasoning_effort"]; exists {
		return fmt.Errorf("NVIDIA DeepSeek reasoning_effort must be one of: none, high, max")
	}
	if value, ok := in["thinking"]; ok {
		delete(out, "thinking")
		switch v := value.(type) {
		case bool:
			if v {
				mode = "high"
			} else {
				mode = "none"
			}
		case map[string]any:
			if v["type"] == "enabled" {
				mode = "high"
			} else if v["type"] == "disabled" {
				mode = "none"
			} else {
				return fmt.Errorf("NVIDIA DeepSeek thinking.type must be enabled or disabled")
			}
		default:
			return fmt.Errorf("NVIDIA DeepSeek thinking must be a boolean or an object with type")
		}
	}
	if mode == "" {
		return nil
	}
	if mode != "none" && mode != "high" && mode != "max" {
		return fmt.Errorf("NVIDIA DeepSeek reasoning_effort %q is unsupported; use none, high, or max", mode)
	}
	kwargs := map[string]any{}
	if existing, ok := out["chat_template_kwargs"].(map[string]any); ok {
		for k, v := range existing {
			kwargs[k] = v
		}
	}
	kwargs["thinking"] = mode != "none"
	out["chat_template_kwargs"] = kwargs
	out["reasoning_effort"] = mode
	return nil
}
