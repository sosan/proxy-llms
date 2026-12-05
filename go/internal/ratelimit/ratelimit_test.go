package ratelimit

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/storage"
	"proxy-llms-go/internal/types"
)

const testNow int64 = 1_700_000_000_000

func newTestLimiter() *Limiter {
	l := New(types.Config{})
	l.nowFn = func() int64 { return testNow }
	l.jitterFn = func() float64 { return 0 }
	return l
}

func TestReserveSchedulingAndHeaders(t *testing.T) {
	l := newTestLimiter()
	// The first slot starts immediately: max(now, 0 + slotDelay) == now.
	first, err := l.Reserve(context.Background(), "nvidia")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if !first.Allowed || first.Reason != ReasonScheduled || first.DelayMs != 0 || first.ScheduledAt != testNow {
		t.Fatalf("unexpected first reservation: %+v", first)
	}
	if first.Token == "" {
		t.Fatal("expected a lease token")
	}
	l.InflightDone("nvidia", first.Token)

	// The next slot is spaced by minRetryDelayMs and carries the rate headers.
	r, err := l.Reserve(context.Background(), "nvidia")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if !r.Allowed || r.Reason != ReasonScheduled {
		t.Fatalf("expected scheduled reservation, got %+v", r)
	}
	if r.DelayMs != 2500 || r.ScheduledAt != testNow+2500 {
		t.Fatalf("unexpected schedule: delay=%v at=%d", r.DelayMs, r.ScheduledAt)
	}
	want := map[string]string{
		"Retry-After":           "3",
		"RateLimit-Reset":       "1700000003",
		"X-RateLimit-Limit":     "32",
		"X-RateLimit-Remaining": "0",
		"X-RateLimit-Reset":     "1700000003",
		"X-RateLimit-Delay-Ms":  "2500",
	}
	for k, v := range want {
		if r.Headers[k] != v {
			t.Errorf("header %s = %q, want %q", k, r.Headers[k], v)
		}
	}
	if r.RetryAfter != "3" {
		t.Errorf("RetryAfter = %q", r.RetryAfter)
	}
}

func TestQuotaFullAndEnvOverride(t *testing.T) {
	l := newTestLimiter()
	// Fill the 60 s window directly: 32 sequential reservations would exceed
	// the 30 s max queue delay because of the 2.5 s slot spacing.
	for i := 0; i < 32; i++ {
		l.slots = append(l.slots, float64(testNow))
	}
	r, _ := l.Reserve(context.Background(), "nvidia")
	if r.Allowed || r.Reason != ReasonQuotaFull {
		t.Fatalf("expected quota_full, got %+v", r)
	}
	if r.DelayMs != 60_000 || int64(r.ScheduledAt) != testNow+60_000 {
		t.Fatalf("unexpected quota wait: %+v", r)
	}
	if r.Headers["X-RateLimit-Reason"] != ReasonQuotaFull {
		t.Errorf("missing rejection reason: %+v", r.Headers)
	}

	// NVIDIA_MAX_REQUESTS_PER_MINUTE overrides the quota and the effective
	// X-RateLimit-Limit header (the local budget the client must respect).
	l2 := New(types.Config{NVMaxRequestsPerMinute: "2"})
	l2.nowFn = func() int64 { return testNow }
	l2.jitterFn = func() float64 { return 0 }
	for i := 0; i < 2; i++ {
		r, _ := l2.Reserve(context.Background(), "nvidia")
		if !r.Allowed {
			t.Fatalf("reservation %d unexpectedly rejected: %+v", i, r)
		}
		l2.InflightDone("nvidia", r.Token)
	}
	r2, _ := l2.Reserve(context.Background(), "nvidia")
	if r2.Reason != ReasonQuotaFull || r2.Headers["X-RateLimit-Limit"] != "2" {
		t.Fatalf("env override not applied correctly: %+v", r2)
	}
	if l2.Status("nvidia").Config.RequestsPerMinute != 2 {
		t.Error("status should report the env-overridden rpm")
	}
}

func TestReserveWithCostAndChargeExtra(t *testing.T) {
	l := newTestLimiter()
	// A request carrying two tool results consumes three slots at once.
	r, err := l.ReserveWithCost(context.Background(), "nvidia", 3)
	if err != nil || !r.Allowed || len(l.slots) != 3 {
		t.Fatalf("cost reservation: %+v %v slots=%d", r, err, len(l.slots))
	}
	l.InflightDone("nvidia", r.Token)

	// Generated tool calls are charged after the response.
	l.ChargeExtra("nvidia", 2)
	if len(l.slots) != 5 {
		t.Fatalf("extra charges not recorded: %d", len(l.slots))
	}
	// One more single request still fits in the 32/min budget.
	if r, _ := l.Reserve(context.Background(), "nvidia"); !r.Allowed {
		t.Fatalf("budget consumed too early: %+v", r)
	}
	if got := l.Status("nvidia").Config.RequestsPerMinute; got != 32 {
		t.Fatalf("rpm=%d want 32", got)
	}
}

