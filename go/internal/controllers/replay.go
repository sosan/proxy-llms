package controllers

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/utils"
)

// Replay semantics (HarnessRouter UHP subset):
//
//   - Idempotency-Key header: same key + same body replays the cached
//     non-streaming response (or waits for the in-flight one); a different
//     body with the same key is a 409. Streaming requests are never replayed
//     (SSE cannot be re-served to a second client): a repeated key on a
//     stream gets 409, in-flight or not.
//   - Without the header, RESPONSE_CACHE_ENABLED caches non-streaming 200
//     responses by exact body hash and replays them with X-Cache: hit.
//
// Replayed and deduplicated requests never reach the handler, so they never
// touch the provider rate limiter: retries do not consume slots.
const (
	replayTTL        = 10 * time.Minute
	replayMaxEntries = 512
	replayMaxBody    = 64 << 20 // same cap as utils.ParseRequestBody
)

type replayEntry struct {
	fingerprint string
	stream      bool
	done        chan struct{} // closed when the owning request finished
	status      int
	header      http.Header
	body        []byte
	expiresAt   time.Time
	elem        *list.Element
}

func (e *replayEntry) finished() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// ReplayStore is a TTL + LRU bounded map of in-flight and completed requests.
type ReplayStore struct {
	mu      sync.Mutex
	entries map[string]*replayEntry
	lru     *list.List // front = most recently used
	now     func() time.Time
}

func NewReplayStore() *ReplayStore {
	return &ReplayStore{
		entries: make(map[string]*replayEntry),
		lru:     list.New(),
		now:     time.Now,
	}
}

type replayAction int

const (
	replayRun      replayAction = iota // no entry: this request owns a new one
	replayReplay                       // completed cacheable entry: replay it
	replayConflict                     // 409: key reused with different body, or stream
	replayWait                         // in-flight non-stream entry: wait for done
)

// acquire returns the entry and what the caller should do. The stream flag is
// part of the entry but not of the fingerprint: a retry that flips stream is
// still the same request.
func (s *ReplayStore) acquire(key, fingerprint string, stream bool) (*replayEntry, replayAction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	if e, ok := s.entries[key]; ok {
		if e.fingerprint != fingerprint {
			return e, replayConflict
		}
		if e.stream {
			// Streams are never replayed; a repeated key is a conflict whether
			// the first stream is still running or already finished.
			return e, replayConflict
		}
		if e.finished() {
			if e.body != nil {
				s.lru.MoveToFront(e.elem)
				return e, replayReplay
			}
			// The first request failed: nothing to replay, start over.
			s.removeLocked(key, e)
		} else {
			return e, replayWait
		}
	}
	e := &replayEntry{
		fingerprint: fingerprint,
		stream:      stream,
		done:        make(chan struct{}),
		expiresAt:   s.now().Add(replayTTL),
	}
	e.elem = s.lru.PushFront(e)
	s.entries[key] = e
	s.evictLocked()
	return e, replayRun
}

// finish closes the entry and, for a cacheable response (200, non-stream),
// stores status/headers/body for replay.
func (s *ReplayStore) finish(e *replayEntry, status int, header http.Header, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !e.finished() {
		if status == http.StatusOK && !e.stream && len(body) > 0 {
			e.status = status
			e.header = header.Clone()
			e.body = append([]byte(nil), body...)
		}
		e.expiresAt = s.now().Add(replayTTL)
		close(e.done)
	}
	s.lru.MoveToFront(e.elem)
}

func (s *ReplayStore) sweepLocked() {
	now := s.now()
	for key, e := range s.entries {
		if e.finished() && now.After(e.expiresAt) {
			s.removeLocked(key, e)
		}
	}
}

func (s *ReplayStore) evictLocked() {
	for s.lru.Len() > replayMaxEntries {
		// Evict the oldest finished entry; in-flight entries must stay so
		// their waiters can still observe done.
		for elem := s.lru.Back(); elem != nil; elem = elem.Prev() {
			e := elem.Value.(*replayEntry)
			if e.finished() {
				for key, v := range s.entries {
					if v == e {
						s.removeLocked(key, e)
						break
					}
				}
				break
			}
		}
		if s.lru.Len() > replayMaxEntries {
			// Everything left is in-flight; stop evicting.
			return
		}
	}
}

