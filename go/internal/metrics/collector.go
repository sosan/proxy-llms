package metrics

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/types"
)

// ErrorInfo mirrors the optional error object passed to the TS collectors.
type ErrorInfo struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Collector tracks the timing/usage of one request. Its SSE helpers mirror the
// TransformStream in metrics-collector.ts; the Go controller feeds complete
// lines to ProcessSSELine and finishes the stream with Flush.
type Collector struct {
	store              *Store
	cfg                types.Config
	requestID          string
	model              string
	provider           string
	isStream           bool
	maxTokensRequested float64

	startTime           time.Time
	upstreamStatus      int
	firstChunkTime      time.Time
	firstContentTime    time.Time
	lastContentTime     time.Time
	maxGapMs            float64
	upstreamStartTime   time.Time
	retries             int
	eofKind             string
	upstreamRequestID   string
	generationStartTime time.Time
	generationEndTime   time.Time
	chunkCount          int
	totalChars          int
	usage               map[string]float64
	finishReason        string
	attempts            int
	apiKey              string
	pendingLine         string
	streamDone          bool
	streamError         *ErrorInfo
	trace               *tracing.Request

	// OnMetrics, when set, receives every recorded metric (for the TUI/debug
	// endpoint "last request" panel).
	OnMetrics func(types.RequestMetrics)
	OnTrace   func(tracing.Record)
}

// NewCollector starts timing a request. maxTokens is the optional max_tokens
// requested by the client (0 when absent).
// ID returns the request id this collector is tracking.
func (c *Collector) ID() string { return c.requestID }

func NewCollector(s *Store, cfg types.Config, requestID, model, provider string, isStream bool, maxTokens float64) *Collector {
	now := time.Now()
	return &Collector{
		store:              s,
		cfg:                cfg,
		requestID:          requestID,
		model:              model,
		provider:           provider,
		isStream:           isStream,
		maxTokensRequested: maxTokens,
		startTime:          now,
		trace:              tracing.New(requestID, model, provider, isStream),
	}
}

// Trace returns the request-scoped trace shared with the upstream provider.
func (c *Collector) Trace() *tracing.Request { return c.trace }

// ObserveInput records only tool-result IDs and names, never result content.
func (c *Collector) ObserveInput(payload map[string]any) {
	if c != nil && c.trace != nil {
		c.trace.ObserveInput(payload)
	}
}

// MarkFirstChunk records time-to-first-chunk and the start of generation.
// Repeated calls are no-ops.
func (c *Collector) MarkFirstChunk() {
	if c.firstChunkTime.IsZero() {
		now := time.Now()
		c.firstChunkTime = now
		c.generationStartTime = now
		logger.Debug("[stream] first SSE data chunk received (requestId=%s)", c.requestID)
	}
}

// MarkGenerationEnd records the end of generation. Repeated calls are no-ops.
func (c *Collector) MarkGenerationEnd() {
	if c.generationEndTime.IsZero() {
		c.generationEndTime = time.Now()
	}
}

// SetUpstreamStatus stores the HTTP status received from the upstream provider.
func (c *Collector) SetUpstreamStatus(status int) { c.upstreamStatus = status }

// AddChunk records one content delta and its character count. It also tracks
// when real content first arrived and the longest pause between deltas, which
// distinguishes a slow model from an upstream stream that produced nothing.
func (c *Collector) AddChunk(chars int) {
	now := time.Now()
	if c.firstContentTime.IsZero() {
		c.firstContentTime = now
	}
	if !c.lastContentTime.IsZero() {
		if gap := float64(now.Sub(c.lastContentTime).Milliseconds()); gap > c.maxGapMs {
			c.maxGapMs = gap
		}
	}
	c.lastContentTime = now
	c.chunkCount++
	c.totalChars += chars
}

// ContentChunks reports how many content deltas the stream actually carried.
func (c *Collector) ContentChunks() int { return c.chunkCount }

// ResetPending drops a partial SSE line left by a failed upstream attempt so
// the next attempt starts with a clean parser state.
func (c *Collector) ResetPending() {
	c.pendingLine = ""
	c.streamDone = false
}

