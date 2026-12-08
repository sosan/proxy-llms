// Package controllers contains the HTTP handlers of the proxy. Each handler
// owns request processing and response construction, mirroring src/controllers.
package controllers

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"proxy-llms-go/internal/compress"
	"proxy-llms-go/internal/embeddings"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/middleware"
	"proxy-llms-go/internal/processor"
	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/storage"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// App holds the shared runtime dependencies (the in-memory replacements for
// the Cloudflare bindings).
type App struct {
	Cfg           types.Config
	Store         *metrics.Store
	Limiter       *ratelimit.Limiter
	Proc          *processor.Manager
	DB            *storage.DB
	embedBatch    *embeddings.Batcher
	catalogMu     sync.Mutex
	catalogs      map[string]catalogEntry
	compressStore *compress.CcrStore
	replay        *ReplayStore
	// vkWindows holds the per-virtual-key sliding windows (name → window).
	vkMu      sync.Mutex
	vkWindows map[string]*keyWindow
	// lastContext is the token estimate of the most recent request, shown by
	// /debug/slots and the TUI.
	lastContext atomic.Pointer[utils.ContextEstimate]
	// lastMetrics is the recorded metrics of the most recent request, shown
	// by /debug/slots and the TUI for performance comparison.
	lastMetrics atomic.Pointer[types.RequestMetrics]
	// ginapseHealth holds the last heartbeat result against the ginapse
	// server, shown by /debug/slots and the TUI.
	ginapseHealth atomic.Pointer[GinapseHealth]
	hbStop        chan struct{}
	traceMu       sync.RWMutex
	traces        []tracing.Record
}

// trackMetrics records the latest request metrics for /debug/slots and the TUI.
func (a *App) trackMetrics(m types.RequestMetrics) { a.lastMetrics.Store(&m) }

// LastMetrics returns the metrics of the most recent request, or nil.
func (a *App) LastMetrics() *types.RequestMetrics { return a.lastMetrics.Load() }

func (a *App) recordTrace(trace tracing.Record) {
	if trace.RequestID == "" {
		return
	}
	a.traceMu.Lock()
	for i := len(a.traces) - 1; i >= 0 && trace.ParentRequestID == ""; i-- {
		if tracesShareToolCall(a.traces[i], trace) {
			trace.ParentRequestID = a.traces[i].RequestID
		}
	}
	a.traces = append(a.traces, trace)
	// A client can submit a tool result before the parent stream has fully
	// flushed its [DONE] marker. Back-link those child prompts when the parent
	// trace arrives a moment later.
	for i := range a.traces {
		if a.traces[i].RequestID == trace.RequestID || a.traces[i].ParentRequestID != "" {
			continue
		}
		if tracesShareToolCall(trace, a.traces[i]) {
			a.traces[i].ParentRequestID = trace.RequestID
			if a.DB != nil {
				if err := a.DB.InsertTrace(a.traces[i]); err != nil {
					logger.Error("[trace] could not update parent link requestId=%s: %v", a.traces[i].RequestID, err)
				}
			}
		}
	}
	if a.DB != nil {
		if err := a.DB.InsertTrace(trace); err != nil {
			logger.Error("[trace] could not persist requestId=%s: %v", trace.RequestID, err)
		}
	}
	if len(a.traces) > 1000 {
		copy(a.traces, a.traces[len(a.traces)-1000:])
		a.traces = a.traces[:1000]
	}
	a.traceMu.Unlock()
	logger.Info("[trace] prompt=%s parent=%s provider=%s model=%s status=%d attempts=%d slots=request:%d,tool_result:%d,tool_call:%d finish=%s error=%s",
		trace.RequestID, trace.ParentRequestID, trace.Provider, trace.Model, trace.Status, len(trace.Attempts),
		trace.Slots.Request, trace.Slots.ToolResult, trace.Slots.ToolCall,
		trace.FinishReason, trace.Error)
}

func tracesShareToolCall(parent, child tracing.Record) bool {
	for _, result := range child.InputToolResult {
		if result.ID == "" {
			continue
		}
		for _, call := range parent.OutputToolCall {
			if call.ID == result.ID {
				return true
			}
		}
	}
	return false
}

