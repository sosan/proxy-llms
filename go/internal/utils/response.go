// Package utils holds small helpers shared by controllers and providers.
package utils

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"proxy-llms-go/internal/types"
)

// CreateResponse builds the standard API response envelope.
func CreateResponse(success bool, data any, err any) types.APIResponse {
	return types.APIResponse{
		Success:   success,
		Data:      data,
		Error:     err,
		Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
}

// WriteJSON writes a JSON response with the given status and headers.
func WriteJSON(w http.ResponseWriter, status int, value any, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// WriteAPIResponse writes a CreateResponse envelope.
func WriteAPIResponse(w http.ResponseWriter, status int, success bool, data any, err any, headers map[string]string) {
	WriteJSON(w, status, CreateResponse(success, data, err), headers)
}

// AsMap converts a decoded JSON value to a map when possible.
func AsMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// IsJSONObject reports whether the bytes are a JSON object.
func IsJSONObject(body []byte) bool {
	var raw any
	return json.Unmarshal(body, &raw) == nil && raw != nil
}

// ParseRequestBody parses a JSON request body into a generic payload.
func ParseRequestBody(r *http.Request) (types.Payload, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return nil, errors.New("Invalid or missing request body: expected valid JSON")
	}
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errors.New("Invalid or missing request body: expected valid JSON")
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("Request body must be a non-null JSON object")
	}
	return types.Payload(m), nil
}

// BuildErrorResponse extracts status, public message and headers from an error,
// mirroring buildErrorResponse in controllers/chat.ts.
func BuildErrorResponse(err error) (status int, publicMessage string, errorData any, headers map[string]string) {
	status = 500
	publicMessage = "Provider error: " + err.Error()
	// ProviderError is detected through duck typing to avoid an import cycle.
	type providerErr interface {
		error
		ProviderFields() (int, string, string, map[string]string)
	}
	if p, ok := err.(providerErr); ok {
		st, code, pub, hdrs := p.ProviderFields()
		status = st
		publicMessage = pub
		retryAfter := ""
		if hdrs != nil {
			retryAfter = hdrs["Retry-After"]
		}
		d := map[string]any{"code": code, "status": st}
		if retryAfter != "" {
			d["retry_after"] = retryAfter
			if hdrs == nil {
				hdrs = map[string]string{}
			}
			hdrs["Retry-After"] = retryAfter
		}
		errorData = d
		headers = hdrs
	} else {
		errorData = nil
	}
	return
}
