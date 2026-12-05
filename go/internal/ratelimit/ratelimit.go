// Package ratelimit ports src/durable-objects/do-rate-limiter.ts to an
// in-process, mutex-protected limiter. It never sleeps: Reserve only computes
// a schedule and returns the delay the caller should apply.
package ratelimit

import (
	"context"
	"crypto/rand"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/storage"
	"proxy-llms-go/internal/types"
)

const (
	windowMS   int64 = 60_000
	leaseTTLMS int64 = 1_000_000
	defaultRPM       = 25
	minRPM           = 1
	// DefaultCircuitBreakerTTL matches the 40-minute penalty NIM applies
	// after a real 429 (40 req/min quota). Any call that reaches NIM during
	// the penalty restarts it, so the breaker must stay closed for the whole
	// 40 minutes. It is overridable with NIM_CIRCUIT_TTL_MS.
	DefaultCircuitBreakerTTL int64 = 2_400_000
)

// Lock reasons mirror the TypeScript LockReason union.
const (
	ReasonCircuitOpen      = "circuit_open"
	ReasonUpstreamCeiling  = "upstream_ceiling"
	ReasonConcurrencyLimit = "concurrency_limit"
	ReasonQuotaFull        = "quota_full"
	ReasonQueueFull        = "queue_full"
	ReasonScheduled        = "scheduled"
	ReasonStorageFailure   = "storage_failure"
)

// Reservation mirrors the TypeScript LockResult. Headers are always populated
// (callers decide to emit them only on a 429, as the DO /reserve endpoint does);
// RetryAfter is a convenience copy of Headers["Retry-After"] and is not part of
// the JSON shape.
type Reservation struct {
	Allowed     bool              `json:"allowed"`
	DelayMs     float64           `json:"delayMs"`
	ScheduledAt int64             `json:"scheduledAt"`
	Reason      string            `json:"reason"`
	Token       string            `json:"token,omitempty"`
	Headers     map[string]string `json:"headers"`
	RetryAfter  string            `json:"-"`
}

// SlidingWindowStatus mirrors slidingWindow in the DO /status response.
type SlidingWindowStatus struct {
	RequestsInWindow int     `json:"requestsInWindow"`
	Limit            int     `json:"limit"`
	WindowMs         int64   `json:"windowMs"`
	OldestSlot       *string `json:"oldestSlot"`
	NextSlot         string  `json:"nextSlot"`
}

// ConcurrencyStatus mirrors concurrency in the DO /status response.
type ConcurrencyStatus struct {
	Inflight int `json:"inflight"`
	Max      int `json:"max"`
}

// CircuitBreakerStatus mirrors circuitBreaker in the DO /status response.
type CircuitBreakerStatus struct {
	Open        bool    `json:"open"`
	OpenUntil   *string `json:"openUntil"`
	RemainingMs int64   `json:"remainingMs"`
}

// ConfigStatus mirrors config in the DO /status response.
type ConfigStatus struct {
	RequestsPerMinute   int `json:"requestsPerMinute"`
	MinRetryDelayMs     int `json:"minRetryDelayMs"`
	MaxQueueDelayMs     int `json:"maxQueueDelayMs"`
	JitterMs            int `json:"jitterMs"`
	CircuitBreakerTtlMs int `json:"circuitBreakerTtlMs"`
}

// Status mirrors the JSON object returned by DO /status.
type Status struct {
	Provider       string               `json:"provider"`
	Timestamp      string               `json:"timestamp"`
	SlidingWindow  SlidingWindowStatus  `json:"slidingWindow"`
	Concurrency    ConcurrencyStatus    `json:"concurrency"`
	CircuitBreaker CircuitBreakerStatus `json:"circuitBreaker"`
	Config         ConfigStatus         `json:"config"`
}

// SlotInfo is one scheduled quota slot, used by the diagnostic endpoint/TUI.
type SlotInfo struct {
	At   string `json:"at"`
	Kind string `json:"kind"`
}