func (s *ReplayStore) removeLocked(key string, e *replayEntry) {
	delete(s.entries, key)
	s.lru.Remove(e.elem)
}

// fingerprintBody hashes the canonical JSON of the body with the stream flag
// removed, so a retry that flips stream still matches. ok=false when the body
// is not a JSON object.
func fingerprintBody(body []byte) (fingerprint string, stream bool, ok bool) {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", false, false
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return "", false, false
	}
	stream, _ = m["stream"].(bool)
	delete(m, "stream")
	canon, err := json.Marshal(m) // map keys marshal sorted: deterministic
	if err != nil {
		return "", false, false
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), stream, true
}

// replayRecorder buffers a non-streaming response so it can be cached, while
// passing bytes through to the client unchanged.
type replayRecorder struct {
	http.ResponseWriter
	status  int
	header  http.Header
	body    bytes.Buffer
	wroteHd bool
}

func (r *replayRecorder) WriteHeader(code int) {
	if r.wroteHd {
		return
	}
	r.wroteHd = true
	r.status = code
	r.header = r.ResponseWriter.Header().Clone()
	r.ResponseWriter.WriteHeader(code)
}

func (r *replayRecorder) Write(b []byte) (int, error) {
	if !r.wroteHd {
		r.WriteHeader(http.StatusOK)
	}
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

func (r *replayRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// withReplay wraps a chat endpoint with Idempotency-Key / exact-match replay.
func (a *App) withReplay(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, replayMaxBody+1))
		if err != nil || len(body) > replayMaxBody {
			r.Body = io.NopCloser(bytes.NewReader(body))
			next(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		fingerprint, stream, ok := fingerprintBody(body)
		if !ok {
			next(w, r)
			return
		}

		storeKey := ""
		idemKey := ""
		if a.Cfg.IdempotencyEnabled {
			idemKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
			if idemKey != "" {
				storeKey = "idem:" + idemKey
			}
		}
		if storeKey == "" && a.Cfg.ResponseCacheEnabled && !stream {
			storeKey = "hash:" + fingerprint
		}
		if storeKey == "" {
			next(w, r)
			return
		}

		ent, action := a.replay.acquire(storeKey, fingerprint, stream)
		switch action {
		case replayReplay:
			a.writeReplay(w, ent, storeKey)
			return
		case replayConflict:
			a.writeReplayConflict(w, ent, idemKey)
			return
		case replayWait:
			select {
			case <-ent.done:
			case <-r.Context().Done():
				utils.WriteAPIResponse(w, http.StatusServiceUnavailable, false, nil,
					"Idempotent request still in flight", nil)
				return
			}
			ent, action = a.replay.acquire(storeKey, fingerprint, stream)
			if action == replayReplay {
				a.writeReplay(w, ent, storeKey)
				return
			}
			if action == replayConflict {
				a.writeReplayConflict(w, ent, idemKey)
				return
			}
			// action == replayRun: the first attempt failed, retry as owner.
		}

		if stream {
			// Streams are only deduplicated in-flight (409 above); the response
			// itself is passed through unbuffered.
			defer a.replay.finish(ent, 0, nil, nil)
			next(w, r)
			return
		}
		rec := &replayRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rec, r)
		a.replay.finish(ent, rec.status, rec.header, rec.body.Bytes())
	}
}

func (a *App) writeReplay(w http.ResponseWriter, ent *replayEntry, storeKey string) {
	for k, vs := range ent.header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if strings.HasPrefix(storeKey, "idem:") {
		w.Header().Set("X-Idempotency-Replayed", "true")
	} else {
		w.Header().Set("X-Cache", "hit")
	}
	logger.Debug("[replay] serving cached response key=%s status=%d bytes=%d", storeKey, ent.status, len(ent.body))
	w.WriteHeader(ent.status)
	_, _ = w.Write(ent.body)
}

func (a *App) writeReplayConflict(w http.ResponseWriter, ent *replayEntry, idemKey string) {
	msg := "Idempotency-Key reused with a different request body"
	if ent.stream {
		msg = "Idempotency-Key already used by a streaming request; streams cannot be replayed"
	}
	logger.Debug("[replay] 409 conflict key=%q stream=%v", idemKey, ent.stream)
	utils.WriteAPIResponse(w, http.StatusConflict, false, nil, msg, nil)
}
