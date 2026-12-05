// Package providers is the Go port of src/providers/*.ts. It keeps the same
// behaviour as the TypeScript implementation: model alias resolution, payload
// transformation with passthrough fields, retry/backoff, upstream error
// mapping and streaming passthrough.
package providers

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// Defaults ported verbatim from base-provider.ts.
const (
	DefaultMaxTokens          = 32768
	DefaultMaxTemp            = 1.0
	DefaultMaxTopP            = 1.0
	DefaultIsStreaming        = true
	RetryMaxAttempts          = 5
	RetryBaseDelayMs          = 1000
	RetryBaseDelayMsGateway   = 5000
	JitterMaxMs               = 500
	DefaultRateLimitDelayMs   = 600000
	DefaultCircuitBreakerTTL  = 2_400_000
	ResponseTimeout           = 980 * time.Second
	MaxUpstreamErrorBodyBytes = 1 << 20
)

// Provider is the public contract consumed by controllers.
type Provider interface {
	Name() string
	TransformRequest(payload types.Payload, cfg types.ProviderConfig) (types.Payload, error)
	MakeRequest(ctx context.Context, endpoint string, payload types.Payload, format string) (any, error)
	MakeStreamRequest(ctx context.Context, endpoint string, payload types.Payload) (*http.Response, error)
}

var skipKeys = map[string]struct{}{
	"provider": {}, "model": {}, "messages": {}, "content": {},
	"max_tokens": {}, "temperature": {}, "top_p": {}, "stream": {},
}

// BaseProvider holds the shared state of every upstream provider. Specific
// providers embed it and implement MakeRequest / MakeStreamRequest.
type BaseProvider struct {
	providerName string
	apiKey       string
	baseURL      string
	limiter      *ratelimit.Limiter
}

func (p *BaseProvider) Name() string    { return p.providerName }
func (p *BaseProvider) BaseURL() string { return p.baseURL }

// httpClient has no global timeout: the per-request context (with its own
// 980s timer, cleared once headers arrive) is what bounds upstream calls.
var httpClient = &http.Client{}

// ---------------------------------------------------------------------------
// Payload transformation
// ---------------------------------------------------------------------------

// TransformRequest mirrors BaseProvider.transformRequest. Unknown payload
// fields (tools, tool_choice, response_format, stream_options, stop, ...) are
// copied through so OpenAI-compatible passthrough is preserved.
func (p *BaseProvider) TransformRequest(payload types.Payload, cfg types.ProviderConfig) (types.Payload, error) {
	fullModel := payload.Model()
	if fullModel == "" {
		logger.Warn("No model found in payload; using provider default model if available")
		return nil, apierror.New(
			"Model not specified in payload", 400,
			"model_not_specified", "Model must be specified in the request payload.", nil,
		)
	}

	modelWOProvider, err := config.ResolveModel(cfg, fullModel)
	if err != nil {
		return nil, err
	}
	defaults, hasDefaults := config.ResolveModelDefaults(fullModel)
	if !hasDefaults {
		logger.Warn("No model defaults found for model %q. Using generic defaults.", fullModel)
	}

	// requested = payload.max_tokens ?? defaults.max_tokens ?? 32768
	requested := float64(DefaultMaxTokens)
	if v, ok := asFloat64(payload["max_tokens"]); ok {
		requested = v
	} else if hasDefaults && defaults.MaxTokens != nil {
		requested = *defaults.MaxTokens
	}
	capped := requested
	if hasDefaults && defaults.MaxTokensCap > 0 && requested > defaults.MaxTokensCap {
		capped = defaults.MaxTokensCap
	}

	messages := payload.Messages()
	if len(messages) == 0 {
		if s, ok := payload["content"].(string); ok {
			messages = []any{map[string]any{"role": "user", "content": s}}
		} else if arr, ok := payload["content"].([]any); ok {
			messages = []any{map[string]any{"role": "user", "content": arr}}
		}
	}
	if len(messages) == 0 {
		if provider, ok := payload["provider"].(string); ok && provider != "" {
			messages = []any{map[string]any{
				"role": "user", "content": fmt.Sprintf("Default message for %s provider.", provider),
			}}
		}
	}

	common := types.Payload{}
	if hasDefaults {
		for k, v := range defaults.Extra {
			common[k] = v
		}
	}
	common["model"] = modelWOProvider
	common["messages"] = messages
	common["temperature"] = firstFloat(payload["temperature"], defaultsTemperature(defaults, hasDefaults), DefaultMaxTemp)
	common["top_p"] = firstFloat(payload["top_p"], defaultsTopP(defaults, hasDefaults), DefaultMaxTopP)
	common["max_tokens"] = capped
	common["stream"] = firstBool(payload["stream"], defaultsStream(defaults, hasDefaults), DefaultIsStreaming)

	for k, v := range payload {
		if _, skip := skipKeys[k]; skip || v == nil {
			continue
		}
		common[k] = v
	}
	// Forced values win over client passthrough (e.g. deterministic sampling
	// for code models), matching the "last writer wins" order above.
	if hasDefaults {
		for k, v := range defaults.Force {
			common[k] = v
		}
	}
	return common, nil
}