// DebugSnapshot exposes the live sliding window to the diagnostic endpoint.
type DebugSnapshot struct {
	Provider           string         `json:"provider"`
	Limit              int            `json:"limit"`
	WindowMs           int64          `json:"windowMs"`
	DispatchesInWindow int            `json:"dispatchesInWindow"`
	DispatchWindowMs   int64          `json:"dispatchWindowMs"`
	DispatchNextExpiry int64          `json:"dispatchNextExpiryMs"`
	Used               int            `json:"used"`
	Free               int            `json:"free"`
	Slots              []SlotInfo     `json:"slots"`
	ByKind             map[string]int `json:"byKind"`
	Inflight           int            `json:"inflight"`
	MaxConcurrent      int            `json:"maxConcurrent"`
	CircuitOpen        bool           `json:"circuitOpen"`
	CircuitRemainingMs int64          `json:"circuitRemainingMs"`
}

// Limiter is a single in-memory rate limiter instance. The sliding-window log
// is shared by all providers (as in the Durable Object storage); leases and
// circuit breakers are keyed by provider.
type Limiter struct {
	mu       sync.Mutex
	cfg      types.Config
	nowFn    func() int64   // injectable clock, defaults to time.Now().UnixMilli
	jitterFn func() float64 // injectable [0,1) source, defaults to crypto/rand

	slots     []float64                   // global sliding window, scheduled timestamps (ms)
	slotKinds []string                    // parallel to slots: request | tool_result | tool_call
	leases    map[string]map[string]int64 // provider -> token -> expiresAt (ms)
	circuits  map[string]int64            // provider -> openUntil (ms)
	// sent counts ACTUAL HTTP dispatches per provider in a rolling 60s window.
	// Reservations can be retried (502/503/504), so counting slots alone is
	// not enough to stay under NIM's hard 40 req/min ceiling.
	sent          map[string][]float64
	db            *storage.DB
	storageFailed error
}

// New creates a limiter using the configured providers and environment.
func New(cfg types.Config) *Limiter {
	l, _ := NewWithDB(cfg, nil)
	return l
}

// NewWithDB restores the live rate-limit state from durable events before
// accepting traffic. In-flight leases intentionally start empty after restart.
func NewWithDB(cfg types.Config, db *storage.DB) (*Limiter, error) {
	l := &Limiter{
		cfg:       cfg,
		db:        db,
		nowFn:     func() int64 { return time.Now().UnixMilli() },
		jitterFn:  cryptoUnitInterval,
		slots:     make([]float64, 0),
		slotKinds: make([]string, 0),
		leases:    make(map[string]map[string]int64),
		circuits:  make(map[string]int64),
		sent:      make(map[string][]float64),
	}
	if db == nil {
		return l, nil
	}
	events, err := db.LoadRateEvents(l.now() - windowMS)
	if err != nil {
		return nil, fmt.Errorf("restore rate-limit state: %w", err)
	}
	for _, event := range events {
		switch event.Event {
		case "slot":
			l.slots = append(l.slots, float64(event.TimestampMs))
			l.slotKinds = append(l.slotKinds, event.SlotKind)
		case "dispatch":
			l.sent[event.Provider] = append(l.sent[event.Provider], float64(event.TimestampMs))
		case "circuit_open":
			l.circuits[event.Provider] = event.CircuitTill
		case "circuit_close":
			delete(l.circuits, event.Provider)
		case "slot_refund":
			l.removeSlot(float64(event.TimestampMs), event.SlotKind, true)
		}
	}
	if len(l.slots) > 1 {
		pairs := make([]struct {
			at   float64
			kind string
		}, len(l.slots))
		for i := range l.slots {
			pairs[i] = struct {
				at   float64
				kind string
			}{l.slots[i], l.slotKinds[i]}
		}
		sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].at < pairs[j].at })
		for i := range pairs {
			l.slots[i], l.slotKinds[i] = pairs[i].at, pairs[i].kind
		}
	}
	return l, nil
}

func (l *Limiter) persistRateEvents(events []storage.RateEvent) error {
	if l.db == nil || len(events) == 0 {
		return nil
	}
	if err := l.db.InsertRateEvents(events); err != nil {
		l.storageFailed = err
		logger.Error("[ratelimit] durable state write failed; upstream dispatches disabled: %v", err)
		return err
	}
	return nil
}

