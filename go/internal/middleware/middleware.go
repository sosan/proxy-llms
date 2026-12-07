// Package middleware implements the CORS and proxy-token authentication
// middlewares of the TypeScript app.
package middleware

import (
	"context"
	"crypto/subtle"
	"net/http"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// ctxKeyName carries the authenticated API key name ("master" for the
// PROXY_API_KEY, or the virtual key's name) down to the controllers.
type ctxKeyName struct{}

// MasterKeyName is the context value used when the master PROXY_API_KEY
// authenticated the request.
const MasterKeyName = "master"

// WithKeyName returns a request context carrying the authenticated key name.
func WithKeyName(r *http.Request, name string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKeyName{}, name))
}

// KeyName returns the authenticated API key name, or "" when unset.
func KeyName(r *http.Request) string {
	if name, ok := r.Context().Value(ctxKeyName{}).(string); ok {
		return name
	}
	return ""
}

// CORS mirrors Hono's default cors() middleware.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions && r.Header.Get("Origin") != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET,HEAD,PUT,POST,DELETE,PATCH")
			if h := r.Header.Get("Access-Control-Request-Headers"); h != "" {
				w.Header().Set("Access-Control-Allow-Headers", h)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Auth validates the first non-empty path segment against PROXY_API_KEY or any
// virtual key. When the master key is empty and no virtual keys exist,
// authentication is disabled (matching proxy-auth.ts). On success the key name
// is stored in the request context (see KeyName).
func Auth(apiKey string, vkeys []types.VirtualKey, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiKey == "" && len(vkeys) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		segments := splitPath(r.URL.Path)
		name := ""
		if len(segments) > 0 {
			if apiKey != "" && equal(segments[0], apiKey) {
				name = MasterKeyName
			} else {
				for i := range vkeys {
					if equal(segments[0], vkeys[i].Key) {
						name = vkeys[i].Name
						break
					}
				}
			}
		}
		if name == "" {
			// Never log the token itself: the first path segment IS the
			// attempted token, so redact it before logging.
			logger.Error("[auth] Unauthorized: %s %s from %s", r.Method, RedactToken(r.URL.Path), r.RemoteAddr)
			utils.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthorized"}, nil)
			return
		}
		next.ServeHTTP(w, WithKeyName(r, name))
	})
}

// AuthPath applies Auth only to the /:proxyToken/v1/... routes, leaving the
// public /health, /metrics, /api and /stop routes untouched.
func AuthPath(apiKey string, vkeys []types.VirtualKey, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segments := splitPath(r.URL.Path)
		// Two shapes are protected: /:token/v1/... and the tokenless harness
		// form /v1/... (only usable when PROXY_API_KEY is unset).
		protected := false
		if len(segments) >= 3 && segments[1] == "v1" {
			protected = contains(segments[2], "chat", "messages", "models")
		} else if len(segments) >= 2 && segments[0] == "v1" {
			protected = contains(segments[1], "chat", "messages", "models")
		}
		if !protected {
			next.ServeHTTP(w, r)
			return
		}
		Auth(apiKey, vkeys, next).ServeHTTP(w, r)
	})
}

func contains(value string, options ...string) bool {
	for _, opt := range options {
		if value == opt {
			return true
		}
	}
	return false
}

func equal(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// publicFirstSegments are route prefixes that never carry the proxy token.
var publicFirstSegments = []string{"health", "metrics", "api", "debug", "stop", "v1"}

// RedactPath redacts the first path segment only when it is not a known public
// prefix, so access logs keep /health or /metrics readable while token routes
// never leak credentials.
func RedactPath(path string) string {
	segments := splitPath(path)
	if len(segments) == 0 {
		return path
	}
	if contains(segments[0], publicFirstSegments...) {
		return path
	}
	return RedactToken(path)
}

// RedactToken replaces the first path segment (the proxy token, valid or not)
// with a placeholder so logs never contain credentials.
func RedactToken(path string) string {
	segments := splitPath(path)
	if len(segments) == 0 {
		return path
	}
	redacted := "***"
	for _, seg := range segments[1:] {
		redacted += "/" + seg
	}
	return "/" + redacted
}

func splitPath(path string) []string {
	out := []string{}
	cur := ""
	for i := range len(path) {
		if path[i] == '/' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(path[i])
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
