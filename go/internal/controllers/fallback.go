package controllers

import (
	"errors"
	"net"

	"proxy-llms-go/internal/apierror"
)

// isRetryableUpstream reports whether a failed upstream attempt should trigger
// the next fallback candidate: network errors, 429 and 5xx are retryable; other
// 4xx are client errors and stop the chain.
func isRetryableUpstream(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if pe, ok := apierror.As(err); ok {
		return pe.Status == 429 || pe.Status >= 500
	}
	// Unknown error types (timeouts, context cancellation of the upstream call)
	// are treated as retryable on another provider.
	return true
}