func (a *App) RecentTraces(limit int) []tracing.Record {
	if a == nil || limit <= 0 {
		return []tracing.Record{}
	}
	a.traceMu.RLock()
	defer a.traceMu.RUnlock()
	start := len(a.traces) - limit
	if start < 0 {
		start = 0
	}
	out := append([]tracing.Record(nil), a.traces[start:]...)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// New builds an App from configuration.
func New(cfg types.Config) *App {
	app, err := newApp(cfg, nil)
	if err != nil {
		panic(err)
	}
	return app
}

// NewPersistent opens DuckDB, restores metrics and rate-limit state, and then
// creates the runtime. Startup fails closed if durable state cannot be read.
func NewPersistent(cfg types.Config) (*App, error) {
	db, err := storage.Open(cfg.DuckDBPath)
	if err != nil {
		return nil, err
	}
	app, err := newApp(cfg, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	logger.Notice("DuckDB persistence ready path=%s", db.Path())
	return app, nil
}

func newApp(cfg types.Config, db *storage.DB) (*App, error) {
	logger.Configure(cfg.Debug, cfg.LogPayload, cfg.LogMetrics)
	store, err := metrics.NewStoreWithDB(db)
	if err != nil {
		return nil, fmt.Errorf("load metrics from DuckDB: %w", err)
	}
	limiter, err := ratelimit.NewWithDB(cfg, db)
	if err != nil {
		return nil, err
	}
	app := &App{Cfg: cfg, Store: store, Limiter: limiter, Proc: processor.New(cfg, limiter), DB: db,
		embedBatch: embeddings.NewBatcher(8*time.Millisecond, 64), catalogs: make(map[string]catalogEntry), compressStore: compress.NewCcrStore(), replay: NewReplayStore(), vkWindows: make(map[string]*keyWindow)}
	if db != nil {
		traces, err := db.LoadTraces(1000)
		if err != nil {
			return nil, fmt.Errorf("load request traces from DuckDB: %w", err)
		}
		for i, j := 0, len(traces)-1; i < j; i, j = i+1, j-1 {
			traces[i], traces[j] = traces[j], traces[i]
		}
		app.traces = traces
	}
	if latest := store.Latest(); latest != nil {
		app.trackMetrics(*latest)
	}
	if base := app.ginapseBaseURL(); base != "" && app.ginapseGoServe() {
		app.hbStop = make(chan struct{})
		go app.ginapseHeartbeatLoop(app.hbStop)
	}
	return app, nil
}

// Close releases the embedded engine connection without deleting its data.
func (a *App) Close() {
	if a == nil {
		return
	}
	if a.hbStop != nil {
		close(a.hbStop)
		a.hbStop = nil
	}
	if a.DB != nil {
		a.DB.Close()
	}
}

// requestID returns the first 8 hex chars of a random UUID-like value, as the
// TypeScript code uses crypto.randomUUID().slice(0, 8).
func requestID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(b)[:8]
}

// uuid returns a random UUID v4 string.
func uuid() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[0:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" +
		hex.EncodeToString(b[6:8]) + "-" + hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:16])
}

