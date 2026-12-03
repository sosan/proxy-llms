// Package embeddings coalesces compatible concurrent embedding requests into
// fewer upstream calls while preserving a per-request slice of the response.
package embeddings

import (
	"context"
	"sync"
	"time"
)

type SendFunc func(context.Context, []any) (any, error)

type Result struct {
	Response any
	Offset   int
	Count    int
	Total    int
}

type result struct {
	response any
	offset   int
	total    int
	err      error
}

type job struct {
	inputs []any
	done   chan result
}

type batch struct {
	jobs []job
	n    int
	time *time.Timer
	send SendFunc
}

type Batcher struct {
	mu      sync.Mutex
	wait    time.Duration
	max     int
	batches map[string]*batch
}

func NewBatcher(wait time.Duration, maxItems int) *Batcher {
	if wait <= 0 {
		wait = 8 * time.Millisecond
	}
	if maxItems <= 0 {
		maxItems = 64
	}
	return &Batcher{wait: wait, max: maxItems, batches: make(map[string]*batch)}
}

// Submit queues inputs under a key that must include provider, model, and all
// request options other than input. The first caller's SendFunc is used for
// that compatible group.
func (b *Batcher) Submit(ctx context.Context, key string, inputs []any, send SendFunc) (Result, error) {
	if len(inputs) == 0 {
		return Result{}, context.Canceled
	}
	if len(inputs) >= b.max {
		response, err := send(ctx, inputs)
		return Result{Response: response, Count: len(inputs), Total: len(inputs)}, err
	}
	j := job{inputs: append([]any(nil), inputs...), done: make(chan result, 1)}
	b.mu.Lock()
	current := b.batches[key]
	if current == nil {
		current = &batch{send: send}
		b.batches[key] = current
		current.time = time.AfterFunc(b.wait, func() { b.flush(key, current) })
	}
	current.jobs = append(current.jobs, j)
	current.n += len(inputs)
	flushNow := current.n >= b.max
	b.mu.Unlock()
	if flushNow {
		b.flush(key, current)
	}

	select {
	case outcome := <-j.done:
		return Result{Response: outcome.response, Offset: outcome.offset, Count: len(inputs), Total: outcome.total}, outcome.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (b *Batcher) flush(key string, target *batch) {
	b.mu.Lock()
	if b.batches[key] != target {
		b.mu.Unlock()
		return
	}
	delete(b.batches, key)
	if target.time != nil {
		target.time.Stop()
	}
	jobs := target.jobs
	items := make([]any, 0, target.n)
	offsets := make([]int, len(jobs))
	for i, j := range jobs {
		offsets[i] = len(items)
		items = append(items, j.inputs...)
	}
	b.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 980*time.Second)
		defer cancel()
		response, err := target.send(ctx, items)
		for i, j := range jobs {
			j.done <- result{response: response, offset: offsets[i], total: len(items), err: err}
		}
	}()
}
