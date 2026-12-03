package logger

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"testing"
)

func TestHistoryAndSink(t *testing.T) {
	var buf bytes.Buffer
	SetSink(&buf)
	defer SetSink(io.Discard)
	Configure(true, false, false)
	Info("mensaje %d", 42)
	Error("siempre visible")

	lines := Tail(10)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "mensaje 42") || !strings.Contains(joined, "siempre visible") {
		t.Fatalf("history must contain the last lines: %v", lines)
	}
	if buf.String() == "" {
		t.Fatal("sink did not receive the log lines")
	}
	select {
	case <-Notify():
	default:
		t.Fatal("log write did not notify")
	}
}

func TestWarnAndNoticeAlwaysVisible(t *testing.T) {
	SetSink(io.Discard)
	Configure(false, false, false) // DEBUG off
	Warn("aviso importante")
	Notice("arranque")
	Debug("oculto sin DEBUG")

	lines := Tail(10)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[WARN] aviso importante") {
		t.Errorf("WARN must be visible without DEBUG: %v", lines)
	}
	if !strings.Contains(joined, "[NOTICE] arranque") {
		t.Errorf("NOTICE must be visible without DEBUG: %v", lines)
	}
	if strings.Contains(joined, "oculto sin DEBUG") {
		t.Errorf("DEBUG must stay hidden without DEBUG: %v", lines)
	}
}

func TestHistoryInfoWithoutDebug(t *testing.T) {
	SetSink(io.Discard)
	defer SetSink(io.Discard)
	Configure(false, false, false) // DEBUG off
	SetHistoryInfo(true)           // TUI mode
	defer SetHistoryInfo(false)
	Info("acceso visible en TUI")
	Debug("debug sigue oculto")

	lines := Tail(10)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[INFO] acceso visible en TUI") {
		t.Errorf("INFO must be recorded with SetHistoryInfo even without DEBUG: %v", lines)
	}
	if strings.Contains(joined, "debug sigue oculto") {
		t.Errorf("DEBUG must stay hidden without DEBUG: %v", lines)
	}
}

func TestStampIsCompactUTC(t *testing.T) {
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`).MatchString(stamp()) {
		t.Fatalf("unexpected stamp format: %q", stamp())
	}
}
