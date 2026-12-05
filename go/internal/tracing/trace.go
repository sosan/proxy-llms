// Package tracing captures safe request-to-upstream and tool-cycle metadata.
// It deliberately excludes prompts, tool arguments, credentials, and results.
package tracing

import (
	"context"
	"sort"
	"strconv"
	"sync"
	"time"
)

type ToolRef struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type AttemptRecord struct {
	Number       int               `json:"number"`
	StartedAtMs  int64             `json:"startedAtMs"`
	DurationMs   float64           `json:"durationMs"`
	Status       int               `json:"status,omitempty"`
	Error        string            `json:"error,omitempty"`
	RetryDelayMs float64           `json:"retryDelayMs,omitempty"`
	Diagnostics  map[string]string `json:"diagnostics,omitempty"`
}

type Record struct {
	RequestID       string          `json:"requestId"`
	ParentRequestID string          `json:"parentRequestId,omitempty"`
	TraceID         string          `json:"traceId,omitempty"`
	SpanID          string          `json:"spanId,omitempty"`
	Model           string          `json:"model"`
	Provider        string          `json:"provider"`
	TimestampMs     int64           `json:"timestampMs"`
	DurationMs      float64         `json:"durationMs"`
	Status          int             `json:"status"`
	Streaming       bool            `json:"streaming"`
	FinishReason    string          `json:"finishReason,omitempty"`
	Error           string          `json:"error,omitempty"`
	InputToolResult []ToolRef       `json:"inputToolResults,omitempty"`
	OutputToolCall  []ToolRef       `json:"outputToolCalls,omitempty"`
	Attempts        []AttemptRecord `json:"attempts,omitempty"`
	Slots           SlotCounts      `json:"slots"`
}

type SlotCounts struct {
	Request    int `json:"request"`
	ToolResult int `json:"tool_result"`
	ToolCall   int `json:"tool_call"`
}

// Request is a concurrency-safe trace builder shared by the HTTP handler,
// collector, and provider retry loop.
type Request struct {
	mu            sync.Mutex
	requestID     string
	trace         *TraceContext
	model         string
	provider      string
	startedAt     time.Time
	streaming     bool
	inputResults  []ToolRef
	outputCalls   map[string]ToolRef
	attempts      map[int]AttemptRecord
	attemptStarts map[int]time.Time
	finishReason  string
	error         string
	status        int
}

type contextKey struct{}

func New(requestID, model, provider string, streaming bool) *Request {
	return &Request{
		requestID: requestID, model: model, provider: provider,
		startedAt: time.Now(), streaming: streaming,
		inputResults: make([]ToolRef, 0), outputCalls: make(map[string]ToolRef),
		attempts: make(map[int]AttemptRecord), attemptStarts: make(map[int]time.Time),
	}
}

func WithRequest(ctx context.Context, request *Request) context.Context {
	return context.WithValue(ctx, contextKey{}, request)
}

func FromContext(ctx context.Context) *Request {
	if ctx == nil {
		return nil
	}
	request, _ := ctx.Value(contextKey{}).(*Request)
	return request
}

func RequestID(ctx context.Context, fallback string) string {
	if request := FromContext(ctx); request != nil {
		return request.requestID
	}
	return fallback
}

// SetTraceContext attaches the caller's W3C trace context to this request.
func (r *Request) SetTraceContext(tc *TraceContext) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.trace = tc
	r.mu.Unlock()
}

// TraceContext returns the attached W3C trace context, or nil.
func (r *Request) TraceContext() *TraceContext {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trace
}

// UpstreamHeaders returns the W3C headers to forward to the upstream
// provider, or nil when the caller sent no valid traceparent.
func (r *Request) UpstreamHeaders() map[string]string {
	if tc := r.TraceContext(); tc != nil {
		return tc.UpstreamHeaders()
	}
	return nil
}