func TestReserveWithCostExceedingWholeWindowDoesNotPanic(t *testing.T) {
	// Regression: cost > rpm with an empty window made pruned[0] panic with
	// "index out of range [0] with length 0" (e.g. a message carrying more
	// tool_results than the rpm budget).
	l := New(types.Config{NVMaxRequestsPerMinute: "4"})
	l.nowFn = func() int64 { return testNow }
	l.jitterFn = func() float64 { return 0 }

	r, err := l.ReserveWithCost(context.Background(), "nvidia", 10)
	if err != nil {
		t.Fatalf("ReserveWithCost: %v", err)
	}
	if r.Allowed || r.Reason != ReasonQuotaFull {
		t.Fatalf("expected quota_full denial, got %+v", r)
	}
	if r.DelayMs != 60_000 || int64(r.ScheduledAt) != testNow+60_000 {
		t.Fatalf("unexpected quota wait on empty window: %+v", r)
	}
}

func TestCircuitTTLOverride(t *testing.T) {
	l := New(types.Config{NIMCircuitTTLms: 60_000})
	if got := l.CircuitTTL("nvidia"); got != 60_000 {
		t.Fatalf("CircuitTTL=%d want 60000", got)
	}
	if got := New(types.Config{}).CircuitTTL("nvidia"); got != 2_400_000 {
		t.Fatalf("default CircuitTTL=%d want 2400000 (40 min NIM penalty)", got)
	}
}

func TestExpiredCircuitIsClosedDurably(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "rate.duckdb"))
	if err != nil {
		t.Fatalf("open DuckDB: %v", err)
	}
	defer db.Close()

	clk := testNow
	l, err := NewWithDB(types.Config{NIMMaxQueueDelayMs: 60_000}, db)
	if err != nil {
		t.Fatalf("NewWithDB: %v", err)
	}
	l.SetClockForTest(func() int64 { return clk })
	l.jitterFn = func() float64 { return 0 }

	l.OpenCircuit("nvidia", 1_000)
	before, err := NewWithDB(types.Config{}, db)
	if err != nil {
		t.Fatalf("restart before expiry: %v", err)
	}
	before.SetClockForTest(func() int64 { return clk })
	if !before.Status("nvidia").CircuitBreaker.Open {
		t.Fatal("restart before expiry must keep the circuit open")
	}

	clk += 2_000
	if _, err := l.Reserve(context.Background(), "nvidia"); err != nil {
		t.Fatalf("reserve after expiry: %v", err)
	}
	after, err := NewWithDB(types.Config{}, db)
	if err != nil {
		t.Fatalf("restart after expiry: %v", err)
	}
	after.SetClockForTest(func() int64 { return clk })
	if until, ok := after.circuits["nvidia"]; ok {
		t.Fatalf("restart replayed a circuit that already expired: openUntil=%d", until)
	}

	// The dispatch gate must close an expired circuit durably too.
	l.OpenCircuit("nvidia", 1_000)
	clk += 2_000
	if ok, _, reason := l.TryDispatch("nvidia"); !ok || reason != "" {
		t.Fatalf("dispatch after expiry: ok=%v reason=%q", ok, reason)
	}
	afterDispatch, err := NewWithDB(types.Config{}, db)
	if err != nil {
		t.Fatalf("restart after dispatch: %v", err)
	}
	afterDispatch.SetClockForTest(func() int64 { return clk })
	if until, ok := afterDispatch.circuits["nvidia"]; ok {
		t.Fatalf("dispatch gate did not close the circuit durably: openUntil=%d", until)
	}
}