// StreamErrorType reports the current stream error, if any.
func (c *Collector) StreamErrorType() string {
	if c.streamError == nil {
		return ""
	}
	return c.streamError.Type
}

// SetRetries records how many times an empty upstream stream was retried.
func (c *Collector) SetRetries(n int) { c.retries = n }

// SetEOFKind records how the upstream stream terminated.
func (c *Collector) SetEOFKind(kind string) { c.eofKind = kind }

// SetUpstreamRequestID records the upstream correlation header (never a secret).
func (c *Collector) SetUpstreamRequestID(id string) { c.upstreamRequestID = id }

// SetModelProvider retargets the collector when a fallback chain moves to
// another provider/model.
func (c *Collector) SetModelProvider(model, provider string) {
	c.model = model
	c.provider = provider
}

// SetAttempts records how many upstream candidates were tried.
func (c *Collector) SetAttempts(n int) { c.attempts = n }

// SetAPIKey records the virtual key name that made the request.
func (c *Collector) SetAPIKey(name string) { c.apiKey = name }

// applyGatewayFields fills the cost/key/attempts fields of a finished metric.
// Cost is USD per 1M tokens from cfg.ModelPrices, matched by resolved model ID
// first and by the provider-stripped ID second.
func (c *Collector) applyGatewayFields(m *types.RequestMetrics) {
	m.Attempts = c.attempts
	m.APIKey = c.apiKey
	price, ok := c.cfg.ModelPrices[m.Model]
	if !ok {
		if idx := strings.Index(m.Model, "/"); idx >= 0 {
			price, ok = c.cfg.ModelPrices[m.Model[idx+1:]]
		}
	}
	if ok {
		m.CostUSD = m.PromptTokens*price.Input/1e6 + m.CompletionTokens*price.Output/1e6
	}
}

// MarkUpstreamStart starts the upstream-stream clock; call it again after a retry.
func (c *Collector) MarkUpstreamStart() { c.upstreamStartTime = time.Now() }

// SetUsage stores real token usage extracted from the final SSE chunk.
func (c *Collector) SetUsage(usage map[string]float64) {
	if len(usage) == 0 {
		return
	}
	copied := make(map[string]float64, len(usage))
	for k, v := range usage {
		copied[k] = v
	}
	c.usage = copied
}

func elapsedMs(from, to time.Time) float64 {
	if to.Before(from) {
		return 0
	}
	return float64(to.Sub(from).Microseconds()) / 1000.0
}

func (c *Collector) calculateMetrics(status int, errInfo *ErrorInfo) types.RequestMetrics {
	now := time.Now()
	totalProxyMs := elapsedMs(c.startTime, now)
	upstreamLatencyMs := totalProxyMs
	if !c.firstChunkTime.IsZero() {
		upstreamLatencyMs = elapsedMs(c.startTime, c.firstChunkTime)
	}
	m := types.RequestMetrics{
		RequestID:          c.requestID,
		Model:              c.model,
		Provider:           c.provider,
		IsStream:           c.isStream,
		UpstreamLatencyMs:  upstreamLatencyMs,
		TotalProxyMs:       totalProxyMs,
		UpstreamStatus:     status,
		Timestamp:          now.UnixMilli(),
		MaxTokensRequested: c.maxTokensRequested,
		Chunks:             c.chunkCount,
		Chars:              c.totalChars,
		Retries:            c.retries,
		EOFKind:            c.eofKind,
		UpstreamRequestID:  c.upstreamRequestID,
	}
	if c.isStream {
		if !c.firstChunkTime.IsZero() {
			m.TTFTMs = elapsedMs(c.startTime, c.firstChunkTime)
		}
		if !c.firstContentTime.IsZero() {
			m.FirstContentMs = elapsedMs(c.startTime, c.firstContentTime)
		}
		if !c.upstreamStartTime.IsZero() {
			m.UpstreamMs = elapsedMs(c.upstreamStartTime, now)
		}
		m.MaxGapMs = c.maxGapMs
		if !c.generationStartTime.IsZero() && !c.generationEndTime.IsZero() {
			m.GenerationTimeMs = elapsedMs(c.generationStartTime, c.generationEndTime)
		}
	}
	if errInfo != nil {
		m.ErrorType = errInfo.Type
		m.ErrorMessage = errInfo.Message
	}
	return m
}

