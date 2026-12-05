package utils

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"proxy-llms-go/internal/apierror"
)

// HashNvidiaAPIKey returns the lower-case hex SHA-256 digest of an API key.
func HashNvidiaAPIKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

// ReservationResponse is the response of the in-memory rate gate.
type ReservationResponse struct {
	Granted    bool              `json:"granted"`
	RetryAfter string            `json:"retryAfter,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
}

// ThrowRateLimited builds the local ProviderError returned when a rate gate
// blocks an upstream dispatch or slot reservation.
func ThrowRateLimited(reservation ReservationResponse, responseHeaders map[string]string) *apierror.Error {
	headers := map[string]string{}
	for k, v := range responseHeaders {
		headers[k] = v
	}
	for k, v := range reservation.Headers {
		headers[k] = v
	}
	retryAfter := reservation.RetryAfter
	if retryAfter == "" {
		retryAfter = headers["Retry-After"]
	}
	if retryAfter == "" {
		retryAfter = headers["retry-after"]
	}
	if retryAfter != "" {
		headers["Retry-After"] = retryAfter
	}
	message := "NVIDIA LOCAL rate limit reached. Retry after the indicated delay."
	switch headers["X-RateLimit-Reason"] {
	case "circuit_open":
		message = "NVIDIA LOCAL circuit breaker is open after an upstream rate limit response. No request was sent; retry after the indicated delay."
	case "queue_full":
		message = "NVIDIA LOCAL rate limit queue is full. No request was sent; retry after the indicated delay."
	case "quota_full", "upstream_ceiling":
		message = "NVIDIA LOCAL request limit is reached. No request was sent; retry after the indicated delay."
	case "concurrency_limit":
		message = "NVIDIA LOCAL concurrency limit is reached. No request was sent; retry after the indicated delay."
	}
	return apierror.New(
		"NVIDIA LOCAL rate gate denial — no request sent to NVIDIA API", 429,
		"local_rate_limited",
		message,
		headers,
	)
}

// ParseRetryAfterMs parses a numeric-seconds or HTTP-date Retry-After header.
func ParseRetryAfterMs(retryAfter string) (int64, bool) {
	if retryAfter == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseFloat(strings.TrimSpace(retryAfter), 64); err == nil && seconds >= 0 {
		return int64(seconds * 1000), true
	}
	if t, err := http.ParseTime(retryAfter); err == nil {
		d := t.UnixMilli() - time.Now().UnixMilli()
		if d < 0 || math.IsNaN(float64(d)) {
			d = 0
		}
		return d, true
	}
	return 0, false
}
