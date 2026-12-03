// Package apierror defines the provider error type that preserves upstream
// status codes and response headers.
package apierror

import (
	"fmt"
)

// Error is the Go equivalent of the TypeScript ProviderError class.
type Error struct {
	Message         string
	Status          int
	Code            string
	PublicMessage   string
	ResponseHeaders map[string]string
}

// New builds a provider error. code and publicMessage default to sensible
// values when empty, matching the TypeScript constructor defaults.
func New(message string, status int, code string, publicMessage string, headers map[string]string) *Error {
	if code == "" {
		code = "provider_error"
	}
	if publicMessage == "" {
		publicMessage = message
	}
	return &Error{
		Message:         message,
		Status:          status,
		Code:            code,
		PublicMessage:   publicMessage,
		ResponseHeaders: headers,
	}
}

func (e *Error) Error() string { return e.Message }

// ProviderFields exposes the error fields to utils.BuildErrorResponse without
// creating an import cycle.
func (e *Error) ProviderFields() (int, string, string, map[string]string) {
	return e.Status, e.Code, e.PublicMessage, e.ResponseHeaders
}

// As returns the *Error inside err, if present.
func As(err error) (*Error, bool) {
	if err == nil {
		return nil, false
	}
	if pe, ok := err.(*Error); ok {
		return pe, true
	}
	return nil, false
}

// Format is used by logger.error.
func (e *Error) String() string {
	return fmt.Sprintf("ProviderError[%s %d]: %s", e.Code, e.Status, e.Message)
}
