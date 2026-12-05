package tracing

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// TraceContext carries the W3C Trace Context of one incoming request so the
// proxy's upstream calls join the caller's trace. baggage is never read.
type TraceContext struct {
	TraceID      string // 32 lowercase hex, from the caller
	ParentSpanID string // 16 hex, the caller's span
	SpanID       string // 16 hex, this proxy's span (child of ParentSpanID)
	Sampled      bool
	TraceState   string // opaque vendor list, passed through untouched
}

// ParseTraceparent validates a W3C traceparent value
// ("version-traceid-parentid-flags"). Invalid values are rejected so the
// caller can drop them; the request itself is never refused.
func ParseTraceparent(s string) (traceID, parentID string, sampled bool, ok bool) {
	parts := strings.Split(strings.TrimSpace(s), "-")
	if len(parts) != 4 {
		return "", "", false, false
	}
	version, traceID, parentID, flags := parts[0], parts[1], parts[2], parts[3]
	if len(version) != 2 || !isHex(version) || version == "ff" {
		return "", "", false, false
	}
	if len(traceID) != 32 || !isHex(traceID) || isAllZero(traceID) {
		return "", "", false, false
	}
	if len(parentID) != 16 || !isHex(parentID) || isAllZero(parentID) {
		return "", "", false, false
	}
	if len(flags) != 2 || !isHex(flags) {
		return "", "", false, false
	}
	return strings.ToLower(traceID), strings.ToLower(parentID), flags[1]&1 == 1, true
}

// NewSpanID returns a random 16-hex span id.
func NewSpanID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand does not fail in practice; fall back to time-based.
		return hex.EncodeToString([]byte(strconv.FormatInt(time.Now().UnixNano(), 16)))[:16]
	}
	return hex.EncodeToString(b)
}

// FromHeaders extracts W3C trace context from incoming request headers.
// Returns nil when there is no traceparent or it is invalid (dropped, never
// refused). tracestate is passed through; baggage is never read.
func FromHeaders(h http.Header) *TraceContext {
	tp := h.Get("traceparent")
	if tp == "" {
		return nil
	}
	traceID, parentID, sampled, ok := ParseTraceparent(tp)
	if !ok {
		return nil
	}
	return &TraceContext{
		TraceID:      traceID,
		ParentSpanID: parentID,
		SpanID:       NewSpanID(),
		Sampled:      sampled,
		TraceState:   h.Get("tracestate"),
	}
}

// Traceparent renders the traceparent value for the proxy's own span.
func (tc *TraceContext) Traceparent() string {
	flags := "00"
	if tc.Sampled {
		flags = "01"
	}
	return "00-" + tc.TraceID + "-" + tc.SpanID + "-" + flags
}

// UpstreamHeaders returns the headers to send upstream so provider spans join
// the caller's trace: traceparent with the proxy span as parent, plus the
// untouched tracestate.
func (tc *TraceContext) UpstreamHeaders() map[string]string {
	h := map[string]string{"traceparent": tc.Traceparent()}
	if tc.TraceState != "" {
		h["tracestate"] = tc.TraceState
	}
	return h
}

func isHex(s string) bool {
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

func isAllZero(s string) bool {
	for _, c := range s {
		if c != '0' {
			return false
		}
	}
	return true
}