// removeSlot drops one slot scheduled at "at" and returns its kind. Timestamps
// are compared with a 1ms tolerance because jitted schedules are fractional
// while the durable event stores whole milliseconds.
func (l *Limiter) removeSlot(at float64, kind string, matchKind bool) (string, bool) {
	for i, ts := range l.slots {
		if math.Abs(ts-at) > 1 {
			continue
		}
		removedKind := ""
		if i < len(l.slotKinds) {
			removedKind = l.slotKinds[i]
		}
		if matchKind && removedKind != kind {
			continue
		}
		l.slots = append(l.slots[:i], l.slots[i+1:]...)
		if i < len(l.slotKinds) {
			l.slotKinds = append(l.slotKinds[:i], l.slotKinds[i+1:]...)
		}
		return removedKind, true
	}
	return "", false
}

// RefundReservation cancels a reservation that never reached the upstream
// provider (e.g. the client cancelled while waiting for its scheduled slot).
// It releases the lease and removes the reserved slots, durably, so a restart
// does not charge the same cancelled requests again.
func (l *Limiter) RefundReservation(provider, token string, scheduledAt int64, cost int) {
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	if leases := l.leases[provider]; leases != nil {
		delete(leases, token)
	}
	slotDelay := float64(l.effectiveRateLimit(provider).MinRetryDelayMs)
	events := make([]storage.RateEvent, 0, cost)
	for i := 0; i < cost; i++ {
		at := float64(scheduledAt) + float64(i)*slotDelay
		kind, ok := l.removeSlot(at, "", false)
		if !ok {
			continue
		}
		events = append(events, storage.RateEvent{
			TimestampMs: int64(at), Provider: provider, Event: "slot_refund", SlotKind: kind,
		})
	}
	l.persistBestEffort(events, "slot_refund")
}

// persistBestEffort records bookkeeping-only events (circuit_close,
// slot_refund). A failed write must NOT latch storageFailed: those events only
// clean up state that no longer applies, so denying every later request would
// be disproportionate. The in-memory state is changed either way.
func (l *Limiter) persistBestEffort(events []storage.RateEvent, label string) {
	if l == nil || l.db == nil || len(events) == 0 {
		return
	}
	if err := l.db.InsertRateEvents(events); err != nil {
		logger.Warn("[ratelimit] could not persist %s (continuing in memory): %v", label, err)
	}
}

// cryptoUnitInterval returns a uniform float64 in [0,1) using crypto/rand,
// avoiding global math/rand state in a concurrent worker.
func cryptoUnitInterval() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	// Use the top 53 bits to build a float in [0,1).
	v := uint64(0)
	for _, x := range b[:7] {
		v = v<<8 | uint64(x)
	}
	return float64(v>>3) / float64(1<<53)
}

func (l *Limiter) now() int64 {
	if l.nowFn == nil {
		return time.Now().UnixMilli()
	}
	return l.nowFn()
}

func normalizeProvider(provider string) string {
	if provider == "" {
		return "nvidia"
	}
	return provider
}

func rateLimitFor(provider string) types.RateLimitConfig {
	if rl := config.ProviderConfigs[provider].RateLimit; rl != nil {
		return *rl
	}
	return types.RateLimitConfig{
		RequestsPerMinute: defaultRPM,
		MinRetryDelayMs:   2500,
		MaxQueueDelayMs:   30_000,
		JitterMs:          300,
		CircuitBreakerTTL: 120_000,
		MaxConcurrent:     3,
	}
}

// effectiveRateLimit applies the NIM_* env overrides for NVIDIA while keeping
// the defaults of the other providers.
func (l *Limiter) effectiveRateLimit(provider string) types.RateLimitConfig {
	rl := rateLimitFor(provider)
	if provider != "nvidia" || l == nil {
		return rl
	}
	if l.cfg.NIMSlotDelayMs > 0 {
		rl.MinRetryDelayMs = l.cfg.NIMSlotDelayMs
	}
	if l.cfg.NIMMaxQueueDelayMs > 0 {
		rl.MaxQueueDelayMs = l.cfg.NIMMaxQueueDelayMs
	}
	if l.cfg.NIMMaxConcurrent > 0 {
		rl.MaxConcurrent = l.cfg.NIMMaxConcurrent
	}
	return rl
}