func (r *Request) ObserveInput(payload map[string]any) {
	if r == nil {
		return
	}
	messages, _ := payload["messages"].([]any)
	lastAssistant := -1
	toolNames := make(map[string]string)
	for i, raw := range messages {
		message, _ := raw.(map[string]any)
		if message == nil {
			continue
		}
		role, _ := message["role"].(string)
		if role == "assistant" {
			lastAssistant = i
			calls, _ := message["tool_calls"].([]any)
			for _, rawCall := range calls {
				call, _ := rawCall.(map[string]any)
				fn, _ := call["function"].(map[string]any)
				id, _ := call["id"].(string)
				name, _ := fn["name"].(string)
				toolNames[id] = name
			}
		}
	}
	for _, raw := range messages[max(0, lastAssistant+1):] {
		message, _ := raw.(map[string]any)
		if message == nil {
			continue
		}
		role, _ := message["role"].(string)
		if role == "tool" {
			if _, ok := message["content"].(string); ok {
				id, _ := message["tool_call_id"].(string)
				name, _ := message["name"].(string)
				if name == "" {
					name = toolNames[id]
				}
				r.AddToolResult(id, name)
			}
		}
		blocks, _ := message["content"].([]any)
		for _, rawBlock := range blocks {
			block, _ := rawBlock.(map[string]any)
			if block == nil || (block["type"] != "tool_result" && block["type"] != "function_call_output") {
				continue
			}
			id, _ := block["tool_use_id"].(string)
			if id == "" {
				id, _ = block["call_id"].(string)
			}
			r.AddToolResult(id, toolNames[id])
		}
	}
}

func (r *Request) AddToolResult(id, name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inputResults = append(r.inputResults, ToolRef{ID: id, Name: name})
}

func (r *Request) AddToolCall(index int, id, name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := "index-" + strconv.Itoa(index)
	call := r.outputCalls[key]
	if id != "" {
		call.ID = id
	}
	if name != "" {
		call.Name = name
	}
	r.outputCalls[key] = call
}

func (r *Request) AttemptStarted(number int) {
	if r == nil || number < 1 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.attemptStarts[number] = now
	r.attempts[number] = AttemptRecord{Number: number, StartedAtMs: now.UnixMilli()}
}

func (r *Request) AttemptFinished(number, status int, err string, diagnostics map[string]string) {
	if r == nil || number < 1 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.attempts[number]
	item.Number = number
	item.Status = status
	item.Error = err
	if len(diagnostics) > 0 {
		item.Diagnostics = make(map[string]string, len(diagnostics))
		for key, value := range diagnostics {
			item.Diagnostics[key] = value
		}
	}
	if started := r.attemptStarts[number]; !started.IsZero() {
		item.StartedAtMs = started.UnixMilli()
		item.DurationMs = float64(time.Since(started).Microseconds()) / 1000
	}
	r.attempts[number] = item
}

func (r *Request) SetRetryDelay(number int, delayMs float64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.attempts[number]
	item.Number = number
	item.RetryDelayMs = delayMs
	r.attempts[number] = item
}

func (r *Request) SetOutcome(status int, finish, err string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.status, r.finishReason, r.error = status, finish, err
	r.mu.Unlock()
}

func (r *Request) Snapshot() Record {
	if r == nil {
		return Record{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	results := append([]ToolRef(nil), r.inputResults...)
	calls := make([]ToolRef, 0, len(r.outputCalls))
	for _, item := range r.outputCalls {
		calls = append(calls, item)
	}
	byID := func(items []ToolRef) {
		sort.Slice(items, func(i, j int) bool {
			if items[i].Name == items[j].Name {
				return items[i].ID < items[j].ID
			}
			return items[i].Name < items[j].Name
		})
	}
	byID(results)
	byID(calls)
	attempts := make([]AttemptRecord, 0, len(r.attempts))
	for _, item := range r.attempts {
		attempts = append(attempts, item)
	}
	sort.Slice(attempts, func(i, j int) bool { return attempts[i].Number < attempts[j].Number })
	rec := Record{
		RequestID: r.requestID, Model: r.model, Provider: r.provider,
		TimestampMs: r.startedAt.UnixMilli(), DurationMs: float64(now.Sub(r.startedAt).Microseconds()) / 1000,
		Status: r.status, Streaming: r.streaming, FinishReason: r.finishReason, Error: r.error,
		InputToolResult: results, OutputToolCall: calls, Attempts: attempts,
		Slots: SlotCounts{Request: 1, ToolResult: len(results), ToolCall: len(calls)},
	}
	if r.trace != nil {
		rec.TraceID = r.trace.TraceID
		rec.SpanID = r.trace.SpanID
	}
	return rec
}
