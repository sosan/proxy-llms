package utils

import (
	"fmt"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/types"
)

// ResolveGatewayModel maps a Claude tier model to the configured gateway
// model and strips the provider prefix from it.
// It returns an error equivalent to the TypeScript "ModelMappingError"
// response when the mapping is empty or absent.
func ResolveGatewayModel(cfg types.Config, payload types.Payload) (types.Payload, error) {
	model := payload.Model()
	mapped := config.ResolveAnthropicModel(cfg, model)
	if mapped == "" {
		return nil, fmt.Errorf("api-error:400:%s", "Mapped model is empty")
	}
	if mapped == model {
		return nil, fmt.Errorf("api-error:400:Model %q is not mapped to a gateway model. Please specify a model alias in the request body that maps to a supported gateway model.", model)
	}
	updated := payload.Clone()
	idx := -1
	for i := 0; i < len(mapped); i++ {
		if mapped[i] == '/' {
			idx = i
			break
		}
	}
	updated.SetModel(mapped[idx+1:])
	return updated, nil
}

// ParseClaudeRequest validates a Claude /messages payload and resolves its
// provider prefix, mirroring parseClaudeRequest in utils/claude-request.ts.
func ParseClaudeRequest(payload types.Payload) (string, error) {
	if payload == nil {
		return "", fmt.Errorf("api-error:400:Invalid or missing request body: expected valid JSON")
	}
	model := payload.Model()
	if model == "" {
		return "", fmt.Errorf("api-error:400:Model not specified in request body")
	}
	parts := splitFirst(model, '/')
	providerDC := parts[0]
	if providerDC == "" {
		return "", fmt.Errorf("api-error:400:Invalid model format. Expected \"provider/model\"")
	}
	if _, ok := config.ProviderConfigs[providerDC]; !ok {
		return "", fmt.Errorf("api-error:400:Unknown provider: %q. Supported: %s", providerDC, config.SupportedProviders())
	}
	return providerDC, nil
}

func splitFirst(s string, sep byte) []string {
	for i := 0; i < len(s); i++ {
		if s[i] == sep {
			return []string{s[:i], s[i+1:]}
		}
	}
	return []string{s}
}

// GetUserFacingErrorMessage maps errors to stable user-facing wording.
func GetUserFacingErrorMessage(err error) string {
	if pe, ok := err.(*apierror.Error); ok {
		switch pe.Status {
		case 400:
			return "Invalid request sent to provider."
		case 401:
			return "Provider authentication failed. Check API key."
		case 429:
			return "Provider rate limit reached. Please retry shortly."
		case 502, 503, 504:
			return "Provider is temporarily unavailable. Please retry."
		}
		switch pe.Code {
		case "upstream_timeout":
			return "Provider request timed out."
		case "upstream_network_error":
			return "Could not connect to provider."
		case "upstream_rate_limited":
			return "Provider rate limit reached. Please retry shortly."
		case "local_rate_limited":
			return "Local rate limit reached; no request was sent to the provider. Please retry shortly."
		}
	}
	msg := err.Error()
	if msg == "" {
		return "Provider request failed unexpectedly."
	}
	return msg
}

// FormatUserErrorPreview truncates an error message for short chat replies.
func FormatUserErrorPreview(err error, maxLen int) string {
	msg := GetUserFacingErrorMessage(err)
	if len(msg) > maxLen {
		msg = msg[:maxLen]
	}
	return msg
}

// AppendRequestId appends a request_id suffix when available.
func AppendRequestId(message string, requestID string) string {
	base := message
	if base == "" {
		base = "Provider request failed unexpectedly."
	}
	if requestID != "" {
		return fmt.Sprintf("%s (request_id=%s)", base, requestID)
	}
	return base
}