// requestsPerMinute mirrors getRequestsPerMinute(p, env): a valid
// NVIDIA_MAX_REQUESTS_PER_MINUTE overrides the configured quota for every
// provider, while the X-RateLimit-Limit header still uses the configured one.
func (l *Limiter) requestsPerMinute(provider string) int {
	if raw := strings.TrimSpace(l.cfg.NVMaxRequestsPerMinute); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed >= minRPM {
			return int(math.Floor(parsed))
		}
	}
	rl := rateLimitFor(provider)
	if rl.RequestsPerMinute < minRPM {
		return defaultRPM
	}
	return rl.RequestsPerMinute
}

func configuredRPM(provider string) int {
	rl := rateLimitFor(provider)
	if rl.RequestsPerMinute < minRPM {
		return defaultRPM
	}
	return rl.RequestsPerMinute
}

func iso(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func buildHeaders(delayMs float64, scheduledAt float64, provider string, limit int, extra map[string]string) map[string]string {
	retryAfter := int64(math.Max(1, math.Ceil(delayMs/1000)))
	reset := strconv.FormatInt(int64(math.Ceil(scheduledAt/1000)), 10)
	headers := map[string]string{
		"Retry-After":           strconv.FormatInt(retryAfter, 10),
		"RateLimit-Reset":       reset,
		"X-RateLimit-Limit":     strconv.Itoa(limit),
		"X-RateLimit-Remaining": "0",
		"X-RateLimit-Reset":     reset,
		"X-RateLimit-Delay-Ms":  strconv.FormatInt(int64(math.Round(delayMs)), 10),
	}
	for k, v := range extra {
		headers[k] = v
	}
	return headers
}

func denied(delayMs, scheduledAt float64, provider string, limit int, reason string) Reservation {
	headers := buildHeaders(delayMs, scheduledAt, provider, limit, map[string]string{"X-RateLimit-Reason": reason})
	logger.Warn("[ratelimit] LOCAL DENIAL provider=%s reason=%s retryAfterMs=%.0f limit=%d — no request sent to NVIDIA API", provider, reason, delayMs, limit)
	return Reservation{
		Allowed:     false,
		DelayMs:     delayMs,
		ScheduledAt: int64(scheduledAt),
		Reason:      reason,
		Headers:     headers,
		RetryAfter:  headers["Retry-After"],
	}
}

// sweepLeases removes expired leases for a provider. Caller holds mu.
func (l *Limiter) sweepLeases(provider string, now int64) map[string]int64 {
	leases := l.leases[provider]
	if leases == nil {
		leases = make(map[string]int64)
		l.leases[provider] = leases
	}
	for token, expiresAt := range leases {
		if expiresAt <= now {
			delete(leases, token)
		}
	}
	return leases
}

// Reserve acquires one quota slot. See ReserveWithCost.
func (l *Limiter) Reserve(ctx context.Context, provider string) (Reservation, error) {
	return l.ReserveWithCost(ctx, provider, 1)
}

// ReserveWithCost evaluates all gates without sleeping. cost is the number of
// quota slots this upstream call consumes: one per HTTP request plus one extra
// per tool result the harness is sending back to NIM. A successful reservation
// returns a token the caller must release with InflightDone.
func (l *Limiter) ReserveWithCost(ctx context.Context, provider string, cost int) (Reservation, error) {
	if err := ctx.Err(); err != nil {
		return Reservation{}, err
	}
	if cost < 1 {
		cost = 1
	}
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	leases := l.sweepLeases(provider, now)
	if l.storageFailed != nil {
		return Reservation{}, fmt.Errorf("rate-limit state is not durable: %w", l.storageFailed)
	}

	rl := l.effectiveRateLimit(provider)
	rpm := l.requestsPerMinute(provider)
	limitHeader := rpm // the effective, env-overridable local budget
	slotDelay := float64(rl.MinRetryDelayMs)
	maxQueue := float64(rl.MaxQueueDelayMs)
	jitterMs := float64(rl.JitterMs)

	// 1. Circuit breaker. An expired circuit is closed in memory AND on disk:
	// circuit_open events are replayed on every restart, so leaving a stale
	// open event in DuckDB would restore a penalty that already ended.
	if openUntil, ok := l.circuits[provider]; ok && now < openUntil {
		return denied(float64(openUntil-now), float64(openUntil), provider, limitHeader, ReasonCircuitOpen), nil
	}
	if _, ok := l.circuits[provider]; ok {
		l.persistBestEffort([]storage.RateEvent{{TimestampMs: now, Provider: provider, Event: "circuit_close"}}, "circuit_close")
		delete(l.circuits, provider)
	}

	// 2. Concurrency cap (active leases).
	if len(leases) >= rl.MaxConcurrent {
		wait := slotDelay + jitterMs
		return denied(wait, float64(now)+wait, provider, limitHeader, ReasonConcurrencyLimit), nil
	}

	// 3. Sliding window quota (shared across providers). Every slot counts,
	// including the synthetic slots charged for generated tool calls.
	windowStart := float64(now - windowMS)
	pruned := make([]float64, 0, len(l.slots))
	kinds := make([]string, 0, len(l.slots))
	for i, ts := range l.slots {
		if ts >= windowStart {
			pruned = append(pruned, ts)
			kind := "request"
			if i < len(l.slotKinds) {
				kind = l.slotKinds[i]
			}
			kinds = append(kinds, kind)
		}
	}
	if len(pruned)+cost-1 >= rpm {
		// pruned may be empty when cost alone exceeds the whole window
		// (e.g. more tool_results in one message than the rpm budget):
		// never index pruned[0] unguarded.
		waitUntil := float64(now) + float64(windowMS)
		if len(pruned) > 0 {
			waitUntil = pruned[0] + float64(windowMS)
		}
		return denied(waitUntil-float64(now), waitUntil, provider, limitHeader, ReasonQuotaFull), nil
	}

	// 4. Slot scheduling with jitter. Multi-slot reservations are spaced by
	// slotDelay so a burst of tool results cannot collapse into one instant.
	jitter := 0.0
	if l.jitterFn != nil {
		jitter = l.jitterFn() * jitterMs
	}
	lastScheduledAt := 0.0
	if len(pruned) > 0 {
		lastScheduledAt = maxFloat(pruned)
	}
	earliestSlot := math.Max(float64(now), lastScheduledAt+slotDelay) + jitter
	lastSlot := earliestSlot + float64(cost-1)*slotDelay
	delayMs := earliestSlot - float64(now)
	if lastSlot-float64(now) > maxQueue {
		return denied(lastSlot-float64(now), lastSlot, provider, limitHeader, ReasonQueueFull), nil
	}

	// 5. Reserve all slots and create one in-flight lease for the HTTP call.
	rateEvents := make([]storage.RateEvent, 0, cost)
	for i := 0; i < cost; i++ {
		slotAt := earliestSlot + float64(i)*slotDelay
		kind := "request"
		if i > 0 {
			kind = "tool_result"
		}
		pruned = append(pruned, slotAt)
		kinds = append(kinds, kind)
		rateEvents = append(rateEvents, storage.RateEvent{TimestampMs: int64(slotAt), Provider: provider, Event: "slot", SlotKind: kind})
	}
	if err := l.persistRateEvents(rateEvents); err != nil {
		return Reservation{}, fmt.Errorf("could not persist rate-limit reservation: %w", err)
	}
	l.slots = pruned
	l.slotKinds = kinds
	token := newUUID()
	leases[token] = now + leaseTTLMS
	logger.Debug("[ratelimit] reserved provider=%s token=%s cost=%d delayMs=%.0f", provider, token, cost, delayMs)

	headers := buildHeaders(delayMs, earliestSlot, provider, limitHeader, nil)
	return Reservation{
		Allowed:     true,
		DelayMs:     delayMs,
		ScheduledAt: int64(earliestSlot),
		Reason:      ReasonScheduled,
		Token:       token,
		Headers:     headers,
		RetryAfter:  headers["Retry-After"],
	}, nil
}

// ChargeExtra records synthetic quota slots after the fact. NIM counts every
// request in its 40/min window; generated tool calls force the harness to send
// follow-up requests, so each tool call consumes an additional local slot and
// keeps us safely below the upstream ceiling.
func (l *Limiter) ChargeExtra(provider string, count int) {
	if l == nil || count <= 0 {
		return
	}
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := float64(l.now())
	rateEvents := make([]storage.RateEvent, 0, count)
	for i := 0; i < count; i++ {
		ts := now + float64(i)
		rateEvents = append(rateEvents, storage.RateEvent{TimestampMs: int64(ts), Provider: provider, Event: "slot", SlotKind: "tool_call"})
	}
	if err := l.persistRateEvents(rateEvents); err != nil {
		return
	}
	for i := 0; i < count; i++ {
		l.slots = append(l.slots, now+float64(i))
		l.slotKinds = append(l.slotKinds, "tool_call")
	}
	logger.Debug("[ratelimit] charged %d extra tool-call slots to %s", count, provider)
}

// InflightDone releases a lease acquired by Reserve. Unknown tokens are no-ops.
func (l *Limiter) InflightDone(provider, token string) {
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	if leases := l.leases[provider]; leases != nil {
		delete(leases, token)
	}
}

// TryDispatch is the last gate before an HTTP call actually leaves the
// process. It counts REAL dispatches (including retries of the same logical
// request) in a rolling 60s window and enforces the configured per-minute
// ceiling, which is below NIM's hard 40 req/min. It also re-checks the
// circuit breaker so a request reserved before a 429 cannot still be sent
// after the breaker opened. On success the dispatch is recorded atomically.
// Returns (allowed, retryAfterMs, reason).
func (l *Limiter) TryDispatch(provider string) (bool, float64, string) {
	return l.TryDispatchForRequest(provider, "")
}

// TryDispatchForRequest is TryDispatch with a request ID for the durable
// dispatch-count log. The count is the number of outbound attempts admitted
// by the local gate in the current rolling 60-second window.
func (l *Limiter) TryDispatchForRequest(provider, requestID string) (bool, float64, string) {
	if l == nil {
		return true, 0, ""
	}
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := float64(l.now())
	if l.storageFailed != nil {
		logger.Warn("[ratelimit] dispatch denied provider=%s reason=%s", provider, ReasonStorageFailure)
		return false, 0, ReasonStorageFailure
	}
	if openUntil, ok := l.circuits[provider]; ok && now < float64(openUntil) {
		logger.Warn("[ratelimit] NVIDIA API 429 — circuit still OPEN, blocked in-flight dispatch provider=%s until=%s — no request sent to NVIDIA", provider, iso(openUntil))
		return false, float64(openUntil) - now, ReasonCircuitOpen
	}
	// Mirror ReserveWithCost: an expired circuit must also be closed on disk so
	// a restart does not replay an open penalty that no longer applies.
	if _, ok := l.circuits[provider]; ok {
		l.persistBestEffort([]storage.RateEvent{{TimestampMs: int64(now), Provider: provider, Event: "circuit_close"}}, "circuit_close")
		delete(l.circuits, provider)
	}
	start := now - float64(windowMS)
	kept := make([]float64, 0, len(l.sent[provider])+1)
	for _, ts := range l.sent[provider] {
		if ts >= start {
			kept = append(kept, ts)
		}
	}
	ceiling := float64(l.requestsPerMinute(provider))
	if float64(len(kept)) >= ceiling {
		delay := float64(windowMS)
		if len(kept) > 0 {
			delay = kept[0] + float64(windowMS) - now
		}
		l.sent[provider] = kept
		logger.Warn("[ratelimit] UPSTREAM CEILING provider=%s sent=%d ceiling=%.0f retryAfterMs=%.0f — no request sent to NVIDIA API", provider, len(kept), ceiling, delay)
		return false, delay, ReasonUpstreamCeiling
	}
	if err := l.persistRateEvents([]storage.RateEvent{{TimestampMs: int64(now), Provider: provider, Event: "dispatch"}}); err != nil {
		return false, 0, ReasonStorageFailure
	}
	kept = append(kept, now)
	if l.sent == nil {
		l.sent = make(map[string][]float64)
	}
	l.sent[provider] = kept
	logger.Notice("[ratelimit] dispatch provider=%s requestId=%s sent=%d/%d window=60s", provider, requestID, len(kept), int(ceiling))
	return true, 0, ""
}

// SetClockForTest injects a deterministic clock. Intended only for tests of
// wait/retry behaviour that would otherwise require real 60-second waits.
func (l *Limiter) SetClockForTest(now func() int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nowFn = now
}

// MaxQueueDelayMs returns the configured upper bound for how long a request
// may wait for a local slot or dispatch ceiling.
func (l *Limiter) MaxQueueDelayMs(provider string) int {
	if l == nil {
		return 0
	}
	return l.effectiveRateLimit(normalizeProvider(provider)).MaxQueueDelayMs
}

// CircuitTTL returns the configured breaker duration for a provider.
// NIM_CIRCUIT_TTL_MS overrides the NVIDIA default (40 minutes).
func (l *Limiter) CircuitTTL(provider string) int64 {
	provider = normalizeProvider(provider)
	if provider == "nvidia" && l.cfg.NIMCircuitTTLms > 0 {
		return l.cfg.NIMCircuitTTLms
	}
	if rl := config.ProviderConfigs[provider].RateLimit; rl != nil && rl.CircuitBreakerTTL > 0 {
		return int64(rl.CircuitBreakerTTL)
	}
	return DefaultCircuitBreakerTTL
}

// OpenCircuit opens the circuit for a provider until now+ttlMs. A non-positive
// ttlMs uses CircuitTTL(provider).
func (l *Limiter) OpenCircuit(provider string, ttlMs int64) {
	provider = normalizeProvider(provider)
	if ttlMs <= 0 {
		ttlMs = l.CircuitTTL(provider)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// A second real 429 (e.g. from a request already in flight when the
	// circuit opened) must not restart the penalty clock: NIM counts every
	// call that reaches it during the ban and the ban would never end.
	if openUntil, ok := l.circuits[provider]; ok && openUntil > now {
		logger.Warn("[ratelimit] NVIDIA API 429 while circuit already OPEN provider=%s until=%s — deadline kept, no request sent to NVIDIA", provider, iso(openUntil))
		return
	}
	openUntil := now + ttlMs
	if err := l.persistRateEvents([]storage.RateEvent{{TimestampMs: now, Provider: provider, Event: "circuit_open", CircuitTill: openUntil}}); err != nil {
		return
	}
	l.circuits[provider] = openUntil
	logger.Warn("[ratelimit] NVIDIA API 429 — circuit OPEN provider=%s ttlMs=%d until=%s (no more requests to NVIDIA until then)", provider, ttlMs, iso(openUntil))
}

// CloseCircuit removes the circuit for a provider.
func (l *Limiter) CloseCircuit(provider string) {
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.circuits[provider]; ok {
		if err := l.persistRateEvents([]storage.RateEvent{{TimestampMs: l.now(), Provider: provider, Event: "circuit_close"}}); err != nil {
			return
		}
		logger.Warn("[ratelimit] circuit CLOSED provider=%s", provider)
	}
	delete(l.circuits, provider)
}

// DebugSnapshot returns the live slot grid for the diagnostic endpoint/TUI.
func (l *Limiter) DebugSnapshot(provider string) DebugSnapshot {
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	windowStart := float64(now - windowMS)
	dispatches := 0
	var nextDispatchExpiry int64
	for _, ts := range l.sent[provider] {
		if ts < windowStart {
			continue
		}
		dispatches++
		expiresAt := int64(ts) + windowMS
		if nextDispatchExpiry == 0 || expiresAt < nextDispatchExpiry {
			nextDispatchExpiry = expiresAt
		}
	}
	if nextDispatchExpiry > 0 {
		nextDispatchExpiry -= now
		if nextDispatchExpiry < 0 {
			nextDispatchExpiry = 0
		}
	}
	slots := make([]SlotInfo, 0, len(l.slots))
	byKind := map[string]int{"request": 0, "tool_result": 0, "tool_call": 0}
	for i, ts := range l.slots {
		if ts < windowStart {
			continue
		}
		kind := "request"
		if i < len(l.slotKinds) {
			kind = l.slotKinds[i]
		}
		if _, ok := byKind[kind]; !ok {
			byKind[kind] = 0
		}
		byKind[kind]++
		slots = append(slots, SlotInfo{At: iso(int64(ts)), Kind: kind})
	}
	limit := l.requestsPerMinute(provider)
	inflight := 0
	for _, expiresAt := range l.leases[provider] {
		if expiresAt > now {
			inflight++
		}
	}
	openUntil, set := l.circuits[provider]
	remaining := int64(0)
	if set && now < openUntil {
		remaining = openUntil - now
	}
	used := len(slots)
	free := limit - used
	if free < 0 {
		free = 0
	}
	return DebugSnapshot{
		Provider: provider, Limit: limit, WindowMs: windowMS,
		DispatchesInWindow: dispatches, DispatchWindowMs: windowMS,
		DispatchNextExpiry: nextDispatchExpiry,
		Used:               used, Free: free, Slots: slots, ByKind: byKind,
		Inflight: inflight, MaxConcurrent: l.effectiveRateLimit(provider).MaxConcurrent,
		CircuitOpen: remaining > 0, CircuitRemainingMs: remaining,
	}
}

// Status returns the /status view for a provider.
func (l *Limiter) Status(provider string) Status {
	provider = normalizeProvider(provider)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	windowStart := float64(now - windowMS)
	pruned := make([]float64, 0, len(l.slots))
	kinds := make([]string, 0, len(l.slots))
	for i, ts := range l.slots {
		if ts >= windowStart {
			pruned = append(pruned, ts)
			kind := "request"
			if i < len(l.slotKinds) {
				kind = l.slotKinds[i]
			}
			kinds = append(kinds, kind)
		}
	}
	l.slots, l.slotKinds = pruned, kinds
	circuitOpenUntil, circuitSet := l.circuits[provider]
	circuitOpen := circuitSet && now < circuitOpenUntil
	active := 0
	for _, expiresAt := range l.leases[provider] {
		if expiresAt > now {
			active++
		}
	}

	effective := l.effectiveRateLimit(provider)
	status := Status{
		Provider:  provider,
		Timestamp: iso(now),
		SlidingWindow: SlidingWindowStatus{
			RequestsInWindow: len(pruned),
			Limit:            l.requestsPerMinute(provider),
			WindowMs:         windowMS,
		},
		Concurrency: ConcurrencyStatus{
			Inflight: active,
			Max:      effective.MaxConcurrent,
		},
		CircuitBreaker: CircuitBreakerStatus{
			Open: circuitOpen,
		},
		Config: ConfigStatus{
			RequestsPerMinute:   l.requestsPerMinute(provider),
			MinRetryDelayMs:     effective.MinRetryDelayMs,
			MaxQueueDelayMs:     effective.MaxQueueDelayMs,
			JitterMs:            effective.JitterMs,
			CircuitBreakerTtlMs: effective.CircuitBreakerTTL,
		},
	}
	if len(pruned) > 0 {
		oldest := iso(int64(pruned[0]))
		status.SlidingWindow.OldestSlot = &oldest
		next := iso(int64(maxFloat(pruned)) + int64(effective.MinRetryDelayMs))
		status.SlidingWindow.NextSlot = next
	} else {
		status.SlidingWindow.NextSlot = iso(now)
	}
	if circuitSet {
		until := iso(circuitOpenUntil)
		status.CircuitBreaker.OpenUntil = &until
		if circuitOpen {
			status.CircuitBreaker.RemainingMs = circuitOpenUntil - now
		}
	}
	return status
}

// Snapshot returns the JSON-marshalable status; provided for controllers that
// want a map rather than the typed Status.
func (s Status) Snapshot() map[string]any {
	return map[string]any{
		"provider":       s.Provider,
		"timestamp":      s.Timestamp,
		"slidingWindow":  s.SlidingWindow,
		"concurrency":    s.Concurrency,
		"circuitBreaker": s.CircuitBreaker,
		"config":         s.Config,
	}
}

func maxFloat(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	m := values[0]
	for _, v := range values[1:] {
		if v > m {
			m = v
		}
	}
	return m
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
