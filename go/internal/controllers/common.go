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
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

func jsonLine(v any) string {
	b, _ := json.Marshal(v)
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
func applyPayloadMiddlewares(payload types.Payload, cfg types.Config, format string) types.Payload {
	result := payload.Clone()
	if cfg.RTKEnabled {
		stats := rtkCompress(result, true)
		if line := rtkFormatLog(stats); line != "" {
			logger.Debug("%s", line)
		}
	}
	if cfg.CavemanEnabled {
		level := cfg.CavemanLevel
		if level == "" {
			level = "full"
		}
		rtkInjectCaveman(result, format, level)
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
func proxySSE(w http.ResponseWriter, upstream *http.Response, collector *metrics.Collector, idleTimeout time.Duration, claudeFormat bool) {
	logger.Debug("[stream] start requestId=%s upstreamStatus=%d idleTimeout=%s", collector.ID(), upstream.StatusCode, idleTimeout)
	upstream.Body = newIdleTimeoutReader(upstream.Body, idleTimeout)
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
	w.WriteHeader(upstream.StatusCode)

	flusher, _ := w.(http.Flusher)
	scanner := bufio.NewScanner(upstream.Body)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		collector.ProcessSSELine(line)
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			logger.Warn("[stream] failed writing to client: %v", err)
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
			logger.Warn("[stream] idle timeout requestId=%s: %v", collector.ID(), err)
			info := &metrics.ErrorInfo{Type: "stream_idle_timeout", Message: err.Error()}
			writeStreamErrorEventAs(w, flusher, err.Error(), claudeFormat, "stream_idle_timeout")
			collector.RecordStreaming(upstream.StatusCode, info)
			return
		}
		logger.Error("[stream] error reading upstream requestId=%s: %v", collector.ID(), err)
		info := &metrics.ErrorInfo{Type: "upstream_stream_read_error", Message: err.Error()}
		collector.SetStreamError(info)
		writeStreamErrorEventAs(w, flusher, err.Error(), claudeFormat, "upstream_stream_read_error")
		collector.RecordStreaming(upstream.StatusCode, info)
		return
	}
	if !collector.StreamFinished() {
		message := "Upstream stream ended before its terminal [DONE] marker"
		info := &metrics.ErrorInfo{Type: "incomplete_stream", Message: message}
		writeStreamErrorEventAs(w, flusher, message, claudeFormat, "incomplete_stream")
		collector.RecordStreaming(upstream.StatusCode, info)
		return
	}
	logger.Debug("[stream] end requestId=%s status=%d", collector.ID(), upstream.StatusCode)
	collector.Flush(upstream.StatusCode)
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