// Handler builds the complete HTTP handler with all routes and middleware.
// A small explicit dispatcher is used instead of ServeMux method patterns:
// Go's ServeMux implicitly registers HEAD for every GET route, which conflicts
// with the standalone HEAD probes registered in the Hono app.
func (a *App) Handler() http.Handler {
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		if path == "" {
			path = "/"
		}
		method := r.Method

		switch {
		case path == "/health" && method == http.MethodGet:
			HandleHealth(w, r)
		case path == "/health" && (method == http.MethodHead || method == http.MethodOptions):
			HandleProbe("GET, HEAD, OPTIONS")(w, r)
		case path == "/" && method == http.MethodGet:
			HandleRoot(w, r)
		case path == "/" && (method == http.MethodHead || method == http.MethodOptions):
			HandleProbe("GET, HEAD, OPTIONS")(w, r)
		case path == "/metrics" && method == http.MethodGet:
			a.HandleMetrics(w, r)
		case path == "/metrics/timeseries" && method == http.MethodGet:
			a.HandleMetricsTimeSeries(w, r)
		case path == "/metrics/providers" && method == http.MethodGet:
			a.HandleMetricsProviders(w, r)
		case path == "/metrics/health" && method == http.MethodGet:
			a.HandleMetricsHealth(w, r)
		case path == "/api/process" && method == http.MethodPost:
			a.HandleProcess(w, r)
		case strings.HasPrefix(path, "/api/status/") && method == http.MethodGet:
			r.SetPathValue("processId", strings.TrimPrefix(path, "/api/status/"))
			a.HandleStatus(w, r)
		case strings.HasPrefix(path, "/api/stream/") && method == http.MethodGet:
			r.SetPathValue("processId", strings.TrimPrefix(path, "/api/stream/"))
			a.HandleStreamProcess(w, r)
		case strings.HasPrefix(path, "/api/websocket/") && method == http.MethodGet:
			r.SetPathValue("processId", strings.TrimPrefix(path, "/api/websocket/"))
			a.HandleWebSocket(w, r)
		case path == "/debug/slots" && method == http.MethodGet:
			a.HandleSlotDebug(w, r)
		case path == "/stop" && method == http.MethodPost:
			HandleStop(w, r)
		case strings.HasPrefix(path, "/"):
			a.dispatchProtected(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	return middleware.CORS(recoverMiddleware(middleware.AuthPath(a.Cfg.ProxyAPIKey, a.Cfg.VirtualKeys, accessLog(dispatch))))
}

// statusRecorder captures the response status and byte count for the access
// log while preserving Flusher/Hijacker so SSE and WebSocket keep working.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying ResponseWriter is not a Hijacker")
	}
	return h.Hijack()
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// accessLog writes one line per request: method, token-redacted path, status,
// bytes and duration. 5xx are errors, 429 is a warning, everything else is
// Info (visible with DEBUG=true).
func accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /debug/slots is polled by the TUI every couple of seconds; logging
		// each poll would flood both the TUI pane and the on-disk log.
		if r.URL.Path == "/debug/slots" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		durMs := time.Since(start).Milliseconds()
		path := middleware.RedactPath(r.URL.Path)
		line := fmt.Sprintf("[access] %s %s -> %d (%dB) in %dms from %s",
			r.Method, path, rec.status, rec.bytes, durMs, r.RemoteAddr)
		if rec.status == http.StatusTooManyRequests {
			// Local denials carry X-RateLimit-Reason (set by the local gate);
			// real upstream 429s do not. Make the distinction explicit in the
			// log so nobody assumes a denied request reached NVIDIA.
			if reason := rec.Header().Get("X-RateLimit-Reason"); reason != "" {
				line += fmt.Sprintf(" [LOCAL 429 reason=%s — no request sent to NVIDIA API]", reason)
			} else {
				line += " [NVIDIA API 429 — denied by NVIDIA API]"
			}
		}
		switch {
		case rec.status >= 500:
			logger.Error("%s", line)
		case rec.status == http.StatusTooManyRequests:
			logger.Warn("%s", line)
		default:
			logger.Info("%s", line)
		}
	})
}

// dispatchProtected handles the /:proxyToken/* family of routes. The proxy
// token is already validated by AuthPath on the outer layer.
func (a *App) dispatchProtected(w http.ResponseWriter, r *http.Request) {
	segments := splitPath(r.URL.Path)
	if len(segments) < 2 {
		http.NotFound(w, r)
		return
	}
	// Tokenless harness form: /v1/chat/completions (auth already checked by
	// AuthPath; it is only reachable when PROXY_API_KEY is unset).
	if segments[0] == "v1" && len(segments) >= 3 && a.Cfg.ProxyAPIKey == "" {
		segments = append([]string{"harness"}, segments...)
	}
	rest := "/" + joinPath(segments[1:])
	method := r.Method
	switch {
	case rest == "/v1/chat/completions" && method == http.MethodPost:
		a.withReplay(a.HandleChatCompletions)(w, r)
	case rest == "/v1/embeddings" && method == http.MethodPost:
		a.HandleEmbeddings(w, r)
	case rest == "/v1/messages" && method == http.MethodPost:
		a.withReplay(a.HandleClaudeMessages)(w, r)
	case rest == "/v1/messages" && (method == http.MethodHead || method == http.MethodOptions):
		HandleProbe("POST, HEAD, OPTIONS")(w, r)
	case rest == "/v1/messages/count_tokens" && method == http.MethodPost:
		HandleCountTokens(w, r)
	case rest == "/v1/messages/count_tokens" && (method == http.MethodHead || method == http.MethodOptions):
		HandleProbe("POST, HEAD, OPTIONS")(w, r)
	case rest == "/v1/models" && method == http.MethodGet:
		a.HandleModels(w, r)
	default:
		http.NotFound(w, r)
	}
}

func splitPath(path string) []string {
	out := []string{}
	cur := ""
	for i := range len(path) {
		if path[i] == '/' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(path[i])
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func joinPath(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "/"
		}
		out += p
	}
	return out
}

// recoverMiddleware mirrors Hono's onError handler. The log line includes the
// method, the token-redacted path, the client address and a stack trace so a
// panic is diagnosable from the log alone.
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logger.Error("Application Error: %v | %s %s from %s\n%s",
					rec, r.Method, middleware.RedactToken(r.URL.Path), r.RemoteAddr, debug.Stack())
				utils.WriteAPIResponse(w, http.StatusInternalServerError, false, nil,
					"Internal Server Error: "+errorText(rec), nil)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func errorText(v any) string {
	if err, ok := v.(error); ok {
		return err.Error()
	}
	return "An unknown error occurred"
}
