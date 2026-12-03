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

// LocalProvider ports src/providers/local-provider.ts. LMStudio, LlamaCPP and
// Ollama all share this implementation; only name and base URL differ.
type LocalProvider struct {
	BaseProvider
}

func NewLocalProvider(name, baseURL string) *LocalProvider {
	return &LocalProvider{BaseProvider: BaseProvider{
		providerName: name, apiKey: "", baseURL: baseURL,
	}}
}

func (p *LocalProvider) timeoutError() *apierror.Error {
	return apierror.New(
		fmt.Sprintf("%s did not respond before the proxy timeout", p.Name()), 504,
		"upstream_timeout", fmt.Sprintf("%s took too long to respond. Ensure the server is running.", p.Name()), nil,
	)
}

func (p *LocalProvider) networkError(err error) *apierror.Error {
	return apierror.New(
		fmt.Sprintf("Cannot connect to %s: %v", p.Name(), err), 502,
		"upstream_network_error",
		fmt.Sprintf("Could not connect to %s. Ensure the server is running at %s.", p.Name(), p.baseURL), nil,
	)
}

func (p *LocalProvider) MakeRequest(ctx context.Context, endpoint string, payload types.Payload, format string) (any, error) {
	requestID := newRequestID()
	uri := p.baseURL + endpoint
	logger.Info("[%s] → %s request uri=%s", requestID, p.Name(), uri)
	logger.LogUpstreamConfig(requestID, payload)

	scope := p.beginTimeout(ctx, requestID)
	defer scope.close()

	req, err := p.newRequest(scope.ctx, uri, payload, nil)
	if err != nil {
		return nil, p.networkError(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if scope.ctx.Err() != nil {
			return nil, p.timeoutError()
		}
		return nil, p.networkError(err)
	}
	defer resp.Body.Close()
	scope.clear()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody := p.ReadErrorBody(resp)
		return nil, p.CreateUpstreamError(resp, errorBody, p.Name())
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, p.networkError(err)
	}
	var jsonValue any
	if err := json.Unmarshal(data, &jsonValue); err != nil {
		return nil, p.networkError(err)
	}
	return jsonValue, nil
}

func (p *LocalProvider) MakeStreamRequest(ctx context.Context, endpoint string, payload types.Payload) (*http.Response, error) {
	requestID := newRequestID()
	uri := p.baseURL + endpoint
	logger.Info("[%s] → %s stream request uri=%s", requestID, p.Name(), uri)
	logger.LogUpstreamConfig(requestID, payload)

	scope := p.beginTimeout(ctx, requestID)
	req, err := p.newRequest(scope.ctx, uri, payload, nil)
	if err != nil {
		scope.close()
		return nil, p.networkError(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		scope.close()
		if scope.ctx.Err() != nil {
			return nil, p.timeoutError()
		}
		return nil, p.networkError(err)
	}
	scope.clear()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody := p.ReadErrorBody(resp)
		return nil, p.CreateUpstreamError(resp, errorBody, p.Name())
	}
	return resp, nil
}