func defaultsTemperature(d types.ModelDefaults, ok bool) any {
	if ok && d.Temperature != nil {
		return *d.Temperature
	}
	return nil
}
func defaultsTopP(d types.ModelDefaults, ok bool) any {
	if ok && d.TopP != nil {
		return *d.TopP
	}
	return nil
}
func defaultsStream(d types.ModelDefaults, ok bool) any {
	if ok && d.Stream != nil {
		return *d.Stream
	}
	return nil
}

func firstFloat(values ...any) float64 {
	for _, v := range values {
		if f, ok := asFloat64(v); ok {
			return f
		}
	}
	return 0
}

func firstBool(values ...any) bool {
	for _, v := range values {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

func asFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Retry helpers
// ---------------------------------------------------------------------------

func isGatewayStatus(status int) bool {
	return status == 502 || status == 503 || status == 504
}

// GetRetryDelay mirrors getRetryDelay: base 1000ms (5000ms for gateway
// errors), exponential backoff, jitter up to 500ms, then minRetryDelayMs.
func GetRetryDelay(attempt int, status int, minRetryDelayMs float64) float64 {
	baseDelay := float64(RetryBaseDelayMs)
	if isGatewayStatus(status) {
		baseDelay = float64(RetryBaseDelayMsGateway)
	}
	delay := baseDelay*math.Pow(2, float64(attempt-1)) + mrand.Float64()*JitterMaxMs
	if delay < minRetryDelayMs {
		return minRetryDelayMs
	}
	return delay
}

// GetRetryDelayWithConfig mirrors getRetryDelayWithConfig, adding an optional
// maximum delay and using minRetryDelayMs for 429s.
func GetRetryDelayWithConfig(attempt int, cfg *types.RateLimitConfig, status int) float64 {
	baseDelay := float64(RetryBaseDelayMs)
	if status == 429 && cfg != nil && cfg.MinRetryDelayMs > 0 {
		baseDelay = float64(cfg.MinRetryDelayMs)
	} else if isGatewayStatus(status) {
		baseDelay = float64(RetryBaseDelayMsGateway)
	}
	delay := baseDelay*math.Pow(2, float64(attempt-1)) + mrand.Float64()*JitterMaxMs
	if cfg != nil && cfg.MaxRetryDelayMs > 0 && delay > float64(cfg.MaxRetryDelayMs) {
		delay = float64(cfg.MaxRetryDelayMs)
	}
	return delay
}

// IsNetworkError mirrors isNetworkError: matches a set of network-failure
// substrings in the error text (Go's *url.Error message contains them).
func IsNetworkError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"network", "fetch failed", "failed to fetch", "connection lost",
		"econnreset", "etimedout", "socket hang up", "aborted",
		"internal error", "dns", "dns lookup failed",
		"name or service not known", "failed to resolve",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// SleepWithContext waits for ms milliseconds but aborts immediately when the
// caller's context is cancelled.
func SleepWithContext(ctx context.Context, ms float64) error {
	if ms <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(time.Duration(ms * float64(time.Millisecond)))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ExecuteWithRetry mirrors the executeWithRetry helper duplicated in the
// NVIDIA and OpenRouter providers. The rate gate is acquired by the caller
// OUTSIDE of this loop, exactly as in the TypeScript code.
func ExecuteWithRetry[T any](
	ctx context.Context,
	requestID string,
	op func() (T, error),
	isRetryable func(*apierror.Error) bool,
	rateCfg *types.RateLimitConfig,
) (T, error) {
	var zero T
	var last *apierror.Error
	for attempt := 1; attempt <= RetryMaxAttempts; attempt++ {
		result, err := op()
		if err == nil {
			return result, nil
		}
		pe, ok := apierror.As(err)
		if !ok {
			if !IsNetworkError(err) {
				return zero, err
			}
			pe = apierror.New(
				"Network error: "+err.Error(), 504,
				"upstream_network_error", "Network connection lost. Retrying the request.", nil,
			)
		}
		last = pe
		if !isRetryable(pe) {
			return zero, err
		}
		if attempt == RetryMaxAttempts {
			logger.Warn("[%s] Max retry attempts reached, propagating error", requestID)
			return zero, pe
		}

		delay := retryDelayFor(pe, attempt, rateCfg)
		if trace := tracing.FromContext(ctx); trace != nil {
			trace.SetRetryDelay(attempt, delay)
		}
		logger.Info("[%s] Retrying after %.0fms (attempt %d/%d)", requestID, delay, attempt, RetryMaxAttempts)
		if err := SleepWithContext(ctx, delay); err != nil {
			return zero, err
		}
	}
	if last != nil {
		return zero, last
	}
	return zero, errors.New("Unknown error during retry")
}

func retryDelayFor(pe *apierror.Error, attempt int, cfg *types.RateLimitConfig) float64 {
	if pe.Status == 429 {
		if ra := strings.TrimSpace(pe.ResponseHeaders["Retry-After"]); ra != "" {
			if ms, ok := utils.ParseRetryAfterMs(ra); ok {
				return float64(ms)
			}
		}
	}
	configured := &types.RateLimitConfig{}
	if cfg != nil {
		configured.MaxRetryDelayMs = cfg.MaxRetryDelayMs
	}
	// A real 429 applies the same minimum delay that getRetryDelay receives
	// from getRateLimitDelayMs in the TypeScript provider (600s by default).
	if pe.Status == 429 {
		configured.MinRetryDelayMs = int(rateLimitDelayMs(cfg))
	}
	return GetRetryDelayWithConfig(attempt, configured, pe.Status)
}

func rateLimitDelayMs(cfg *types.RateLimitConfig) float64 {
	if cfg != nil && cfg.RateLimitDelayMs > 0 {
		return float64(cfg.RateLimitDelayMs)
	}
	return float64(DefaultRateLimitDelayMs)
}

// ---------------------------------------------------------------------------
// HTTP helpers
// ---------------------------------------------------------------------------

// timeoutScope reproduces createAbortTimeout: a timer aborts an in-flight
// request after responseTimeoutMs, but clear() stops it once headers arrive
// so streaming bodies are not cut off.
type timeoutScope struct {
	ctx    context.Context
	timer  *time.Timer
	cancel context.CancelFunc
}

func (p *BaseProvider) beginTimeout(ctx context.Context, requestID string) *timeoutScope {
	c, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(ResponseTimeout, func() {
		logger.Warn("[%s] Timeout reached — aborting request", requestID)
		cancel()
	})
	return &timeoutScope{ctx: c, timer: timer, cancel: cancel}
}

func (s *timeoutScope) clear() { s.timer.Stop() }

func (s *timeoutScope) close() {
	s.timer.Stop()
	s.cancel()
}

func (p *BaseProvider) newRequest(ctx context.Context, uri string, payload types.Payload, headers map[string]string) (*http.Request, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// Join the caller's W3C trace: forward traceparent (proxy span as
	// parent) and tracestate upstream. Absent when the caller sent none.
	if tr := tracing.FromContext(ctx); tr != nil {
		for k, v := range tr.UpstreamHeaders() {
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

// ReadErrorBody reads a bounded upstream error body, returning parsed JSON or
// the raw text (and "<empty>" for an empty body), like the TS helper.
func (p *BaseProvider) ReadErrorBody(resp *http.Response) any {
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxUpstreamErrorBodyBytes))
	_ = resp.Body.Close()
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return "<empty>"
	}
	var parsed any
	if err := json.Unmarshal(data, &parsed); err == nil {
		return parsed
	}
	return string(data)
}

// CreateUpstreamError mirrors createUpstreamError, including the friendly
// "context length" wording and the default Retry-After of 60 seconds.
func (p *BaseProvider) CreateUpstreamError(resp *http.Response, errorBody any, providerName string) *apierror.Error {
	retryAfter := resp.Header.Get("Retry-After")
	if retryAfter == "" {
		retryAfter = "60"
	}
	upstreamMessage := extractUpstreamMessage(errorBody)

	if resp.StatusCode == 429 {
		return apierror.New(
			fmt.Sprintf("%s API rate limited the request: %s", providerName, jsonString(errorBody)),
			429, "upstream_rate_limited",
			fmt.Sprintf("%s rate limit reached. Wait a bit before retrying. Retry after %s seconds.", providerName, retryAfter),
			map[string]string{"Retry-After": retryAfter},
		)
	}

	publicMessage := fmt.Sprintf("%s returned error %d.", providerName, resp.StatusCode)
	if upstreamMessage != "" {
		if strings.Contains(upstreamMessage, "is longer than the model's context length") {
			publicMessage = fmt.Sprintf("Request too long: %s. Reduce the number of tokens in your request.", upstreamMessage)
		} else {
			publicMessage = fmt.Sprintf("%s returned error %d: %s", providerName, resp.StatusCode, upstreamMessage)
		}
	}
	return apierror.New(
		fmt.Sprintf("%s API returned %d: %s", providerName, resp.StatusCode, jsonString(errorBody)),
		resp.StatusCode, "upstream_error", publicMessage,
		map[string]string{"Retry-After": retryAfter},
	)
}

func extractUpstreamMessage(body any) string {
	obj, ok := body.(map[string]any)
	if !ok {
		return ""
	}
	if inner, ok := obj["error"].(map[string]any); ok {
		if msg, ok := inner["message"].(string); ok {
			return msg
		}
	}
	if msg, ok := obj["message"].(string); ok {
		return msg
	}
	return ""
}

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func newRequestID() string {
	b := make([]byte, 4)
	if _, err := crand.Read(b); err == nil {
		return hex.EncodeToString(b)
	}
	return fmt.Sprintf("%08x", time.Now().UnixNano())
}

// ---------------------------------------------------------------------------
// Rate-limit header normalization (shared by NVIDIA and OpenRouter)
// ---------------------------------------------------------------------------

func getRetryAfterSeconds(provider string) string {
	return strconv.FormatInt(int64(math.Ceil(float64(rateLimitDelayMs(providerConfigRateLimit(provider)))/1000)), 10)
}

func providerConfigRateLimit(provider string) *types.RateLimitConfig {
	if cfg, ok := config.ProviderConfigs[provider]; ok {
		return cfg.RateLimit
	}
	return nil
}

// NormalizeRetryAfterSeconds converts numeric seconds or an HTTP date into
// whole seconds, falling back to the provider's configured delay.
func NormalizeRetryAfterSeconds(retryAfter, provider string) string {
	if retryAfter == "" {
		return getRetryAfterSeconds(provider)
	}
	ms, ok := utils.ParseRetryAfterMs(retryAfter)
	if !ok {
		return retryAfter
	}
	return strconv.FormatInt(int64(math.Ceil(float64(ms)/1000)), 10)
}

// WithRateLimitHeaders enriches a 429 error with the rate-limit header set
// expected by clients, mirroring withRateLimitHeaders in both providers.
func WithRateLimitHeaders(e *apierror.Error, provider string) *apierror.Error {
	if e == nil || e.Status != 429 {
		return e
	}
	rt := e.ResponseHeaders["Retry-After"]
	if rt == "" {
		rt = e.ResponseHeaders["retry-after"]
	}
	if rt == "" {
		return e
	}
	retryAfter := NormalizeRetryAfterSeconds(rt, provider)
	if retryAfter == "" {
		return e
	}
	seconds, _ := strconv.ParseFloat(retryAfter, 64)
	resetAt := time.Now().Unix() + int64(seconds)

	headers := make(map[string]string, len(e.ResponseHeaders)+6)
	for k, v := range e.ResponseHeaders {
		headers[k] = v
	}
	headers["Retry-After"] = retryAfter
	headers["RateLimit-Reset"] = strconv.FormatInt(resetAt, 10)
	headers["X-RateLimit-Remaining"] = "0"
	headers["X-RateLimit-Reset"] = strconv.FormatInt(resetAt, 10)
	headers["X-RateLimit-Delay-Ms"] = strconv.FormatInt(int64(seconds*1000), 10)
	if cfg, ok := config.ProviderConfigs[provider]; ok && cfg.RateLimit != nil && cfg.RateLimit.RequestsPerMinute > 0 {
		headers["X-RateLimit-Limit"] = strconv.Itoa(cfg.RateLimit.RequestsPerMinute)
	}
	e.ResponseHeaders = headers
	return e
}
