// Package config is the single source of truth for providers, model aliases
// and per-model defaults. Ported from src/config/providers.ts.
package config

import (
	"fmt"
	"strings"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
)

func f(v float64) *float64 { return &v }
func bo(v bool) *bool      { return &v }

// ProviderOrder preserves the insertion order of ProviderConfigs, which is
// observable in the supported-providers error message and /v1/models output.
var ProviderOrder = []string{"claude", "nvidia", "google", "openrouter", "lmstudio", "llamacpp", "ollama"}

// ProviderConfigs mirrors _ProviderConfigs in the TypeScript source.
var ProviderConfigs = map[string]types.ProviderConfig{
	"claude": {
		Endpoint: "/messages",
		Models: map[string]string{
			"claude-opus-4-7":   "claude-opus-4-7",
			"claude-sonnet-4-6": "claude-sonnet-4-6",
			"claude-haiku-4-6":  "claude-haiku-4-6",
		},
		ModelOrder:          []string{"claude-opus-4-7", "claude-sonnet-4-6", "claude-haiku-4-6"},
		SupportsToolCalling: true,
	},
	"nvidia": {
		Endpoint:      "/chat/completions",
		AlterEndpoint: "/messages",
		RateLimit: &types.RateLimitConfig{
			// NIM's hard ceiling is 40 req/min. We stay at 32 (80%) to keep a
			// margin for tool-call slots and avoid the 30-40 minute ban.
			// NVIDIA_MAX_REQUESTS_PER_MINUTE overrides this at runtime.
			RequestsPerMinute: 32,
			MinRetryDelayMs:   2500,
			MaxQueueDelayMs:   600000, // 10 min: tool loops can be long; prefer waiting to a 429
			JitterMs:          300,
			CircuitBreakerTTL: 40 * 60000, // NIM's penalty after a real 429
			MaxConcurrent:     3,
		},
		Models: map[string]string{
			"z-ai/glm-5.1":                        "z-ai/glm-5.1",
			"z-ai/glm-5.2":                        "z-ai/glm-5.2",
			"z-ai/glm-5.3-flash":                  "z-ai/glm-5.3-flash",
			"z-ai/glm5.1":                         "z-ai/glm-5.1",
			"zai/glm-5.1":                         "z-ai/glm-5.1",
			"zai/glm5.1":                          "z-ai/glm-5.1",
			"mistralai/mistral-large-4-1t-a52b":   "mistralai/mistral-large-4-1t-a52b",
			"minimaxai/minimax-m3":                "minimaxai/minimax-m3",
			"moonshotai/kimi-k3":                  "moonshotai/kimi-k3",
			"z-ai/glm4.7":                         "z-ai/glm4.7",
			"deepseek/deepseek-v4-flash-0731":     "deepseek-ai/deepseek-v4-flash-0731",
			"deepseek/deepseek-v4-pro":            "deepseek-ai/deepseek-v4-pro",
			"minimaxai/minimax-m2.7":              "minimaxai/minimax-m2.7",
			"moonshotai/kimi-k2-thinking":         "moonshotai/kimi-k2-thinking",
			"qwen/qwen3-coder-480b-a35b-instruct": "qwen/qwen3-coder-480b-a35b-instruct",
			"openai/gpt-oss-120b":                 "openai/gpt-oss-120b",
			"stepfun-ai/step-3.5-flash":           "stepfun-ai/step-3.5-flash",
			"google/gemma-4-31b-it":               "google/gemma-4-31b-it",
			"poolside/laguna-xs-2.1":              "poolside/laguna-xs-2.1",
		},
		ModelOrder: []string{
			"z-ai/glm-5.1", "z-ai/glm-5.2", "z-ai/glm-5.3-flash", "z-ai/glm5.1",
			"zai/glm-5.1", "zai/glm5.1", "mistralai/mistral-large-4-1t-a52b",
			"minimaxai/minimax-m3", "moonshotai/kimi-k3", "z-ai/glm4.7",
			"deepseek/deepseek-v4-flash-0731", "deepseek/deepseek-v4-pro",
			"minimaxai/minimax-m2.7", "moonshotai/kimi-k2-thinking",
			"qwen/qwen3-coder-480b-a35b-instruct", "openai/gpt-oss-120b",
			"stepfun-ai/step-3.5-flash", "google/gemma-4-31b-it", "poolside/laguna-xs-2.1",
		},
		SupportsToolCalling: true,
	},
	"google": {
		Endpoint: "/chat/completions",
		Models:   map[string]string{},
	},
	"openrouter": {
		Endpoint:      "/chat/completions",
		AlterEndpoint: "/messages",
		Models: map[string]string{
			"poolside/laguna-s-2.1:free":                         "poolside/laguna-s-2.1:free",
			"tencent/hy3:free":                                   "tencent/hy3:free",
			"nvidia/nemotron-3-ultra-550b-a55b:free":             "nvidia/nemotron-3-ultra-550b-a55b:free",
			"nvidia/nemotron-3-super-120b-a12b:free":             "nvidia/nemotron-3-super-120b-a12b:free",
			"openai/gpt-oss-120b:free":                           "openai/gpt-oss-120b:free",
			"openai/gpt-oss-20b:free":                            "openai/gpt-oss-20b:free",
			"google/gemma-4-31b-it:free":                         "google/gemma-4-31b-it:free",
			"google/gemma-4-26b-a4b-it:free":                     "google/gemma-4-26b-a4b-it:free",
			"nvidia/nemotron-3-nano-30b-a3b:free":                "nvidia/nemotron-3-nano-30b-a3b:free",
			"nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free": "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free",
			"nvidia/nemotron-nano-9b-v2:free":                    "nvidia/nemotron-nano-9b-v2:free",
			"nvidia/nemotron-nano-12b-v2-vl:free":                "nvidia/nemotron-nano-12b-v2-vl:free",
		},
		ModelOrder: []string{
			"poolside/laguna-s-2.1:free", "tencent/hy3:free",
			"nvidia/nemotron-3-ultra-550b-a55b:free", "nvidia/nemotron-3-super-120b-a12b:free",
			"openai/gpt-oss-120b:free", "openai/gpt-oss-20b:free",
			"google/gemma-4-31b-it:free", "google/gemma-4-26b-a4b-it:free",
			"nvidia/nemotron-3-nano-30b-a3b:free", "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free",
			"nvidia/nemotron-nano-9b-v2:free", "nvidia/nemotron-nano-12b-v2-vl:free",
		},
		SupportsToolCalling: true,
	},
	"lmstudio": {Endpoint: "/chat/completions", Models: map[string]string{}},
	"llamacpp": {Endpoint: "/chat/completions", Models: map[string]string{}},
	"ollama":   {Endpoint: "/chat/completions", Models: map[string]string{}},
}

