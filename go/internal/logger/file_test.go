package logger

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingFileLog(t *testing.T) {
	dir := t.TempDir()
	SetFileLogging(dir, 200, 2) // 200 bytes, keep 2 backups
	defer SetFileLogging("off", 0, 0)

	SetSink(io.Discard)
	defer SetSink(io.Discard)
	Configure(false, false, false)

	for i := 0; i < 40; i++ {
		Error("linea de prueba numero %d con texto suficiente para forzar rotacion", i)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	current := false
	backups := 0
	for _, e := range entries {
		if e.Name() == "proxy-llms.log" {
			current = true
		}
		if strings.HasPrefix(e.Name(), "proxy-llms-") && strings.HasSuffix(e.Name(), ".log") {
			backups++
		}
	}
	if !current {
		t.Fatalf("current log file missing: %v", entries)
	}
	if backups > 2 {
		t.Fatalf("prune failed: %d backups, want <= 2", backups)
	}
	data, err := os.ReadFile(filepath.Join(dir, "proxy-llms.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "numero 39") {
		t.Fatalf("current file does not contain the last line: %q", data)
	}
	// A backup must contain older lines.
	if backups > 0 {
		entries2, _ := os.ReadDir(dir)
		for _, e := range entries2 {
			if strings.HasPrefix(e.Name(), "proxy-llms-") {
				b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
				if !strings.Contains(string(b), "[ERROR]") {
					t.Fatalf("backup %s has no log lines: %q", e.Name(), b)
				}
				break
			}
		}
	}
}

func TestFileLoggingDisabled(t *testing.T) {
	SetFileLogging("off", 0, 0)
	defer SetFileLogging("off", 0, 0)
	SetSink(io.Discard)
	defer SetSink(io.Discard)
	Configure(false, false, false)
	Error("no debe ir a disco")
	fileMu.Lock()
	w := fileW
	fileMu.Unlock()
	if w != nil {
		t.Fatal("file logging must be disabled with LOG_DIR=off")
	}
}

func TestInfoGoesToFileInTUIModeButNotSink(t *testing.T) {
	dir := t.TempDir()
	SetFileLogging(dir, 0, 0)
	defer SetFileLogging("off", 0, 0)

	var sinkBuf bytes.Buffer
	SetSink(&sinkBuf)
	defer SetSink(io.Discard)
	Configure(false, false, false) // DEBUG off
	SetHistoryInfo(true)           // TUI mode
	defer SetHistoryInfo(false)

	Info("acceso info en tui")
	if sinkBuf.Len() != 0 {
		t.Fatalf("sink must stay gated without DEBUG, got %q", sinkBuf.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, "proxy-llms.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "[INFO] acceso info en tui") {
		t.Fatalf("file log missing INFO line in TUI mode: %q", data)
	}
	if lines := Tail(5); !strings.Contains(strings.Join(lines, "\n"), "acceso info en tui") {
		t.Fatalf("history missing INFO line: %v", lines)
	}
}
