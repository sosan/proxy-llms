// Package types contains the shared data contracts of the Go port.
package types

// Config mirrors the Cloudflare Worker bindings (environment variables) used
// by the TypeScript implementation.
type Config struct {
	NVIDIAAPIKey      string
	NVIDIABaseURL     string
	OpenRouterAPIKey  string
	OpenRouterBaseURL string
	LMStudioBaseURL   string
	LlamaCppBaseURL   string
	OllamaBaseURL     string

	AnthropicOpusModel    string
	AnthropicSonnetModel  string
	AnthropicHaikuModel   string
	AnthropicDefaultModel string

	Debug                  bool
	LogPayload             bool
	LogMetrics             bool
	NVMaxRequestsPerMinute string
	NIMCircuitTTLms        int64
	NIMStreamIdleTimeoutMs int64
	NIMSlotDelayMs         int
	NIMMaxQueueDelayMs     int
	NIMMaxConcurrent       int
	NIMMaxContextTokens    int

	RTKEnabled         bool
	CavemanEnabled     bool
	CavemanLevel       string
	CompressionEnabled bool
	// IdempotencyEnabled (default true) activates Idempotency-Key handling on
	// the chat endpoints. ResponseCacheEnabled (default false) caches
	// non-streaming responses by exact body hash. PromptCachingEnabled
	// (default true) injects Anthropic cache_control breakpoints.
	IdempotencyEnabled   bool
	ResponseCacheEnabled bool
	PromptCachingEnabled bool

	AnalyticsAccountID string
	AnalyticsAPIToken  string
	MetricsToken       string
	ProxyAPIKey        string

	GinapseEnabled    bool
	GinapseBindingURL string
	GinapseLocalURL   string
	// GinapseMode selects the RPC surface: "worker" (default) uses the
	// Cloudflare Worker's /internal/* routes, "go-serve" uses the Go binary's
	// /api/* REST routes.
	GinapseMode                 string
	GinapseInternalHMAC         string
	GinapseInternalHMACPrevious string
	GinapsePublicHost           string
	GinapseToken                string
	Port                        string
	// Host is the bind address; empty means 127.0.0.1 (loopback only).
	Host string

	LogDir        string
	LogMaxBytes   int64
	LogMaxBackups int
	DuckDBPath    string

	// VirtualKeys are additional API keys accepted on the /:token/v1/...
	// routes, parsed from the VIRTUAL_KEYS JSON env var. The master
	// ProxyAPIKey is always accepted and is not rate limited per key.
	VirtualKeys []VirtualKey
	// ModelPrices maps a resolved model ID (or provider-prefixed alias) to
	// its USD price per 1M tokens, parsed from the MODEL_PRICES JSON env var.
	ModelPrices map[string]ModelPrice
}

// VirtualKey is one entry of the VIRTUAL_KEYS JSON array.
type VirtualKey struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// RequestsPerMinute is the per-key sliding-window ceiling; 0 = unlimited.
	RequestsPerMinute int `json:"rpm"`
	// Models optionally restricts which model prefixes this key may call.
	Models []string `json:"models,omitempty"`
}

// ModelPrice is the USD cost per 1M tokens for one model.
type ModelPrice struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
}

