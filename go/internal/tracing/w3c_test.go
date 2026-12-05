package tracing

import (
	"net/http"
	"strings"
	"testing"
)

func TestParseTraceparentValid(t *testing.T) {
	traceID, parent, sampled, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || traceID != "4bf92f3577b34da6a3ce929d0e0e4736" || parent != "00f067aa0ba902b7" || !sampled {
		t.Fatalf("got %q %q %v %v", traceID, parent, sampled, ok)
	}
	_, _, sampled, ok = ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00")
	if !ok || sampled {
		t.Fatalf("flags 00 should be unsampled: %v %v", sampled, ok)
	}
}

func TestParseTraceparentInvalid(t *testing.T) {
	cases := []string{
		"",
		"garbage",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7",          // missing flags
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra", // extra segment
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",       // version ff invalid
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",       // all-zero trace id
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",       // all-zero parent
		"00-4bf92f3577b34da6a3ce929d0e0e473g-00f067aa0ba902b7-01",       // non-hex
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0g",       // non-hex flags
	}
	for _, c := range cases {
		if _, _, _, ok := ParseTraceparent(c); ok {
			t.Fatalf("expected invalid for %q", c)
		}
	}
}

func TestFromHeaders(t *testing.T) {
	if tc := FromHeaders(http.Header{}); tc != nil {
		t.Fatalf("no header should give nil, got %+v", tc)
	}
	h := http.Header{}
	h.Set("traceparent", "not-a-traceparent")
	if tc := FromHeaders(h); tc != nil {
		t.Fatalf("invalid traceparent must be dropped, got %+v", tc)
	}
	h.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	h.Set("tracestate", "vendor=abc")
	h.Set("baggage", "secret=should-not-be-read")
	tc := FromHeaders(h)
	if tc == nil {
		t.Fatal("valid traceparent should parse")
	}
	if tc.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || tc.ParentSpanID != "00f067aa0ba902b7" || !tc.Sampled {
		t.Fatalf("bad parse: %+v", tc)
	}
	if len(tc.SpanID) != 16 || tc.SpanID == tc.ParentSpanID {
		t.Fatalf("span id must be fresh 16-hex, got %q", tc.SpanID)
	}
	if tc.TraceState != "vendor=abc" {
		t.Fatalf("tracestate must pass through, got %q", tc.TraceState)
	}
	if strings.Contains(tc.TraceState, "secret") {
		t.Fatal("baggage must never be read")
	}
}

func TestUpstreamHeaders(t *testing.T) {
	tc := &TraceContext{TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", ParentSpanID: "00f067aa0ba902b7", SpanID: "abcdef0123456789", Sampled: true, TraceState: "v=1"}
	h := tc.UpstreamHeaders()
	want := "00-4bf92f3577b34da6a3ce929d0e0e4736-abcdef0123456789-01"
	if h["traceparent"] != want {
		t.Fatalf("upstream traceparent = %q, want %q", h["traceparent"], want)
	}
	if h["tracestate"] != "v=1" {
		t.Fatalf("tracestate = %q", h["tracestate"])
	}
	tc.Sampled = false
	if got := tc.Traceparent(); !strings.HasSuffix(got, "-00") {
		t.Fatalf("unsampled flags = %q", got)
	}
	tc.TraceState = ""
	if _, ok := tc.UpstreamHeaders()["tracestate"]; ok {
		t.Fatal("empty tracestate must not be sent")
	}
}

func TestRequestUpstreamHeaders(t *testing.T) {
	r := New("req-1", "m", "nvidia", false)
	if r.UpstreamHeaders() != nil {
		t.Fatal("no trace context -> nil headers")
	}
	tc := &TraceContext{TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "abcdef0123456789"}
	r.SetTraceContext(tc)
	if got := r.UpstreamHeaders()["traceparent"]; got != "00-4bf92f3577b34da6a3ce929d0e0e4736-abcdef0123456789-00" {
		t.Fatalf("got %q", got)
	}
	rec := r.Snapshot()
	if rec.TraceID != tc.TraceID || rec.SpanID != tc.SpanID {
		t.Fatalf("snapshot missing trace ids: %+v", rec)
	}
}