// A cancelled request must not keep charging the local window after a restart.
func TestRefundedSlotsAreNotRestoredOnRestart(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "rate.duckdb"))
	if err != nil {
		t.Fatalf("open DuckDB: %v", err)
	}
	defer db.Close()

	clk := time.Now().UnixMilli()
	l, err := NewWithDB(types.Config{NIMSlotDelayMs: 2500}, db)
	if err != nil {
		t.Fatalf("NewWithDB: %v", err)
	}
	l.SetClockForTest(func() int64 { return clk })
	l.jitterFn = func() float64 { return 0 }

	res, err := l.ReserveWithCost(context.Background(), "nvidia", 2)
	if err != nil || !res.Allowed {
		t.Fatalf("reserve: %+v err=%v", res, err)
	}
	if got := l.DebugSnapshot("nvidia").Used; got != 2 {
		t.Fatalf("used after reserve=%d want 2", got)
	}
	l.RefundReservation("nvidia", res.Token, res.ScheduledAt, 2)
	if got := l.DebugSnapshot("nvidia").Used; got != 0 {
		t.Fatalf("used after refund=%d want 0", got)
	}
	if got := l.DebugSnapshot("nvidia").Inflight; got != 0 {
		t.Fatalf("inflight after refund=%d want 0", got)
	}

	restarted, err := NewWithDB(types.Config{NIMSlotDelayMs: 2500}, db)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	restarted.SetClockForTest(func() int64 { return clk })
	if got := restarted.DebugSnapshot("nvidia").Used; got != 0 {
		t.Fatalf("restart restored refunded slots: used=%d", got)
	}
}

// Closing an already expired circuit is a cleanup: a failed DuckDB write must
// not latch storageFailed and deny every later request.
func TestCircuitClosePersistenceFailureIsBestEffort(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "rate.duckdb"))
	if err != nil {
		t.Fatalf("open DuckDB: %v", err)
	}
	defer db.Close()
	l, err := NewWithDB(types.Config{}, db)
	if err != nil {
		t.Fatalf("NewWithDB: %v", err)
	}
	db.Close() // simulate a failed durable write for the cleanup event
	l.persistBestEffort([]storage.RateEvent{{TimestampMs: testNow, Provider: "nvidia", Event: "circuit_close"}}, "circuit_close")
	if l.storageFailed != nil {
		t.Fatalf("failed circuit_close write must not latch storage failure: %v", l.storageFailed)
	}
}

// A repeated real 429 (e.g. an in-flight request landing just after the
// breaker opened) must not restart the penalty clock. NIM's 40-minute ban
// restarts on every call that reaches it, so a resetting breaker would
// never recover.
func TestOpenCircuitDoesNotRestartDeadline(t *testing.T) {
	l := newTestLimiter()
	l.OpenCircuit("nvidia", 5000)
	first := int64(l.circuits["nvidia"])
	l.nowFn = func() int64 { return first - 1000 } // 4 s after opening, still open
	l.OpenCircuit("nvidia", 5000)
	if got := l.circuits["nvidia"]; got != first {
		t.Fatalf("deadline moved from %d to %d on repeated 429", first, int64(got))
	}
	r, _ := l.Reserve(context.Background(), "nvidia")
	if r.Allowed || r.Reason != ReasonCircuitOpen || r.DelayMs != 1000 {
		t.Fatalf("circuit should still close in 1000ms, got %+v", r)
	}
	// Once the deadline really passed, a new 429 may open a new window.
	l.nowFn = func() int64 { return int64(first) + 100 }
	l.OpenCircuit("nvidia", 5000)
	if got := l.circuits["nvidia"]; got <= first {
		t.Fatalf("expired circuit should reopen: deadline %d, first %d", int64(got), first)
	}
}

func TestCircuitBreaker(t *testing.T) {
	l := newTestLimiter()
	l.OpenCircuit("nvidia", 5000)
	r, _ := l.Reserve(context.Background(), "nvidia")
	if r.Allowed || r.Reason != ReasonCircuitOpen || r.DelayMs != 5000 {
		t.Fatalf("expected circuit_open for 5000ms, got %+v", r)
	}
	if r.Headers["X-RateLimit-Reason"] != ReasonCircuitOpen {
		t.Errorf("missing reason header: %+v", r.Headers)
	}
	if !l.Status("nvidia").CircuitBreaker.Open {
		t.Fatal("status should report open circuit")
	}
	l.CloseCircuit("nvidia")
	if r, _ := l.Reserve(context.Background(), "nvidia"); !r.Allowed {
		t.Fatalf("expected reservation after close, got %+v", r)
	}
}

func TestConcurrencyAndInflightDone(t *testing.T) {
	l := newTestLimiter()
	tokens := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		r, _ := l.Reserve(context.Background(), "nvidia")
		tokens = append(tokens, r.Token)
	}
	r, _ := l.Reserve(context.Background(), "nvidia")
	if r.Allowed || r.Reason != ReasonConcurrencyLimit || r.DelayMs != 2800 {
		t.Fatalf("expected concurrency_limit with 2800ms delay, got %+v", r)
	}
	l.InflightDone("nvidia", tokens[0])
	if r, _ := l.Reserve(context.Background(), "nvidia"); !r.Allowed {
		t.Fatalf("expected reservation after release, got %+v", r)
	}
	if l.Status("nvidia").Concurrency.Inflight != 3 {
		t.Errorf("unexpected inflight count: %+v", l.Status("nvidia").Concurrency)
	}
}

