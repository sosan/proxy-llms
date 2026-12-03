package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// NvidiaProvider ports src/providers/nvidia-provider.ts.
type NvidiaProvider struct {
	BaseProvider
}

func NewNvidiaProvider(apiKey, baseURL string, limiter *ratelimit.Limiter) *NvidiaProvider {
	return &NvidiaProvider{BaseProvider: BaseProvider{
		providerName: "nvidia", apiKey: apiKey, baseURL: baseURL, limiter: limiter,
	}}
}

// SanitizeNvidiaPayload strips parameters known to cause instability on
// NVIDIA routes.
func SanitizeNvidiaPayload(payload types.Payload) types.Payload {
	if payload == nil {
		return nil
	}
	out := make(types.Payload, len(payload))
	for k, v := range payload {
		switch k {
		case "frequency_penalty", "presence_penalty", "logprobs", "top_logprobs", "seed":
			continue
		}
		out[k] = v
	}
	return out
}

// HasLeakedReasoning reports whether a completion starts with a reasoning /
// thinking marker that should not be exposed to clients.
func HasLeakedReasoning(content string) bool {
	lower := strings.ToLower(strings.TrimLeft(content, " \t\r\n"))
	for _, prefix := range []string{
		"<thinking", "<reasoning", "### thinking", "reasoning:", "<|thinking|>", "<think",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func nvidiaRetryableRequest(e *apierror.Error) bool {
	switch e.Status {
	case 400, 408, 502, 503, 504:
		return true
	}
	return false
}

// dispatchDenied builds the local 429 returned when the hard upstream
// ceiling (or a freshly opened circuit) blocks a real HTTP call. Each retry
// attempt passes through TryDispatch, so retries cannot exceed NIM's 40/min.
func (p *NvidiaProvider) dispatchDenied(delayMs float64, reason string) error {
	retry := int64(math.Max(1, math.Ceil(delayMs/1000)))
	return utils.ThrowRateLimited(utils.ReservationResponse{
		Granted:    false,
		RetryAfter: strconv.FormatInt(retry, 10),
		Headers:    map[string]string{"X-RateLimit-Reason": reason},
	}, nil)
}

func nvidiaRetryableStream(e *apierror.Error) bool {
	switch e.Status {
	case 408, 502, 503, 504:
		return true
	}
	return false
}

func nvidiaTimeoutError() *apierror.Error {
	return apierror.New(
		"NVIDIA did not send a response before the proxy timeout", 504,
		"upstream_timeout", "NVIDIA took too long to respond. Retry the request or try a faster model.", nil,
	)
}

func nvidiaNetworkError(err error) *apierror.Error {
	return apierror.New(
		fmt.Sprintf("Network error while contacting NVIDIA: %v", err), 502,
		"upstream_network_error", "Could not connect to NVIDIA. Retry the request in a few seconds.", nil,
	)
}

// MakeRequest resolves the rate gate once (outside the retry loop) and
// forwards a sanitized payload to NVIDIA.
func (p *NvidiaProvider) MakeRequest(ctx context.Context, endpoint string, payload types.Payload, format string) (any, error) {
	requestID := newRequestID()
	uri := p.baseURL + endpoint
	sanitized := SanitizeNvidiaPayload(payload)

	msgs, _ := sanitized["messages"].([]any)
	logger.Info("[%s] → Request uri=%s model=%v messages=%d", requestID, uri, sanitized["model"], len(msgs))
	logger.LogUpstreamConfig(requestID, sanitized)

	// One slot for the HTTP request plus one extra per tool result the
	// harness sends back, so tool loops stay inside the 40/min NIM budget.
	token, err := p.ensureCooldownWithCost(ctx, requestID, 1+ToolResultCost(sanitized), SleepWithContext)
	if err != nil {
		logger.Error("[%s] ✘ LOCAL DENIAL: NVIDIA rate gate (no request sent to NVIDIA API): %v", requestID, err)
		return nil, err
	}

	return ExecuteWithRetry(ctx, requestID, func() (any, error) {
		return p.doRequest(ctx, requestID, uri, sanitized, token)
	}, nvidiaRetryableRequest, providerConfigRateLimit(p.Name()))
}

func (p *NvidiaProvider) doRequest(ctx context.Context, requestID, uri string, payload types.Payload, token string) (any, error) {
	// Mirrors the TypeScript finally block: release the lease after every
	// attempt (there is no outer release in makeRequest).
	defer p.releaseCooldown(token)

	scope := p.beginTimeout(ctx, requestID)
	defer scope.close()

	headers := map[string]string{"Authorization": "Bearer " + p.apiKey}
	req, err := p.newRequest(scope.ctx, uri, payload, headers)
	if err != nil {
		return nil, nvidiaNetworkError(err)
	}
	if p.limiter != nil {
		allowed, delayMs, reason, err := p.dispatchWithWait(ctx, requestID, SleepWithContext)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, p.dispatchDenied(delayMs, reason)
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if scope.ctx.Err() != nil {
			logger.Error("[%s] ✘ Timeout — NVIDIA did not respond in time", requestID)
			return nil, nvidiaTimeoutError()
		}
		logger.Error("[%s] ✘ Network error: %v", requestID, err)
		return nil, nvidiaNetworkError(err)
	}
	defer resp.Body.Close()
	scope.clear() // timeout only covers headers, as in the TS implementation

	logger.Info("[%s] ← Response received status=%d contentType=%s", requestID, resp.StatusCode, resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody := p.ReadErrorBody(resp)
		logger.Error("[%s] ✘ Server error status=%d retryAfter=%s body=%s", requestID, resp.StatusCode, resp.Header.Get("Retry-After"), jsonString(errorBody))
		if resp.StatusCode == 429 {
			p.openCircuit()
		}
		return nil, WithRateLimitHeaders(p.CreateUpstreamError(resp, errorBody, p.Name()), p.Name())
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, nvidiaNetworkError(err)
	}
	var jsonValue any
	if err := json.Unmarshal(data, &jsonValue); err != nil {
		return nil, nvidiaNetworkError(err)
	}
	if err := ValidateOpenAIResponse(jsonValue); err != nil {
		return nil, err
	}
	// Tool-only responses (content:null + tool_calls) are valid completions.
	// Normalize them so both OpenAI clients and the Claude transformer see
	// well-formed ids, names and JSON-string arguments.
	jsonValue = NormalizeOpenAIResponse(jsonValue)
	if parts := ClassifyOpenAIResponse(jsonValue); len(parts.ToolCalls) > 0 {
		p.chargeToolCalls(len(parts.ToolCalls))
	}

	if obj, ok := jsonValue.(map[string]any); ok {
		if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
			if first, ok := choices[0].(map[string]any); ok {
				if message, ok := first["message"].(map[string]any); ok {
					if content, ok := message["content"].(string); ok && HasLeakedReasoning(content) {
						return nil, apierror.New(
							"NVIDIA returned response with leaked reasoning tokens", 422,
							"upstream_malformed_response",
							"NVIDIA returned a malformed response. Retry the request or try a different model.", nil,
						)
					}
				}
			}
		}
	}
	logger.Info("[%s] ✔ Completed", requestID)
	return jsonValue, nil
}

// MakeStreamRequest returns the upstream SSE response without reading its
// body. The lease is released as soon as headers are available.
func (p *NvidiaProvider) MakeStreamRequest(ctx context.Context, endpoint string, payload types.Payload) (*http.Response, error) {
	requestID := newRequestID()
	uri := p.baseURL + endpoint
	sanitized := SanitizeNvidiaPayload(payload)

	logger.Info("[%s] → Stream request uri=%s model=%v", requestID, uri, sanitized["model"])
	logger.LogUpstreamConfig(requestID, sanitized)

	token, err := p.ensureCooldownWithCost(ctx, requestID, 1+ToolResultCost(sanitized), SleepWithContext)
	if err != nil {
		logger.Error("[%s] ✘ LOCAL DENIAL: NVIDIA rate gate (no request sent to NVIDIA API): %v", requestID, err)
		return nil, err
	}

	return ExecuteWithRetry(ctx, requestID, func() (*http.Response, error) {
		return p.doStreamRequest(ctx, requestID, uri, sanitized, token)
	}, nvidiaRetryableStream, providerConfigRateLimit(p.Name()))
}

func (p *NvidiaProvider) doStreamRequest(ctx context.Context, requestID, uri string, payload types.Payload, token string) (*http.Response, error) {
	released := false
	release := func() {
		if !released {
			released = true
			p.releaseCooldown(token)
		}
	}

	scope := p.beginTimeout(ctx, requestID)
	req, err := p.newRequest(scope.ctx, uri, payload, map[string]string{"Authorization": "Bearer " + p.apiKey})
	if err != nil {
		scope.close()
		release()
		return nil, nvidiaNetworkError(err)
	}
	if p.limiter != nil {
		allowed, delayMs, reason, err := p.dispatchWithWait(ctx, requestID, SleepWithContext)
		if err != nil {
			scope.close()
			release()
			return nil, err
		}
		if !allowed {
			scope.close()
			release()
			return nil, p.dispatchDenied(delayMs, reason)
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		scope.close()
		release()
		if scope.ctx.Err() != nil {
			logger.Error("[%s] ✘ Timeout — NVIDIA did not respond in time", requestID)
			return nil, nvidiaTimeoutError()
		}
		logger.Error("[%s] ✘ Network error: %v", requestID, err)
		return nil, nvidiaNetworkError(err)
	}
	scope.clear()

	logger.Info("[%s] ← Upstream response status=%d contentType=%s", requestID, resp.StatusCode, resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody := p.ReadErrorBody(resp)
		logger.Error("[%s] ✘ Upstream error status=%d retryAfter=%s body=%s", requestID, resp.StatusCode, resp.Header.Get("Retry-After"), jsonString(errorBody))
		if resp.StatusCode == 429 {
			p.openCircuit()
		}
		release()
		return nil, WithRateLimitHeaders(p.CreateUpstreamError(resp, errorBody, p.Name()), p.Name())
	}

	release()
	// Count tool calls generated inside the SSE stream as extra quota slots.
	// The wrapper observes the bytes the controller reads and charges once at
	// EOF (or on Close), without buffering the stream.
	resp.Body = newToolCallCountingBody(resp.Body, p.limiter, p.Name())
	return resp, nil
}

func (p *NvidiaProvider) chargeToolCalls(count int) {
	if p.limiter != nil && count > 0 {
		p.limiter.ChargeExtra(p.Name(), count)
	}
}

// acquireSlotWithWait keeps retrying a denied local reservation until a slot
// frees or the wait cap (NIM_MAX_QUEUE_DELAY_MS) is exhausted. Waiting for a
// slot is preferable to returning 429: it never pushes more requests toward
// NVIDIA than the local ceiling allows. A real upstream 429 (circuit_open)
// is never waited on — NIM's 40-minute penalty cannot be shortened by
// queueing, so that denial is returned immediately.
func (p *NvidiaProvider) acquireSlotWithWait(ctx context.Context, requestID string, cost int, sleep func(context.Context, float64) error) (ratelimit.Reservation, error) {
	maxWait := p.limiter.MaxQueueDelayMs(p.Name())
	start := time.Now()
	for {
		res, err := p.limiter.ReserveWithCost(ctx, p.Name(), cost)
		if err != nil || res.Allowed || res.Reason == ratelimit.ReasonCircuitOpen {
			return res, err
		}
		remaining := float64(maxWait) - float64(time.Since(start).Milliseconds())
		if remaining <= 0 {
			return res, nil // last denial: caller turns it into a local 429
		}
		wait := math.Min(math.Max(res.DelayMs, 250), remaining)
		logger.Info("[%s] waiting %.0fms for a local NIM slot (reason=%s)", requestID, wait, res.Reason)
		if err := sleep(ctx, wait); err != nil {
			return ratelimit.Reservation{}, err
		}
	}
}

// dispatchWithWait applies the same wait-then-retry policy to the hard
// upstream dispatch ceiling (TryDispatch), including retry attempts.
func (p *NvidiaProvider) dispatchWithWait(ctx context.Context, requestID string, sleep func(context.Context, float64) error) (bool, float64, string, error) {
	maxWait := p.limiter.MaxQueueDelayMs(p.Name())
	start := time.Now()
	for {
		ok, delayMs, reason := p.limiter.TryDispatchForRequest(p.Name(), requestID)
		if ok || reason == ratelimit.ReasonCircuitOpen || reason == ratelimit.ReasonStorageFailure {
			return ok, delayMs, reason, nil
		}
		remaining := float64(maxWait) - float64(time.Since(start).Milliseconds())
		if remaining <= 0 {
			return false, delayMs, reason, nil
		}
		wait := math.Min(math.Max(delayMs, 250), remaining)
		logger.Info("[%s] waiting %.0fms for an upstream dispatch slot (reason=%s)", requestID, wait, reason)
		if err := sleep(ctx, wait); err != nil {
			return false, 0, "", err
		}
	}
}

// ensureCooldownWithCost acquires cost slots from the rate gate before a
// request. With no gate configured the request proceeds, matching the TS
// behaviour.
func (p *NvidiaProvider) ensureCooldownWithCost(ctx context.Context, requestID string, cost int, sleep func(context.Context, float64) error) (string, error) {
	if p.limiter == nil {
		logger.Warn("NVIDIA rate limiter not configured, proceeding without cooldown slot")
		return "", nil
	}
	res, err := p.acquireSlotWithWait(ctx, requestID, cost, sleep)
	if err != nil {
		return "", err
	}
	if !res.Allowed {
		rr := utils.ReservationResponse{
			Granted:    res.Allowed,
			RetryAfter: res.RetryAfter,
			Headers:    res.Headers,
		}
		if rr.RetryAfter == "" && res.DelayMs > 0 {
			rr.RetryAfter = strconv.FormatInt(int64(math.Ceil(res.DelayMs/1000)), 10)
		}
		return "", utils.ThrowRateLimited(rr, map[string]string{})
	}
	return res.Token, nil
}

func (p *NvidiaProvider) releaseCooldown(token string) {
	if p.limiter == nil {
		return
	}
	p.limiter.InflightDone(p.Name(), token)
}

func (p *NvidiaProvider) openCircuit() {
	if p.limiter == nil {
		return
	}
	p.limiter.OpenCircuit(p.Name(), p.limiter.CircuitTTL(p.Name()))
}