func chatTemplateThinking(enabled bool) map[string]any {
	return map[string]any{"chat_template_kwargs": map[string]any{"thinking": enabled}}
}
func chatTemplateEnableThinking() map[string]any {
	return map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": true, "clear_thinking": false}}
}
func reasoningExtra() map[string]any {
	return map[string]any{"reasoning": map[string]any{"enabled": true, "exclude": false}}
}

// ModelDefaultsById mirrors the TypeScript table of per-model defaults.
var ModelDefaultsById = map[string]types.ModelDefaults{
	"nvidia/openai/gpt-oss-120b": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.2), TopP: f(1), MaxTokens: f(32768), Stream: bo(true),
	},
	"nvidia/z-ai/glm4.7": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(0.95), MaxTokens: f(32768), Stream: bo(true),
		Extra: chatTemplateEnableThinking(),
	},
	"nvidia/z-ai/glm5.1": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(0.95), MaxTokens: f(32768), Stream: bo(true),
		SupportsToolCalling: bo(false), Extra: chatTemplateEnableThinking(),
	},
	"nvidia/z-ai/glm-5.1": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(0.95), MaxTokens: f(32768), MaxTokensCap: 32768,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateEnableThinking(),
	},
	"nvidia/z-ai/glm-5.2": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(0.95), MaxTokens: f(32768), MaxTokensCap: 32768,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateEnableThinking(),
	},
	"nvidia/z-ai/glm-5.3-flash": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(0.95), MaxTokens: f(32768), MaxTokensCap: 32768,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateEnableThinking(),
	},
	"nvidia/mistralai/mistral-large-4-1t-a52b": {
		Endpoint: "/chat/completions", Format: "openai",
		// Code workloads want determinism: temperature 0 makes the sampling
		// greedy; top_p is left at the API default (1) because the docs advise
		// against changing both at once.
		// reasoning_effort is the supported switch for this model —
		// chat_template_kwargs.enable_thinking is NOT honored. With "high" the
		// response carries reasoning_content separately from the final answer.
		// max_tokens includes reasoning, so leave headroom above the API
		// default of 4096 to avoid ending mid-reasoning with null content.
		Temperature: f(0), TopP: f(1), MaxTokens: f(16384), MaxTokensCap: 16384,
		Stream: bo(true), SupportsToolCalling: bo(true),
		Force: map[string]any{"temperature": 0, "top_p": 1, "reasoning_effort": "high"},
	},
	"nvidia/deepseek/deepseek-v4-flash-0731": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(16384), MaxTokensCap: 16384, Stream: bo(true),
		Extra: map[string]any{"chat_template_kwargs": map[string]any{"thinking": false}},
	},
	"nvidia/deepseek/deepseek-v4-pro": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(16384), MaxTokensCap: 16384, Stream: bo(true),
		Extra: map[string]any{"chat_template_kwargs": map[string]any{"thinking": false}},
	},
	"nvidia/minimaxai/minimax-m2.7": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.2), TopP: f(0.9), MaxTokens: f(8192), MaxTokensCap: 8192, Stream: bo(true),
	},
	"nvidia/moonshotai/kimi-k2-thinking": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.6), TopP: f(0.95), MaxTokens: f(32768), Stream: bo(true),
	},
	"anthropic/claude/claude-opus-4-7": {
		Endpoint: "/messages", Format: "anthropic",
	},
	"nvidia/moonshotai/kimi-k3": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(32768), MaxTokensCap: 32768,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"nvidia/minimaxai/minimax-m3": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(32768), MaxTokensCap: 32768,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"nvidia/stepfun-ai/step-3.5-flash": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.9), MaxTokens: f(26214), Stream: bo(true),
	},
	"nvidia/qwen/qwen3-coder-480b-a35b-instruct": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.7), TopP: f(0.8), MaxTokens: f(262144), Stream: bo(true), SupportsToolCalling: bo(false),
	},
	"nvidia/google/gemma-4-31b-it": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.8), MaxTokens: f(32768), Stream: bo(true), SupportsToolCalling: bo(false),
		Extra: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": true}},
	},
	"nvidia/poolside/laguna-xs-2.1": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(1), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: reasoningExtra(),
	},
	"openrouter/poolside/laguna-s-2.1:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(1), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: reasoningExtra(),
	},
	"openrouter/tencent/hy3:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(0.9), TopP: f(1), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: reasoningExtra(),
	},
	"openrouter/nvidia/nemotron-3-ultra-550b-a55b:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/nvidia/nemotron-3-super-120b-a12b:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/openai/gpt-oss-120b:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/openai/gpt-oss-20b:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/google/gemma-4-31b-it:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/google/gemma-4-26b-a4b-it:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/nvidia/nemotron-3-nano-30b-a3b:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/nvidia/nemotron-nano-9b-v2:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
	"openrouter/nvidia/nemotron-nano-12b-v2-vl:free": {
		Endpoint: "/chat/completions", Format: "openai",
		Temperature: f(1), TopP: f(0.95), MaxTokens: f(5834), MaxTokensCap: 5834,
		Stream: bo(true), SupportsToolCalling: bo(true), Extra: chatTemplateThinking(true),
	},
}