func TestQueueFull(t *testing.T) {
	key := "testqueue"
	config.ProviderConfigs[key] = types.ProviderConfig{RateLimit: &types.RateLimitConfig{
		RequestsPerMinute: 100, MinRetryDelayMs: 2500, MaxQueueDelayMs: 1000,
		JitterMs: 100, CircuitBreakerTTL: 1000, MaxConcurrent: 3,
	}}
	defer delete(config.ProviderConfigs, key)
	l := newTestLimiter()
	if r, _ := l.Reserve(context.Background(), key); !r.Allowed {
		t.Fatalf("first reservation failed: %+v", r)
	}
	l.nowFn = func() int64 { return testNow + 1000 }
	r, _ := l.Reserve(context.Background(), key)
	if r.Allowed || r.Reason != ReasonQueueFull {
		t.Fatalf("expected queue_full, got %+v", r)
	}
}

func TestLeaseExpirySweep(t *testing.T) {
	l := newTestLimiter()
	for i := 0; i < 3; i++ {
		if r, _ := l.Reserve(context.Background(), "nvidia"); !r.Allowed {
			t.Fatalf("reservation %d failed: %+v", i, r)
		}
	}
	l.nowFn = func() int64 { return testNow + 1_000_001 }
	if r, _ := l.Reserve(context.Background(), "nvidia"); !r.Allowed {
		t.Fatalf("leases should have been swept: %+v", r)
	}
	if l.Status("nvidia").Concurrency.Inflight != 1 {
		t.Errorf("stale leases not swept: %+v", l.Status("nvidia").Concurrency)
	}
}

func TestStatusJSONShape(t *testing.T) {
	l := newTestLimiter()
	l.OpenCircuit("nvidia", 4000)
	if r, _ := l.Reserve(context.Background(), "nvidia"); r.Allowed {
		t.Fatal("circuit should block")
	}
	status := l.Status("nvidia")
	if status.Provider != "nvidia" || status.SlidingWindow.WindowMs != 60_000 {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.CircuitBreaker.OpenUntil == nil || status.CircuitBreaker.RemainingMs != 4000 {
		t.Fatalf("unexpected circuit status: %+v", status.CircuitBreaker)
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"provider", "timestamp", "slidingWindow", "concurrency", "circuitBreaker", "config"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing JSON field %s in %s", key, data)
		}
	}
	window, ok := decoded["slidingWindow"].(map[string]any)
	if !ok || window["oldestSlot"] != nil {
		t.Errorf("unexpected sliding window: %v", window)
	}
	if next, _ := window["nextSlot"].(string); !strings.HasSuffix(next, "Z") {
		t.Errorf("nextSlot is not ISO: %q", next)
	}
}

func TestReserveDoesNotSleep(t *testing.T) {
	l := New(types.Config{})
	start := time.Now()
	if r, err := l.Reserve(context.Background(), "nvidia"); err != nil || !r.Allowed {
		t.Fatalf("Reserve failed: %+v %v", r, err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("Reserve slept for %v", elapsed)
	}
}

func TestCanceledContext(t *testing.T) {
	l := newTestLimiter()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Reserve(ctx, "nvidia"); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestTryDispatchHardCeiling(t *testing.T) {
	l := New(types.Config{NVMaxRequestsPerMinute: "2"})
	l.nowFn = func() int64 { return testNow }
	for i := 0; i < 2; i++ {
		if ok, _, reason := l.TryDispatch("nvidia"); !ok || reason != "" {
			t.Fatalf("dispatch %d denied: ok=%v reason=%q", i, ok, reason)
		}
	}
	ok, delayMs, reason := l.TryDispatch("nvidia")
	if ok || reason != ReasonUpstreamCeiling || delayMs <= 0 {
		t.Fatalf("third dispatch should be blocked by ceiling: ok=%v delay=%.0f reason=%q", ok, delayMs, reason)
	}
	// A real 429 opens the circuit: even a dispatch with free ceiling is blocked.
	l.OpenCircuit("nvidia", 5000)
	if ok, _, reason := l.TryDispatch("nvidia"); ok || reason != ReasonCircuitOpen {
		t.Fatalf("in-flight dispatch after 429 must be blocked: ok=%v reason=%q", ok, reason)
	}
	// Past both windows, dispatches are allowed again.
	l.nowFn = func() int64 { return testNow + 60_001 }
	if ok, _, reason := l.TryDispatch("nvidia"); !ok {
		t.Fatalf("dispatch after window should be allowed: reason=%q", reason)
	}
}