// RecordNonStreaming extracts usage and finish_reason from a buffered JSON
// response, then writes metrics.
func (c *Collector) RecordNonStreaming(status int, responseJSON any, errInfo *ErrorInfo) {
	m := c.calculateMetrics(status, errInfo)
	if root, ok := asMap(responseJSON); ok {
		c.observeNonStreamingToolCalls(root)
		if usage, ok := asMap(root["usage"]); ok {
			m.PromptTokens = asFloat(usage["prompt_tokens"])
			m.CompletionTokens = asFloat(usage["completion_tokens"])
			m.TotalTokens = asFloat(usage["total_tokens"])
			if m.CompletionTokens > 0 {
				duration := m.GenerationTimeMs
				if duration == 0 {
					duration = m.TotalProxyMs
				}
				if duration > 0 {
					m.TokensPerSecond = m.CompletionTokens / duration * 1000
				}
			}
		}
		if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
			if choice, ok := asMap(choices[0]); ok {
				if reason, ok := choice["finish_reason"].(string); ok {
					m.FinishReason = reason
				}
			}
		}
	}
	if c.trace != nil {
		c.trace.SetOutcome(status, m.FinishReason, m.ErrorType)
	}
	c.writeMetrics(m)
}

func (c *Collector) observeNonStreamingToolCalls(root map[string]any) {
	choices, _ := root["choices"].([]any)
	if len(choices) == 0 {
		return
	}
	choice, _ := asMap(choices[0])
	message, _ := asMap(choice["message"])
	calls, _ := message["tool_calls"].([]any)
	for i, raw := range calls {
		call, _ := asMap(raw)
		fn, _ := asMap(call["function"])
		id, _ := call["id"].(string)
		name, _ := fn["name"].(string)
		c.trace.AddToolCall(i, id, name)
	}
	// Anthropic-compatible non-streaming response shape.
	content, _ := message["content"].([]any)
	for i, raw := range content {
		block, _ := asMap(raw)
		if block == nil || block["type"] != "tool_use" {
			continue
		}
		id, _ := block["id"].(string)
		name, _ := block["name"].(string)
		c.trace.AddToolCall(i, id, name)
	}
}

// RecordStreaming uses usage from the last SSE chunk when available, otherwise
// it approximates completion tokens as floor(characters / 4).
func (c *Collector) RecordStreaming(status int, errInfo *ErrorInfo) {
	c.MarkGenerationEnd()
	m := c.calculateMetrics(status, errInfo)
	m.FinishReason = c.finishReason
	if c.trace != nil {
		errType := ""
		if errInfo != nil {
			errType = errInfo.Type
		}
		c.trace.SetOutcome(status, m.FinishReason, errType)
	}
	if c.usage != nil {
		m.PromptTokens = c.usage["prompt_tokens"]
		m.CompletionTokens = c.usage["completion_tokens"]
		m.TotalTokens = c.usage["total_tokens"]
		if m.CompletionTokens > 0 && m.GenerationTimeMs > 0 {
			m.TokensPerSecond = m.CompletionTokens / m.GenerationTimeMs * 1000
		}
	} else if c.totalChars > 0 {
		m.CompletionTokens = float64(c.totalChars / 4)
		if m.GenerationTimeMs > 0 {
			m.TokensPerSecond = m.CompletionTokens / m.GenerationTimeMs * 1000
		}
	}
	c.writeMetrics(m)
}