// ResolveModelFormat returns the configured format for a model, defaulting to "openai".
func ResolveModelFormat(fullModelID string) string {
	if d, ok := ModelDefaultsById[fullModelID]; ok && d.Format != "" {
		return d.Format
	}
	return "openai"
}

// ResolveModelDefaults returns defaults for a full model ID.
func ResolveModelDefaults(fullModelID string) (types.ModelDefaults, bool) {
	d, ok := ModelDefaultsById[fullModelID]
	return d, ok
}

// ResolveModel converts an alias or full ID into the upstream model ID.
func ResolveModel(cfg types.ProviderConfig, fullModelID string) (string, error) {
	parts := strings.Split(fullModelID, "/")
	if len(parts) < 2 {
		logger.Warn("Model %q does not contain a provider prefix. Attempting to resolve using full model ID or alias matching.", fullModelID)
	}
	model := ""
	if len(parts) >= 2 {
		model = strings.Join(parts[1:], "/")
	}
	if model != "" {
		logger.Debug("Resolving model for payload model: %q", fullModelID)
		if resolved, ok := cfg.Models[model]; ok {
			return resolved, nil
		}
		for _, v := range cfg.Models {
			if v == model {
				return model, nil
			}
		}
		// Partial match, e.g. "kimi-k3" matches "moonshotai/kimi-k3".
		for _, id := range cfg.Models {
			if id == fullModelID || strings.HasSuffix(id, "/"+fullModelID) {
				return id, nil
			}
		}
		return "", fmt.Errorf("Model alias %s is not supported", fullModelID)
	}
	if len(cfg.ModelOrder) == 0 {
		return "", nil
	}
	first := cfg.ModelOrder[0]
	return cfg.Models[first], nil
}

