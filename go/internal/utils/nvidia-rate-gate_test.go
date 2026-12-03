package utils

import (
	"strings"
	"testing"
)

func TestThrowRateLimitedIsLocalNotUpstream(t *testing.T) {
	err := ThrowRateLimited(ReservationResponse{
		Granted:    false,
		RetryAfter: "42",
		Headers:    map[string]string{"X-RateLimit-Reason": "circuit_open"},
	}, nil)
	if err.Code != "local_rate_limited" {
		t.Fatalf("code=%q, want local_rate_limited", err.Code)
	}
	if !strings.Contains(err.Message, "LOCAL") || !strings.Contains(err.Message, "no request sent") {
		t.Fatalf("message must state this was a local denial: %q", err.Message)
	}
	if err.ResponseHeaders["X-RateLimit-Reason"] != "circuit_open" {
		t.Fatalf("reason header missing: %v", err.ResponseHeaders)
	}
}