// ProcessSSELine accepts one SSE line (or a fragment of one). The controller
// passes each scanner line without its trailing newline, so a line is
// considered complete as soon as it holds a valid JSON data payload (or
// "[DONE]"); otherwise it is kept as pending until the rest arrives or Flush
// processes the remainder. Newline-terminated lines are always completed.
func (c *Collector) ProcessSSELine(line string) {
	trimmedLine := strings.TrimSpace(line)
	if trimmedLine == "event: message_stop" {
		c.streamDone = true
		c.MarkGenerationEnd()
	}
	if trimmedLine == "event: error" {
		c.streamError = &ErrorInfo{Type: "upstream_stream_error", Message: "Upstream emitted an SSE error event"}
	}
	c.pendingLine += line
	for {
		if idx := strings.IndexByte(c.pendingLine, '\n'); idx >= 0 {
			complete := c.pendingLine[:idx]
			c.pendingLine = c.pendingLine[idx+1:]
			c.processCompleteLine(complete)
			continue
		}
		break
	}

	trimmed := strings.TrimSpace(c.pendingLine)
	if trimmed == "" {
		c.pendingLine = ""
		return
	}
	if !strings.HasPrefix(trimmed, "data: ") {
		// Blank lines, comments and non-data SSE fields carry no metrics.
		c.pendingLine = ""
		return
	}
	data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data: "))
	if data == "[DONE]" || json.Valid([]byte(data)) {
		c.pendingLine = ""
		c.processCompleteLine(trimmed)
	}
	// Otherwise keep buffering: this is a partial SSE data line.
}

func (c *Collector) processCompleteLine(line string) {
	if !strings.HasPrefix(line, "data: ") {
		return
	}
	data := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
	if data == "[DONE]" {
		logger.Debug("[stream] [DONE] received (requestId=%s)", c.requestID)
		c.streamDone = true
		c.MarkGenerationEnd()
		return
	}
	var terminal struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(data), &terminal) == nil && terminal.Type == "message_stop" {
		c.streamDone = true
		c.MarkGenerationEnd()
	}
	if c.firstChunkTime.IsZero() {
		c.MarkFirstChunk()
	}
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content          any `json:"content"`
				ReasoningContent any `json:"reasoning_content"`
				ToolCalls        []struct {
					Index    *int   `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments any    `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason any `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]float64 `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return // TS ignores SSE JSON parse errors
	}
	var envelope map[string]any
	if json.Unmarshal([]byte(data), &envelope) == nil {
		if e, ok := asMap(envelope["error"]); ok {
			message, _ := e["message"].(string)
			kind, _ := e["type"].(string)
			if kind == "" {
				kind = "upstream_stream_error"
			}
			if message == "" {
				message = "Upstream emitted an SSE error"
			}
			c.streamError = &ErrorInfo{Type: kind, Message: message}
		}
	}
	if len(chunk.Choices) > 0 {
		delta := chunk.Choices[0].Delta
		if content, ok := delta.Content.(string); ok && content != "" {
			c.AddChunk(len(content))
		}
		// Tool-call deltas are generated tokens too: count the name and the
		// partial JSON arguments so a tool-only stream is not recorded as 0.
		for _, call := range delta.ToolCalls {
			index := 0
			if call.Index != nil {
				index = *call.Index
			} else if call.ID != "" {
				for _, r := range call.ID {
					index = index*31 + int(r)
				}
			}
			c.trace.AddToolCall(index, call.ID, call.Function.Name)
			if call.Function.Name != "" {
				c.AddChunk(len(call.Function.Name))
			}
			if args, ok := call.Function.Arguments.(string); ok && args != "" {
				c.AddChunk(len(args))
			}
		}
		if reasoning, ok := delta.ReasoningContent.(string); ok && reasoning != "" {
			c.AddChunk(len(reasoning))
		}
		if truthy(chunk.Choices[0].FinishReason) {
			c.MarkGenerationEnd()
			if reason, ok := chunk.Choices[0].FinishReason.(string); ok && reason != "" {
				c.finishReason = reason
				logger.Debug("[stream] finish_reason=%s (requestId=%s)", reason, c.requestID)
			}
			if len(chunk.Usage) > 0 {
				c.SetUsage(chunk.Usage)
			}
		}
	}
}