// ResolveAnthropicModel maps a Claude tier name to the configured model.
func ResolveAnthropicModel(cfg types.Config, modelInput string) string {
	lower := strings.ToLower(modelInput)
	mapped := ""
	switch {
	case strings.Contains(lower, "opus"):
		mapped = cfg.AnthropicOpusModel
	case strings.Contains(lower, "sonnet"):
		mapped = cfg.AnthropicSonnetModel
	case strings.Contains(lower, "haiku"):
		mapped = cfg.AnthropicHaikuModel
	default:
		mapped = cfg.AnthropicDefaultModel
	}
	if mapped != "" {
		return mapped
	}
	return modelInput
}

type ModelInfo struct {
	ID          string `json:"id"`
	Object      string `json:"object"`
	Created     int    `json:"created"`
	CreatedAt   string `json:"created_at"`
	OwnedBy     string `json:"owned_by"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
}

type ModelList struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

const epoch = "1970-01-01T00:00:00.000Z"

func modelInfo(id, resolvedID, providerName string) ModelInfo {
	ownedBy := providerName
	if slash := strings.Index(resolvedID, "/"); slash >= 0 {
		ownedBy = resolvedID[:slash]
	}
	return ModelInfo{
		ID: id, Object: "model", Created: 0, CreatedAt: epoch,
		OwnedBy: ownedBy, DisplayName: resolvedID, Type: "model",
	}
}

// CreateModelsList lists models for a single provider.
func CreateModelsList(providerName string) ModelList {
	cfg := ProviderConfigs[providerName]
	out := ModelList{Object: "list", Data: []ModelInfo{}}
	for _, id := range cfg.ModelOrder {
		out.Data = append(out.Data, modelInfo(id, cfg.Models[id], providerName))
	}
	return out
}

// CreateAllModelsList lists models from all providers in declaration order.
func CreateAllModelsList() ModelList {
	out := ModelList{Object: "list", Data: []ModelInfo{}}
	for _, providerName := range ProviderOrder {
		cfg := ProviderConfigs[providerName]
		for _, id := range cfg.ModelOrder {
			out.Data = append(out.Data, modelInfo(id, cfg.Models[id], providerName))
		}
	}
	return out
}

// SupportedProviders returns the comma-separated list used in error messages.
func SupportedProviders() string {
	return strings.Join(ProviderOrder, ", ")
}

// IsValidProviderType mirrors isValidProviderType.
func IsValidProviderType(name string) bool {
	switch name {
	case "nvidia", "openrouter", "lmstudio", "llamacpp", "ollama":
		return true
	}
	return false
}
