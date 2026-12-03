package controllers

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ErrStreamIdle is returned when an upstream SSE stream sends no bytes within
// the configured idle window.
var ErrStreamIdle = errors.New("upstream stream idle timeout")

type readResult struct {
	data []byte
	err  error
}

// idleTimeoutReader wraps an upstream body and aborts it when no byte arrives
// within timeout. It never buffers the stream: reads are forwarded immediately.
type idleTimeoutReader struct {
	underlying io.ReadCloser
	timeout    time.Duration
	ch         chan readResult
	done       chan struct{}
	leftover   []byte
	once       sync.Once
}

func newIdleTimeoutReader(rc io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if rc == nil || timeout <= 0 {
		return rc
	}
	r := &idleTimeoutReader{
		underlying: rc,
		timeout:    timeout,
		ch:         make(chan readResult, 1),
		done:       make(chan struct{}),
	}
	go r.pump()
	return r
}

func (r *idleTimeoutReader) pump() {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.underlying.Read(buf)
		result := readResult{err: err}
		if n > 0 {
			result.data = append([]byte(nil), buf[:n]...)
		}
		select {
		case r.ch <- result:
		case <-r.done:
			return
		}
		if err != nil {
			return
		}
	}
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	if len(r.leftover) > 0 {
		n := copy(p, r.leftover)
		r.leftover = r.leftover[n:]
		return n, nil
	}
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case result := <-r.ch:
		if result.err != nil && result.err != io.EOF {
			return 0, result.err
		}
		n := copy(p, result.data)
		if n < len(result.data) {
			r.leftover = append(r.leftover, result.data[n:]...)
		}
		if result.err == io.EOF && n == 0 {
			return 0, io.EOF
		}
		return n, nil
	case <-timer.C:
		_ = r.underlying.Close()
		return 0, fmt.Errorf("%w after %s", ErrStreamIdle, r.timeout)
	}
}

func (r *idleTimeoutReader) Close() error {
	r.once.Do(func() { close(r.done) })
	return r.underlying.Close()
}
