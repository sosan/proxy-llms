// Package compress is a native Go port of the core compression transforms of
// headroom (https://github.com/headroomlabs-ai/headroom): SmartCrusher (JSON),
// CodeCompressor (AST) and TextCrusher (BM25), plus the CCR store that makes
// compression reversible. The ML tier (Kompress-v2-base ONNX, magika) is
// intentionally out of scope: this port implements the deterministic lexical
// path, which is what headroom-core builds with `default-features = false`.
package compress

import (
	"sync"
	"time"

	"github.com/zeebo/blake3"
)

// CCR contract mirrors headroom-core/src/ccr/mod.rs: BLAKE3 of the payload,
// first 24 hex chars, rendered as `<<ccr:HASH>>`.
const (
	ccrKeyLen       = 24
	ccrDefaultCap   = 1000
	ccrDefaultTTL   = 30 * time.Minute
	ccrMaxLifetimeX = 8 // absolute max lifetime = TTL * 8, sliding idle window
)

// ComputeKey returns the canonical 24-hex CCR key for payload (BLAKE3 prefix).
func ComputeKey(payload []byte) string {
	sum := blake3.Sum256(payload) // [32]byte; first 12 bytes hex-encode to 24 chars
	const hexdigits = "0123456789abcdef"
	out := make([]byte, ccrKeyLen)
	for i := range ccrKeyLen {
		b := sum[i/2]
		if i%2 == 0 {
			out[i] = hexdigits[b>>4]
		} else {
			out[i] = hexdigits[b&0xf]
		}
	}
	return string(out)
}

// MarkerFor renders the standard `<<ccr:HASH>>` marker.
func MarkerFor(hash string) string { return "<<ccr:" + hash + ">>" }

type ccrEntry struct {
	payload   string
	inserted  time.Time
	lastTouch time.Time
}

// CcrStore is a process-local CCR backend: bounded, sliding-TTL, matching
// headroom's InMemoryCcrStore semantics (default capacity 1000, TTL 30m,
// max lifetime 8x TTL).
type CcrStore struct {
	mu       sync.Mutex
	entries  map[string]ccrEntry
	capacity int
	ttl      time.Duration
	now      func() time.Time // for tests
}

func NewCcrStore() *CcrStore {
	return &CcrStore{entries: make(map[string]ccrEntry), capacity: ccrDefaultCap, ttl: ccrDefaultTTL, now: time.Now}
}

// Put stashes payload under hash, evicting the least-recently-touched entry
// when at capacity. Re-storing the same hash is idempotent.
func (s *CcrStore) Put(hash, payload string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.entries) >= s.capacity {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, e := range s.entries {
			if first || e.lastTouch.Before(oldest) {
				oldestKey, oldest, first = k, e.lastTouch, false
			}
		}
		delete(s.entries, oldestKey)
	}
	s.entries[hash] = ccrEntry{payload: payload, inserted: now, lastTouch: now}
}

// Get returns the payload for hash, or false if missing/expired. A hit
// restarts the idle clock; entries older than 8x TTL are gone for good.
func (s *CcrStore) Get(hash string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[hash]
	if !ok {
		return "", false
	}
	now := s.now()
	if now.Sub(e.lastTouch) > s.ttl || now.Sub(e.inserted) > s.ttl*ccrMaxLifetimeX {
		delete(s.entries, hash)
		return "", false
	}
	e.lastTouch = now
	s.entries[hash] = e
	return e.payload, true
}

// Len reports the number of live entries (informational).
func (s *CcrStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Stash stores payload and returns its marker, the common compress path.
func (s *CcrStore) Stash(payload string) string {
	key := ComputeKey([]byte(payload))
	s.Put(key, payload)
	return MarkerFor(key)
}
