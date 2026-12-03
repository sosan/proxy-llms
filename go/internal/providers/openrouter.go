package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
)

// OpenRouterProvider ports src/providers/openrouter-provider.ts. It uses the
// shared BaseProvider.transformRequest and OpenAI-compatible payloads.
type OpenRouterProvider struct {
	BaseProvider
}

func NewOpenRouterProvider(apiKey, baseURL string) *OpenRouterProvider {
	return &OpenRouterProvider{BaseProvider: BaseProvider{
		providerName: "openrouter", apiKey: apiKey, baseURL: baseURL,
	}}
}

func (p *OpenRouterProvider) headers() map[string]string {
	return map[string]string{
		"Authorization":     "Bearer " + p.apiKey,
		"HTTP-Referer":      "https://proxy-llms.local",
		"X-Title":           "Proxy LLMs",
		"anthropic-version": "2023-06-01",
	}
}

func openRouterRetryable(e *apierror.Error) bool {
	switch e.Status {
	case 408, 502, 503, 504:
		return true
	}
	return false
}

func openRouterTimeoutError() *apierror.Error {
	return apierror.New(
		"OpenRouter did not send a response before the proxy timeout", 504,
		"upstream_timeout", "OpenRouter took too long to respond. Retry the request or try a faster model.", nil,
	)
}

func openRouterNetworkError(err error) *apierror.Error {
	return apierror.New(
		fmt.Sprintf("Network error while contacting OpenRouter: %v", err), 502,
		"upstream_network_error", "Could not connect to OpenRouter. Retry the request in a few seconds.", nil,
	)
}

func (p *OpenRouterProvider) MakeRequest(ctx context.Context, endpoint string, payload types.Payload, format string) (any, error) {
	requestID := newRequestID()
	uri := p.baseURL + endpoint
	msgs := payload.Messages()
	logger.Info("[%s] → Request uri=%s model=%v messages=%d", requestID, uri, payload["model"], len(msgs))
	logger.LogUpstreamConfig(requestID, payload)

	return ExecuteWithRetry(ctx, requestID, func() (any, error) {
		return p.doRequest(ctx, requestID, uri, payload)
	}, openRouterRetryable, providerConfigRateLimit(p.Name()))
}

func (p *OpenRouterProvider) doRequest(ctx context.Context, requestID, uri string, payload types.Payload) (any, error) {
	scope := p.beginTimeout(ctx, requestID)
	defer scope.close()

	req, err := p.newRequest(scope.ctx, uri, payload, p.headers())
	if err != nil {
		return nil, openRouterNetworkError(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if scope.ctx.Err() != nil {
			logger.Error("[%s] ✘ Timeout — OpenRouter did not respond in time", requestID)
			return nil, openRouterTimeoutError()
		}
		logger.Error("[%s] ✘ Network error: %v", requestID, err)
		return nil, openRouterNetworkError(err)
	}
	defer resp.Body.Close()
	scope.clear()

	logger.Info("[%s] ← Response received status=%d contentType=%s", requestID, resp.StatusCode, resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody := p.ReadErrorBody(resp)
		logger.Error("[%s] ✘ Server error status=%d retryAfter=%s body=%s", requestID, resp.StatusCode, resp.Header.Get("Retry-After"), jsonString(errorBody))
		return nil, WithRateLimitHeaders(p.CreateUpstreamError(resp, errorBody, p.Name()), p.Name())
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, openRouterNetworkError(err)
	}
	var jsonValue any
	if err := json.Unmarshal(data, &jsonValue); err != nil {
		return nil, openRouterNetworkError(err)
	}
	logger.Info("[%s] ✔ Completed", requestID)
	return jsonValue, nil
}

func (p *OpenRouterProvider) MakeStreamRequest(ctx context.Context, endpoint string, payload types.Payload) (*http.Response, error) {
	requestID := newRequestID()
	uri := p.baseURL + endpoint
	logger.Info("[%s] → Stream request uri=%s model=%v", requestID, uri, payload["model"])
	logger.LogUpstreamConfig(requestID, payload)

	return ExecuteWithRetry(ctx, requestID, func() (*http.Response, error) {
		return p.doStreamRequest(ctx, requestID, uri, payload)
	}, openRouterRetryable, providerConfigRateLimit(p.Name()))
}

func (p *OpenRouterProvider) doStreamRequest(ctx context.Context, requestID, uri string, payload types.Payload) (*http.Response, error) {
	scope := p.beginTimeout(ctx, requestID)
	req, err := p.newRequest(scope.ctx, uri, payload, p.headers())
	if err != nil {
		scope.close()
		return nil, openRouterNetworkError(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		scope.close()
		if scope.ctx.Err() != nil {
			logger.Error("[%s] ✘ Timeout — OpenRouter did not respond in time", requestID)
			return nil, openRouterTimeoutError()
		}
		logger.Error("[%s] ✘ Network error: %v", requestID, err)
		return nil, openRouterNetworkError(err)
	}
	scope.clear()

	logger.Info("[%s] ← Upstream response status=%d contentType=%s", requestID, resp.StatusCode, resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody := p.ReadErrorBody(resp)
		logger.Error("[%s] ✘ Upstream error status=%d retryAfter=%s body=%s", requestID, resp.StatusCode, resp.Header.Get("Retry-After"), jsonString(errorBody))
		return nil, WithRateLimitHeaders(p.CreateUpstreamError(resp, errorBody, p.Name()), p.Name())
	}
	return resp, nil
}
