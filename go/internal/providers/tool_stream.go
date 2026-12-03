package providers

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"

	"proxy-llms-go/internal/ratelimit"
)

// toolCallCountingBody wraps an upstream SSE body and charges one extra quota
// slot per distinct tool_call index observed in the stream. It does not buffer
// the response: bytes are forwarded to the controller as it reads them.
type toolCallCountingBody struct {
	io.ReadCloser
	limiter  *ratelimit.Limiter
	provider string
	pending  []byte
	seen     map[int]bool
	count    int
	once     sync.Once
}

func newToolCallCountingBody(body io.ReadCloser, limiter *ratelimit.Limiter, provider string) *toolCallCountingBody {
	return &toolCallCountingBody{
		ReadCloser: body,
		limiter:    limiter,
		provider:   provider,
		seen:       make(map[int]bool),
	}
}

func (b *toolCallCountingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.consume(p[:n])
	}
	if err == io.EOF {
		b.charge()
	}
	return n, err
}

func (b *toolCallCountingBody) Close() error {
	b.charge()
	return b.ReadCloser.Close()
}

func (b *toolCallCountingBody) consume(chunk []byte) {
	b.pending = append(b.pending, chunk...)
	for {
		idx := bytes.IndexByte(b.pending, '\n')
		if idx < 0 {
			return
		}
		line := strings.TrimSpace(string(b.pending[:idx]))
		b.pending = b.pending[idx+1:]
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			b.charge()
			continue
		}
		var event struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index *int   `json:"index"`
						ID    string `json:"id"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}
		for _, choice := range event.Choices {
			for _, call := range choice.Delta.ToolCalls {
				key := 0
				if call.Index != nil {
					key = *call.Index
				} else if call.ID != "" {
					// No index: use a hash of the id as a stable key.
					for _, c := range call.ID {
						key = key*31 + int(c)
					}
				}
				if b.seen[key] {
					continue
				}
				b.seen[key] = true
				b.count++
			}
		}
	}
}

func (b *toolCallCountingBody) charge() {
	b.once.Do(func() {
		if b.count > 0 {
			b.limiter.ChargeExtra(b.provider, b.count)
		}
	})
}