// MessageContentPart is a single part of a multimodal chat message.
type MessageContentPart struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	ImageURL  *ImageURL      `json:"image_url,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Input     map[string]any `json:"input,omitempty"`
	ToolUseID string         `json:"tool_use_id,omitempty"`
}

// ImageURL holds an image URL reference.
type ImageURL struct {
	URL string `json:"url"`
}

// ChatMessage is an OpenAI-compatible chat message.
type ChatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// Payload is the generic request body. Unknown fields are preserved so that
// provider-specific passthrough fields (tools, response_format, ...) survive.
type Payload map[string]any

// Model returns the value of the "model" field, if present.
func (p Payload) Model() string {
	if p == nil {
		return ""
	}
	s, _ := p["model"].(string)
	return s
}

// SetModel sets the "model" field.
func (p Payload) SetModel(v string) {
	p["model"] = v
}

// ModelList returns the "model" field as an ordered candidate list. A string
// yields one candidate; an array of strings yields all of them (fallback
// chain). Anything else yields nil.
func (p Payload) ModelList() []string {
	if p == nil {
		return nil
	}
	switch v := p["model"].(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Stream reports whether the request asks for an SSE stream.
func (p Payload) Stream() bool {
	v, _ := p["stream"].(bool)
	return v
}

// Messages returns the messages array as a slice of raw values.
func (p Payload) Messages() []any {
	if p == nil {
		return nil
	}
	a, _ := p["messages"].([]any)
	return a
}

// MaxTokens returns the numeric max_tokens field when present.
func (p Payload) MaxTokens() (float64, bool) {
	v, ok := p["max_tokens"].(float64)
	return v, ok
}

// Clone returns a shallow copy of the payload.
func (p Payload) Clone() Payload {
	out := make(Payload, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

// APIResponse is the standard response envelope.
type APIResponse struct {
	Success   bool   `json:"success"`
	Data      any    `json:"data"`
	Error     any    `json:"error"`
	Timestamp string `json:"timestamp"`
}

// ProcessState is the state of an async /api/process job.
type ProcessState struct {
	Status      string  `json:"status"`
	Data        Payload `json:"data,omitempty"`
	Result      any     `json:"result,omitempty"`
	Error       string  `json:"error,omitempty"`
	StartTime   int64   `json:"startTime,omitempty"`
	CompletedAt int64   `json:"completedAt,omitempty"`
	FailedAt    int64   `json:"failedAt,omitempty"`
	Progress    float64 `json:"progress"`
}

// RateLimitConfig configures the in-memory rate limiter.
type RateLimitConfig struct {
	RequestsPerMinute int
	MinRetryDelayMs   int
	MaxRetryDelayMs   int
	RateLimitDelayMs  int
	MaxQueueDelayMs   int
	JitterMs          int
	CircuitBreakerTTL int
	MaxConcurrent     int
}

// RetryStrategy configures retry backoff.
type RetryStrategy struct {
	BaseDelayMs       int
	BackoffMultiplier int
	MaxDelayMs        int
	RateLimitRPM      int
}

// ProviderConfig describes an upstream provider.
type ProviderConfig struct {
	Endpoint            string
	AlterEndpoint       string
	Models              map[string]string
	ModelOrder          []string
	SupportsToolCalling bool
	RateLimit           *RateLimitConfig
	RetryStrategy       *RetryStrategy
}

// ModelDefaults holds per-model defaults and overrides.
type ModelDefaults struct {
	Endpoint            string
	Temperature         *float64
	TopP                *float64
	MaxTokens           *float64
	MaxTokensCap        float64
	Stream              *bool
	Extra               map[string]any
	SupportsToolCalling *bool
	Format              string
	FrequencyPenalty    *float64
	LogitBias           map[string]float64
	PresencePenalty     *float64
	RepetitionPenalty   *float64
	ResponseFormat      map[string]any
	Seed                *float64
	Stop                []string
	StructuredOutputs   *bool
	Tools               []any
	TopK                *float64
	// Force is applied last, after client passthrough fields. Use it for
	// sampling settings that must not be overridden by the caller.
	Force map[string]any
}

// RequestMetrics is one collected request record.
type RequestMetrics struct {
	RequestID          string
	Model              string
	Provider           string
	IsStream           bool
	UpstreamLatencyMs  float64
	TotalProxyMs       float64
	TTFTMs             float64
	GenerationTimeMs   float64
	UpstreamStatus     int
	Timestamp          int64
	PromptTokens       float64
	CompletionTokens   float64
	TotalTokens        float64
	TokensPerSecond    float64
	FinishReason       string
	MaxTokensRequested float64
	ErrorType          string
	ErrorMessage       string

	// Stream diagnostics (persisted in DuckDB) — useful for distinguishing a
	// slow model from an upstream that answered 200 but emitted no data.
	Chunks            int
	Chars             int
	Retries           int
	FirstContentMs    float64
	MaxGapMs          float64
	UpstreamMs        float64
	EOFKind           string
	UpstreamRequestID string

	// Cost tracking and gateway metadata (persisted in DuckDB).
	CostUSD  float64 // USD charged for this request, from ModelPrices
	Attempts int     // upstream candidates tried (fallback chain length used)
	APIKey   string  // virtual key name that made the request ("master" or unset)
}
