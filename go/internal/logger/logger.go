// Package logger mirrors utils/logger.ts with two Go-side adjustments:
// Debug/Info stay gated by DEBUG=true, while Warn, Notice and Error are always
// emitted (warnings and operational events must be visible without DEBUG).
package logger

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const logHistorySize = 2000

var (
	debugEnabled   atomic.Bool
	payloadEnabled atomic.Bool
	metricsEnabled atomic.Bool
	historyInfo    atomic.Bool // record INFO lines into the TUI history even without DEBUG
	sinkMu         sync.RWMutex
	logSink        io.Writer = os.Stderr
)

type logHistory struct {
	mu     sync.Mutex
	lines  []string
	notify chan struct{}
}

var history = logHistory{
	lines:  make([]string, 0, logHistorySize),
	notify: make(chan struct{}, 1),
}

// SetSink redirects the plain-text log output. The in-memory history used by
// the TUI keeps receiving every line regardless of the sink.
func SetSink(w io.Writer) {
	sinkMu.Lock()
	defer sinkMu.Unlock()
	if w == nil {
		w = io.Discard
	}
	logSink = w
}

// Sink returns the current plain-text sink.
func Sink() io.Writer {
	sinkMu.RLock()
	defer sinkMu.RUnlock()
	return logSink
}

// Tail returns up to n last log lines (oldest first).
func Tail(n int) []string {
	history.mu.Lock()
	defer history.mu.Unlock()
	if n <= 0 || n > len(history.lines) {
		n = len(history.lines)
	}
	if n == 0 {
		return []string{}
	}
	out := make([]string, n)
	copy(out, history.lines[len(history.lines)-n:])
	return out
}

// Notify returns a channel that receives a signal whenever a new log line is
// written. Signals are coalesced so a slow consumer cannot block writers.
func Notify() <-chan struct{} { return history.notify }

func record(line string) {
	history.mu.Lock()
	history.lines = append(history.lines, line)
	if len(history.lines) > logHistorySize {
		copy(history.lines, history.lines[len(history.lines)-logHistorySize:])
		history.lines = history.lines[:logHistorySize]
	}
	history.mu.Unlock()
	select {
	case history.notify <- struct{}{}:
	default:
	}
}

// Configure sets the logging flags from the environment.
func Configure(debug, payload, metrics bool) {
	debugEnabled.Store(debug)
	payloadEnabled.Store(payload)
	metricsEnabled.Store(metrics)
}

// SetHistoryInfo makes Info lines land in the in-memory history shown by the
// TUI even when DEBUG is off. The plain sink output stays gated by DEBUG, so
// headless runs are unaffected.
func SetHistoryInfo(on bool) { historyInfo.Store(on) }

// Enabled reports whether DEBUG logging is active.
func Enabled() bool { return debugEnabled.Load() }

// stamp returns a compact, sortable UTC timestamp: 2026-11-30T20:19:02.123Z
func stamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func formatLine(level string, fmtstr string, args ...any) string {
	msg := fmtstr
	if len(args) > 0 {
		msg = fmt.Sprintf(fmtstr, args...)
	}
	return fmt.Sprintf("[%s] [%s] %s", stamp(), level, msg)
}

func write(level string, fmtstr string, args ...any) {
	line := formatLine(level, fmtstr, args...)
	sinkMu.RLock()
	w := logSink
	sinkMu.RUnlock()
	fmt.Fprintln(w, line)
	writeFile(line) // durable copy on disk, independent of the sink
	record(line)
}

// Debug logs a message only when DEBUG=true.
func Debug(format string, args ...any) {
	if debugEnabled.Load() {
		write("DEBUG", format, args...)
	}
}

// Info logs a message when DEBUG=true. With SetHistoryInfo(true) (TUI mode)
// the line is still recorded into the history shown by the TUI, while the
// plain sink output stays gated by DEBUG.
func Info(format string, args ...any) {
	if debugEnabled.Load() {
		write("INFO", format, args...)
	} else if historyInfo.Load() {
		// TUI mode: keep the line in the history and on disk, but not on the
		// (discarded) stderr sink.
		line := formatLine("INFO", format, args...)
		writeFile(line)
		record(line)
	}
}

// Warn always logs, regardless of DEBUG: warnings are operationally relevant
// (config issues, rate-limit denials, aborted streams) and must not hide.
func Warn(format string, args ...any) {
	write("WARN", format, args...)
}

// Notice always logs and marks operational highlights (startup, shutdown).
func Notice(format string, args ...any) {
	write("NOTICE", format, args...)
}

// Error always logs, regardless of DEBUG.
func Error(format string, args ...any) {
	write("ERROR", format, args...)
}

// MetricsEnabled reports whether LOG_METRICS=true.
func MetricsEnabled() bool { return metricsEnabled.Load() }

// LogUpstreamConfig logs a sanitized copy of the upstream payload (messages
// removed) and is only active when DEBUG=true.
func LogUpstreamConfig(requestID string, payload map[string]any) {
	if !payloadEnabled.Load() {
		return
	}
	safe := make(map[string]any, len(payload))
	count := 0
	for k, v := range payload {
		if k == "messages" {
			if msgs, ok := v.([]any); ok {
				count = len(msgs)
			}
			continue
		}
		safe[k] = v
	}
	safe["messages_count"] = count
	write("DEBUG", "[%s] config %v", requestID, safe)
}

// ParseBoolEnv mirrors the TypeScript isEnabled flag: only the literal value
// "true" enables the feature.
func ParseBoolEnv(v string) bool {
	return strings.TrimSpace(v) == "true"
}
