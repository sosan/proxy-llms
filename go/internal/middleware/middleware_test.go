package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"proxy-llms-go/internal/logger"
)

func TestAuthFailureIsLogged(t *testing.T) {
	logger.Configure(false, false, false)
	before := len(logger.Tail(10_000))
	h := Auth("secret", nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/wrong/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d", rec.Code)
	}
	lines := logger.Tail(10_000)
	if len(lines) <= before {
		t.Fatal("no log line was recorded")
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "[auth] Unauthorized") || !strings.Contains(last, "/***/v1/models") {
		t.Fatalf("unexpected log line: %q", last)
	}
	if strings.Contains(last, "secret") || strings.Contains(last, "wrong") {
		t.Fatal("log line leaked the attempted token")
	}
}

func TestRedactPathKeepsPublicRoutes(t *testing.T) {
	if got := RedactPath("/health"); got != "/health" {
		t.Fatalf("RedactPath(/health)=%q", got)
	}
	if got := RedactPath("/metrics/providers"); got != "/metrics/providers" {
		t.Fatalf("RedactPath=%q", got)
	}
	if got := RedactPath("/v1/models"); got != "/v1/models" {
		t.Fatalf("RedactPath=%q", got)
	}
	if got := RedactPath("/secret-token/v1/chat/completions"); got != "/***/v1/chat/completions" {
		t.Fatalf("RedactPath must redact token routes, got %q", got)
	}
}

func TestRedactToken(t *testing.T) {
	if got := RedactToken("/abc123/v1/chat/completions"); got != "/***/v1/chat/completions" {
		t.Fatalf("RedactToken=%q", got)
	}
	if got := RedactToken("/health"); got != "/***" {
		t.Fatalf("RedactToken=%q", got)
	}
}
