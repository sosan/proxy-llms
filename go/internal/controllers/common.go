package controllers

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/compress"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// attachTraceContext parses the caller's W3C trace headers, stores them on
// the request trace (so upstream calls join the trace) and echoes the proxy
// span back in the response traceparent header. Invalid traceparent values
// are dropped, never refused; baggage is never read.
func attachTraceContext(w http.ResponseWriter, r *http.Request, collector *metrics.Collector) {
	tc := tracing.FromHeaders(r.Header)
	if tc == nil {
		return
	}
	collector.Trace().SetTraceContext(tc)
	w.Header().Set("traceparent", tc.Traceparent())
	logger.Debug("[trace] traceId=%s spanId=%s parent=%s", tc.TraceID, tc.SpanID, tc.ParentSpanID)
}

func jsonLine(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// extractProviderFromModel mirrors controllers/models.ts.
func extractProviderFromModel(model string) *string {
	if !strings.Contains(model, "/") {
		return nil
	}
	first := strings.SplitN(model, "/", 2)[0]
	return &first
}

// applyPayloadMiddlewares mirrors applyPayloadMiddlewares in controllers/models.ts.
// Order matters: RTK filters known tool-output shapes first, then generic
// headroom-style compression crushes whatever large content remains, then
// caveman steers output verbosity via the system prompt.
func applyPayloadMiddlewares(payload types.Payload, cfg types.Config, format string, store *compress.CcrStore) types.Payload {
	result := payload.Clone()
	if cfg.RTKEnabled {
		stats := rtkCompress(result, true)
		if line := rtkFormatLog(stats); line != "" {
			logger.Debug("%s", line)
		}
	}
	if cfg.CompressionEnabled && store != nil {
		if msgs, ok := result["messages"].([]any); ok {
			compressed, stats := compress.CompressMessages(msgs, compress.Options{
				Query: compress.ExtractQuery(msgs),
				Store: store,
			})
			if stats.Compressed > 0 {
				logger.Debug("[compress] messages=%d compressed=%d tokens %d -> %d (%.0f%% saved)",
					stats.Messages, stats.Compressed, stats.TokensBefore, stats.TokensAfter, stats.Ratio()*100)
				result["messages"] = compressed
			}
		}
	}
	if cfg.CavemanEnabled {
		level := cfg.CavemanLevel
		if level == "" {
			level = "full"
		}
		rtkInjectCaveman(result, format, level)
	}
	// Prompt caching runs last so the breakpoint lands on the final system /
	// tools content after every other middleware has rewritten it.
	if cfg.PromptCachingEnabled {
		applyPromptCaching(result, format)
	}
	return result
}

// buildErrorResponse mirrors buildErrorResponse in controllers/chat.ts.
func writeChatError(w http.ResponseWriter, err error, collector *metrics.Collector) {
	status, publicMessage, errorData, headers := utils.BuildErrorResponse(err)
	if collector != nil {
		code := "unknown_error"
		if pe, ok := err.(*apierror.Error); ok {
			code = pe.Code
		}
		collector.RecordNonStreaming(status, nil, &metrics.ErrorInfo{Type: code, Message: err.Error()})
	}
	logger.Error("Provider Error: %v", err)
	utils.WriteAPIResponse(w, status, false, errorData, publicMessage, headers)
}

// writeClaudeError mirrors handleClaudeError in controllers/claude-messages.ts:
// unlike chat.ts, it exposes the raw error message instead of publicMessage.
func writeClaudeError(w http.ResponseWriter, err error, collector *metrics.Collector) {
	status := http.StatusInternalServerError
	publicMessage := err.Error()
	if publicMessage == "" {
		publicMessage = "Provider request failed unexpectedly."
	}
	var errorData any
	var headers map[string]string
	code := "unknown_error"
	if pe, ok := err.(*apierror.Error); ok {
		status = pe.Status
		code = pe.Code
		headers = cloneHeaders(pe.ResponseHeaders)
		retryAfter := headers["Retry-After"]
		if retryAfter == "" {
			retryAfter = headers["retry-after"]
		}
		d := map[string]any{"code": code, "status": status}
		if retryAfter != "" {
			d["retry_after"] = retryAfter
			headers["Retry-After"] = retryAfter
			if status == http.StatusTooManyRequests {
				logger.Warn("[handleClaudeError] Propagating 429 to client (Retry-After: %s)", retryAfter)
			}
		}
		errorData = d
	}
	if collector != nil {
		collector.RecordNonStreaming(status, nil, &metrics.ErrorInfo{Type: code, Message: err.Error()})
	}
	utils.WriteAPIResponse(w, status, false, errorData, publicMessage, headers)
}

func cloneHeaders(src map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range src {
		out[k] = v
	}
	return out
}

// proxySSE copies an upstream SSE response to the client, feeding each line
// to the metrics collector while preserving the payload byte-for-byte. When
// idleTimeout > 0, a stream that stops sending bytes is aborted instead of
// hanging until the harness disconnects.
//
// If the upstream answers 200 but closes without producing a single content
// delta, retry is invoked once before any error event reaches the client:
// NVIDIA has been observed returning empty streams that stay open 5 minutes.
func proxySSE(w http.ResponseWriter, upstream *http.Response, collector *metrics.Collector, idleTimeout time.Duration, claudeFormat bool, retry func() (*http.Response, error)) {
	logger.Debug("[stream] start requestId=%s upstreamStatus=%d idleTimeout=%s", collector.ID(), upstream.StatusCode, idleTimeout)
	for k, values := range upstream.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // defeat reverse-proxy buffering (nginx et al.)
	w.WriteHeader(upstream.StatusCode)

	flusher, _ := w.(http.Flusher)
	// Flush headers immediately so the client sees the 200 + SSE headers at
	// once instead of waiting for the first upstream line.
	if flusher != nil {
		flusher.Flush()
	}
	retried := false
	scratch := make([]byte, 0, 64*1024) // reused per line: one Write, no per-line alloc
	for {
		collector.SetUpstreamRequestID(strings.TrimSpace(upstream.Header.Get("X-Request-Id")))
		collector.MarkUpstreamStart()
		upstream.Body = newIdleTimeoutReader(upstream.Body, idleTimeout)
		scanner := bufio.NewScanner(upstream.Body)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			collector.ProcessSSELine(line)
			if _, err := w.Write(append(append(scratch[:0], line...), '\n')); err != nil {
				logger.Warn("[stream] failed writing to client: %v", err)
				collector.SetEOFKind("client_write_error")
				info := &metrics.ErrorInfo{Type: "client_stream_write_error", Message: err.Error()}
				collector.SetStreamError(info)
				collector.RecordStreaming(upstream.StatusCode, info)
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err := scanner.Err(); err != nil {
			if errors.Is(err, ErrStreamIdle) {
				// Same policy as the empty-EOF case below: an idle upstream
				// that produced no content at all is retried once before the
				// client sees an error (observed NVIDIA failure mode).
				empty := collector.ContentChunks() == 0 && collector.StreamErrorType() == ""
				if empty && !retried && retry != nil {
					_ = upstream.Body.Close()
					next, rerr := retry()
					if rerr == nil && next != nil && next.Body != nil {
						retried = true
						collector.SetRetries(1)
						collector.ResetPending()
						collector.SetUpstreamStatus(next.StatusCode)
						logger.Warn("[stream] id=%s idle before any content, retrying once", collector.ID())
						upstream = next
						continue
					}
					logger.Warn("[stream] id=%s idle before any content; retry failed: %v", collector.ID(), rerr)
				}
				logger.Warn("[stream] idle timeout requestId=%s: %v", collector.ID(), err)
				collector.SetEOFKind("idle_timeout")
				info := &metrics.ErrorInfo{Type: "stream_idle_timeout", Message: err.Error()}
				writeStreamErrorEventAs(w, flusher, err.Error(), claudeFormat, "stream_idle_timeout")
				collector.RecordStreaming(upstream.StatusCode, info)
				return
			}
			logger.Error("[stream] error reading upstream requestId=%s: %v", collector.ID(), err)
			collector.SetEOFKind("read_error")
			info := &metrics.ErrorInfo{Type: "upstream_stream_read_error", Message: err.Error()}
			collector.SetStreamError(info)
			writeStreamErrorEventAs(w, flusher, err.Error(), claudeFormat, "upstream_stream_read_error")
			collector.RecordStreaming(upstream.StatusCode, info)
			return
		}
		if collector.StreamFinished() {
			collector.SetEOFKind("done")
			logger.Debug("[stream] end requestId=%s status=%d", collector.ID(), upstream.StatusCode)
			collector.Flush(upstream.StatusCode)
			return
		}

		// No terminal marker. Retry once when the stream carried no content
		// at all, before telling the client it was incomplete.
		empty := collector.ContentChunks() == 0 && collector.StreamErrorType() == ""
		if empty && !retried && retry != nil {
			_ = upstream.Body.Close()
			next, err := retry()
			if err == nil && next != nil && next.Body != nil {
				retried = true
				collector.SetRetries(1)
				collector.ResetPending()
				collector.SetUpstreamStatus(next.StatusCode)
				logger.Warn("[stream] id=%s empty upstream stream (no content), retrying once", collector.ID())
				upstream = next
				continue
			}
			logger.Warn("[stream] id=%s empty upstream stream; retry failed: %v", collector.ID(), err)
		}
		collector.SetEOFKind("incomplete")
		message := "Upstream stream ended before its terminal [DONE] marker"
		info := &metrics.ErrorInfo{Type: "incomplete_stream", Message: message}
		writeStreamErrorEventAs(w, flusher, message, claudeFormat, "incomplete_stream")
		collector.RecordStreaming(upstream.StatusCode, info)
		return
	}
}

func writeStreamErrorEvent(w http.ResponseWriter, flusher http.Flusher, message string, claudeFormat bool) {
	writeStreamErrorEventAs(w, flusher, message, claudeFormat, "upstream_stream_error")
}

func writeStreamErrorEventAs(w http.ResponseWriter, flusher http.Flusher, message string, claudeFormat bool, kind string) {
	if claudeFormat {
		_, _ = io.WriteString(w, "event: error\ndata: "+jsonLine(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": kind, "message": message},
		})+"\n\n")
	} else {
		_, _ = io.WriteString(w, "data: "+jsonLine(map[string]any{
			"error": map[string]any{"type": kind, "message": message},
		})+"\n\n"+"data: [DONE]\n\n")
	}
	if flusher != nil {
		flusher.Flush()
	}
}
