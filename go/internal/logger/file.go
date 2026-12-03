package logger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// rotatingFile appends log lines to <dir>/proxy-llms.log and rotates the file
// when it grows past maxBytes, keeping at most maxBackups timestamped backups
// (<dir>/proxy-llms-<UTC timestamp>.log). It is independent of SetSink, so
// the TUI's discarded stderr sink does not disable on-disk logging: if the
// process crashes, the clues are still on disk.
type rotatingFile struct {
	mu         sync.Mutex
	dir        string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
	captureFD2 bool // fd 2 points at the current log file (runtime panics land here)
}

var (
	fileMu        sync.Mutex
	fileW         *rotatingFile
	capturedSaved = -1 // original fd 2 saved by CaptureStderr, -1 when not captured
)

// SetFileLogging enables on-disk rotating logs in dir. An empty dir or one of
// "off"/"none"/"false" disables file logging (and closes any previous file).
func SetFileLogging(dir string, maxBytes int64, maxBackups int) {
	fileMu.Lock()
	defer fileMu.Unlock()
	if fileW != nil {
		fileW.close()
		fileW = nil
	}
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "off" || dir == "none" || dir == "false" {
		if capturedSaved >= 0 {
			_ = syscall.Dup2(capturedSaved, 2)
			_ = syscall.Close(capturedSaved)
			capturedSaved = -1
		}
		return
	}
	if maxBytes <= 0 {
		maxBytes = 10 << 20 // 10 MiB
	}
	if maxBackups <= 0 {
		maxBackups = 5
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "[logger] cannot create log dir %s: %v\n", dir, err)
		return
	}
	rf := &rotatingFile{dir: dir, maxBytes: maxBytes, maxBackups: maxBackups, captureFD2: capturedSaved >= 0}
	f, err := os.OpenFile(rf.path(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[logger] cannot open %s: %v\n", rf.path(), err)
		return
	}
	if st, statErr := f.Stat(); statErr == nil {
		rf.size = st.Size()
	}
	rf.file = f
	if rf.captureFD2 {
		_ = syscall.Dup2(int(f.Fd()), 2)
	}
	fileW = rf
}

// CaptureStderr redirects file descriptor 2 into the rotating log file, so
// runtime fatal errors and unrecovered panics in any goroutine (which the Go
// runtime writes to fd 2) are captured on disk instead of only on the
// terminal. The previous fd 2 is preserved and becomes the logger sink, so
// normal log output still reaches the terminal. Requires SetFileLogging.
func CaptureStderr() error {
	fileMu.Lock()
	defer fileMu.Unlock()
	if fileW == nil {
		return errors.New("file logging not enabled; call SetFileLogging first")
	}
	if capturedSaved >= 0 {
		return nil // already captured
	}
	saved, err := syscall.Dup(2)
	if err != nil {
		return err
	}
	capturedSaved = saved
	SetSink(os.NewFile(uintptr(saved), "stderr"))
	fileW.mu.Lock()
	fileW.captureFD2 = true
	if fileW.file != nil {
		err = syscall.Dup2(int(fileW.file.Fd()), 2)
	}
	fileW.mu.Unlock()
	return err
}

// ReleaseStderrCapture restores fd 2 to the original terminal (used on clean
// shutdown and by tests).
func ReleaseStderrCapture() {
	fileMu.Lock()
	defer fileMu.Unlock()
	if capturedSaved < 0 {
		return
	}
	_ = syscall.Dup2(capturedSaved, 2)
	_ = syscall.Close(capturedSaved)
	capturedSaved = -1
	if fileW != nil {
		fileW.captureFD2 = false
	}
}

func (rf *rotatingFile) path() string { return filepath.Join(rf.dir, "proxy-llms.log") }

func (rf *rotatingFile) backupPath() string {
	stamp := time.Now().UTC().Format("2006-01-02T15-04-05.000Z")
	return filepath.Join(rf.dir, "proxy-llms-"+stamp+".log")
}

func (rf *rotatingFile) Write(p []byte) (int, error) {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.file == nil {
		return len(p), nil // disabled after a failed rotation
	}
	if rf.size+int64(len(p)) > rf.maxBytes {
		rf.rotate()
	}
	n, err := rf.file.Write(p)
	rf.size += int64(n)
	return n, err
}

func (rf *rotatingFile) rotate() {
	if rf.file != nil {
		_ = rf.file.Close()
		rf.file = nil
	}
	_ = os.Rename(rf.path(), rf.backupPath())
	if f, err := os.OpenFile(rf.path(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		rf.file = f
		rf.size = 0
		if rf.captureFD2 {
			// keep fd 2 pointing at the fresh log file so runtime
			// panics/fatal errors keep landing in the current file
			_ = syscall.Dup2(int(f.Fd()), 2)
		}
	}
	rf.prune()
}

// prune removes the oldest timestamped backups beyond maxBackups.
func (rf *rotatingFile) prune() {
	entries, err := os.ReadDir(rf.dir)
	if err != nil {
		return
	}
	var backups []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "proxy-llms-") && strings.HasSuffix(name, ".log") {
			backups = append(backups, name)
		}
	}
	sort.Strings(backups) // timestamped names sort chronologically
	for len(backups) > rf.maxBackups {
		_ = os.Remove(filepath.Join(rf.dir, backups[0]))
		backups = backups[1:]
	}
}

func (rf *rotatingFile) close() {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.file != nil {
		_ = rf.file.Close()
		rf.file = nil
	}
}

// writeFile appends one line to the rotating file log, if enabled.
func writeFile(line string) {
	fileMu.Lock()
	w := fileW
	fileMu.Unlock()
	if w == nil {
		return
	}
	_, _ = w.Write([]byte(line + "\n"))
}
