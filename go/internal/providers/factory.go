package providers

import (
	"fmt"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/types"
)

const (
	DefaultNvidiaBaseURL     = "https://integrate.api.nvidia.com/v1"
	DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	DefaultLMStudioBaseURL   = "http://localhost:1234/v1"
	DefaultLlamaCppBaseURL   = "http://localhost:8080/v1"
	DefaultOllamaBaseURL     = "http://localhost:11434/v1"
)

// IsValidProviderType mirrors isValidProviderType: only the five providers
// with a concrete implementation are accepted.
func IsValidProviderType(name string) bool {
	return config.IsValidProviderType(name)
}

// GetProviderByName creates a provider by name. Defaults and credential
// wiring mirror createProvider in provider-factory.ts.
func GetProviderByName(cfg types.Config, name string, limiter *ratelimit.Limiter) (Provider, error) {
	switch name {
	case "nvidia":
		baseURL := cfg.NVIDIABaseURL
		if baseURL == "" {
			baseURL = DefaultNvidiaBaseURL
		}
		return NewNvidiaProvider(cfg.NVIDIAAPIKey, baseURL, limiter), nil
	case "openrouter":
		baseURL := cfg.OpenRouterBaseURL
		if baseURL == "" {
			baseURL = DefaultOpenRouterBaseURL
		}
		return NewOpenRouterProvider(cfg.OpenRouterAPIKey, baseURL), nil
	case "lmstudio":
		baseURL := cfg.LMStudioBaseURL
		if baseURL == "" {
			baseURL = DefaultLMStudioBaseURL
		}
		return NewLocalProvider("lmstudio", baseURL), nil
	case "llamacpp":
		baseURL := cfg.LlamaCppBaseURL
		if baseURL == "" {
			baseURL = DefaultLlamaCppBaseURL
		}
		return NewLocalProvider("llamacpp", baseURL), nil
	case "ollama":
		baseURL := cfg.OllamaBaseURL
		if baseURL == "" {
			baseURL = DefaultOllamaBaseURL
		}
		return NewLocalProvider("ollama", baseURL), nil
	default:
		return nil, fmt.Errorf("Unknown provider type: %s", name)
	}
}