// Flush mirrors the TransformStream flush callback: it processes a trailing
// pendingLine, forces first-chunk/generation-end markers and records the final
// streaming metrics with the given upstream status.
func (c *Collector) Flush(status int) {
	if pending := strings.TrimSpace(c.pendingLine); pending != "" {
		c.processCompleteLine(pending)
	}
	c.pendingLine = ""
	if c.streamError != nil {
		c.RecordStreaming(status, c.streamError)
		return
	}
	if !c.streamDone {
		c.RecordStreaming(status, &ErrorInfo{Type: "incomplete_stream", Message: "Upstream stream ended without [DONE]"})
		return
	}
	c.MarkFirstChunk()
	c.MarkGenerationEnd()
	c.RecordStreaming(status, nil)
}

// SetStreamError marks a transport-level interruption after the SSE response
// has started; callers must report this to the client without replaying output.
func (c *Collector) SetStreamError(info *ErrorInfo) { c.streamError = info }

func (c *Collector) StreamFinished() bool { return c.streamDone }

func (c *Collector) writeMetrics(m types.RequestMetrics) {
	c.applyGatewayFields(&m)
	// One ordered line per request so the server log / TUI shows what happened,
	// comparable to the TS [METRICS] block: timing, tokens, finish reason.
	logger.Info("[metrics] id=%s model=%s provider=%s status=%d stream=%t max_tokens=%.0f ttft=%.0fms gen=%.0fms total=%.0fms prompt=%d completion=%d tok/s=%.2f finish=%s chunks=%d chars=%d first_content=%.0fms gap=%.0fms upstream=%.0fms retries=%d eof=%s upstream_id=%s cost=$%.6f key=%s attempts=%d%s",
		m.RequestID, m.Model, m.Provider, m.UpstreamStatus, m.IsStream, m.MaxTokensRequested,
		m.TTFTMs, m.GenerationTimeMs, m.TotalProxyMs,
		int(m.PromptTokens), int(m.CompletionTokens), m.TokensPerSecond,
		orDash(m.FinishReason), c.chunkCount, c.totalChars,
		m.FirstContentMs, m.MaxGapMs, m.UpstreamMs, m.Retries,
		orDash(m.EOFKind), orDash(m.UpstreamRequestID), m.CostUSD, orDash(m.APIKey), m.Attempts, errSuffix(m))
	// A missing finish_reason is worth warning about even when the stream
	// already carries an error (e.g. incomplete_stream): that is exactly the
	// case where the client received an injected error event instead of a
	// normal terminal chunk.
	if m.IsStream && m.FinishReason == "" {
		logger.Warn("[stream] id=%s ended without finish_reason (error=%s)", m.RequestID, orDash(m.ErrorType))
	}
	if c.OnMetrics != nil {
		c.OnMetrics(m)
	}
	if c.OnTrace != nil && c.trace != nil {
		c.OnTrace(c.trace.Snapshot())
	}
	// LOG_METRICS controls persistence only; the log line above is emitted
	// whenever INFO is enabled (DEBUG=true or the TUI history), as in the TS
	// [METRICS] block.
	if c.cfg.LogMetrics && c.store != nil {
		c.store.Write(m)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func errSuffix(m types.RequestMetrics) string {
	switch m.ErrorType {
	case "":
		return ""
	case "local_rate_limited":
		return " err=LOCAL_DENIAL(no request sent to NVIDIA API)"
	case "upstream_rate_limited":
		return " err=NVIDIA_API_429(denied by NVIDIA API)"
	default:
		return " err=" + m.ErrorType
	}
}

func truthy(v any) bool {
	switch value := v.(type) {
	case nil:
		return false
	case string:
		return value != ""
	case bool:
		return value
	case float64:
		return value != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}

func asMap(v any) (map[string]any, bool) {
	switch value := v.(type) {
	case map[string]any:
		return value, true
	case map[string]float64:
		out := make(map[string]any, len(value))
		for k, item := range value {
			out[k] = item
		}
		return out, true
	case map[string]string:
		out := make(map[string]any, len(value))
		for k, item := range value {
			out[k] = item
		}
		return out, true
	default:
		return nil, false
	}
}

func asFloat(v any) float64 {
	switch value := v.(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case json.Number:
		f, _ := value.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(value, 64)
		return f
	default:
		return 0
	}
}
