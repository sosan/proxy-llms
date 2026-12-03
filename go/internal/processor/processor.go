// Package processor ports src/durable-objects/processor.ts to an in-process
// async job manager. States live in memory and subscribers receive a snapshot
// immediately followed by every state transition.
package processor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

const (
	StatusPending    = "pending"
	StatusProcessing = "processing"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"

	subscriberBuffer = 32
)

// Manager holds all async process states and their subscribers.
type Manager struct {
	mu        sync.RWMutex
	cfg       types.Config
	limiter   *ratelimit.Limiter
	processes map[string]*process
}

type process struct {
	state       types.ProcessState
	subscribers map[*subscriber]struct{}
}

type subscriber struct {
	ch     chan types.APIResponse
	closed bool
}

// New creates a manager. The limiter is forwarded to provider construction.
func New(cfg types.Config, limiter *ratelimit.Limiter) *Manager {
	return &Manager{
		cfg:       cfg,
		limiter:   limiter,
		processes: make(map[string]*process),
	}
}

// Start stores a pending process and runs the upstream work asynchronously.
// The returned ID is the process ID used by status/stream/websocket endpoints.
func (m *Manager) Start(ctx context.Context, payload types.Payload) (string, error) {
	if payload == nil {
		payload = types.Payload{}
	}
	prepared := preparePayload(payload)
	id := newUUID()

	m.mu.Lock()
	m.processes[id] = &process{
		state: types.ProcessState{
			Status:    StatusPending,
			Data:      prepared,
			StartTime: time.Now().UnixMilli(),
			Progress:  0,
		},
		subscribers: make(map[*subscriber]struct{}),
	}
	m.mu.Unlock()

	// The HTTP request context is cancelled as soon as Start returns; keep its
	// values but detach cancellation for the background job.
	go m.processAsync(context.WithoutCancel(ctx), id, prepared)
	return id, nil
}

// preparePayload mirrors ProcessorDurableObject.preparePayload: infer the
// provider from the model when the client did not specify one.
func preparePayload(payload types.Payload) types.Payload {
	if provider, ok := payload["provider"].(string); ok && provider != "" {
		return payload
	}
	model := payload.Model()
	if model == "" {
		out := payload.Clone()
		out["provider"] = "nvidia"
		out["model"] = "gpt-oss-120b"
		return out
	}

	found := "nvidia"
outer:
	for _, name := range config.ProviderOrder {
		cfg := config.ProviderConfigs[name]
		if _, ok := cfg.Models[model]; ok {
			found = name
			break
		}
		for _, fullID := range cfg.Models {
			if fullID == model {
				found = name
				break outer
			}
		}
	}
	out := payload.Clone()
	out["provider"] = found
	return out
}

func (m *Manager) processAsync(ctx context.Context, id string, payload types.Payload) {
	m.updateState(id, func(s *types.ProcessState) {
		s.Status = StatusProcessing
		s.Progress = 10
	})

	providerName, _ := payload["provider"].(string)
	if providerName == "" {
		providerName = "nvidia"
	}
	providerCfg, ok := config.ProviderConfigs[providerName]
	if !ok {
		m.fail(id, fmt.Errorf("Unknown provider config: %s", providerName))
		return
	}
	provider, err := providers.GetProviderByName(m.cfg, providerName, m.limiter)
	if err != nil {
		m.fail(id, err)
		return
	}
	transformed, err := provider.TransformRequest(payload, providerCfg)
	if err != nil {
		m.fail(id, err)
		return
	}
	format := config.ResolveModelFormat(payload.Model())
	result, err := provider.MakeRequest(ctx, providerCfg.Endpoint, transformed, format)
	if err != nil {
		m.fail(id, err)
		return
	}
	m.updateState(id, func(s *types.ProcessState) {
		s.Status = StatusCompleted
		s.Result = result
		s.CompletedAt = time.Now().UnixMilli()
		s.Progress = 100
	})
}

func (m *Manager) fail(id string, err error) {
	message := err.Error()
	if message == "" {
		message = "An unknown error occurred"
	}
	logger.Error("[processor] process %s failed: %s", id, message)
	m.updateState(id, func(s *types.ProcessState) {
		s.Status = StatusFailed
		s.Error = message
		s.FailedAt = time.Now().UnixMilli()
		s.Progress = 0
	})
}

// updateState applies a patch under the lock and broadcasts the new state.
func (m *Manager) updateState(id string, apply func(*types.ProcessState)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.processes[id]
	if p == nil {
		return
	}
	apply(&p.state)
	response := utils.CreateResponse(true, p.state, nil)
	for sub := range p.subscribers {
		if sub.closed {
			continue
		}
		// Never block the worker: drop the oldest queued event if full.
		select {
		case sub.ch <- response:
		default:
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- response:
			default:
			}
		}
	}
}

// Status returns the standard API envelope for a process. Unknown IDs yield a
// default pending state and ok=false.
func (m *Manager) Status(processID string) (types.APIResponse, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p := m.processes[processID]
	if p == nil {
		return utils.CreateResponse(true, types.ProcessState{Status: StatusPending, Progress: 0}, nil), false
	}
	return utils.CreateResponse(true, p.state, nil), true
}

// snapshotEvent mirrors the initial SSE message in controllers/process.ts.
// JSON field order matches the TypeScript object literal.
type snapshotEvent struct {
	Status   string  `json:"status"`
	Progress float64 `json:"progress"`
	Result   any     `json:"result,omitempty"`
	Error    string  `json:"error,omitempty"`
	Message  string  `json:"message"`
}

// SnapshotEvent returns the single initial SSE event. Missing processes emit
// status "connected"/progress 0, as in the TypeScript stream endpoint. The bool
// is always true because an event is always produced.
func (m *Manager) SnapshotEvent(processID string) (string, bool) {
	m.mu.RLock()
	p := m.processes[processID]
	event := snapshotEvent{Status: "connected", Progress: 0, Message: "Streaming endpoint initialized."}
	if p != nil {
		event.Status = p.state.Status
		if event.Status == "" {
			event.Status = "connected"
		}
		event.Progress = p.state.Progress
		event.Result = p.state.Result
		event.Error = p.state.Error
	}
	m.mu.RUnlock()

	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false) // JSON.stringify does not escape <, >, &
	_ = encoder.Encode(event)
	return "data: " + strings.TrimSuffix(buf.String(), "\n") + "\n\n", true
}

// Subscribe returns a buffered channel and an unsubscribe function. The first
// message is an immediate snapshot, followed by every state broadcast.
func (m *Manager) Subscribe(processID string) (<-chan types.APIResponse, func()) {
	m.mu.Lock()
	p := m.processes[processID]
	if p == nil {
		p = &process{
			state:       types.ProcessState{Status: StatusPending, Progress: 0},
			subscribers: make(map[*subscriber]struct{}),
		}
		m.processes[processID] = p
	}
	sub := &subscriber{ch: make(chan types.APIResponse, subscriberBuffer)}
	p.subscribers[sub] = struct{}{}
	sub.ch <- utils.CreateResponse(true, p.state, nil)
	m.mu.Unlock()

	unsubscribe := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if sub.closed {
			return
		}
		sub.closed = true
		if current := m.processes[processID]; current != nil {
			delete(current.subscribers, sub)
		}
		close(sub.ch)
	}
	return sub.ch, unsubscribe
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
