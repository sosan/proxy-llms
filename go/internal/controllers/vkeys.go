package controllers

import (
	"net/http"
	"strings"
	"time"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/middleware"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// keyWindow is a fixed 60-second sliding window counter for one virtual key.
type keyWindow struct {
	count   int
	resetAt time.Time
}

// virtualKeyFor returns the virtual key matching the authenticated key name,
// or nil for the master key / unauthenticated requests.
func (a *App) virtualKeyFor(name string) *types.VirtualKey {
	if name == "" || name == middleware.MasterKeyName {
		return nil
	}
	for i := range a.Cfg.VirtualKeys {
		if a.Cfg.VirtualKeys[i].Name == name {
			return &a.Cfg.VirtualKeys[i]
		}
	}
	return nil
}

// allowKey enforces the per-virtual-key rate limit. The master key and keys
// with rpm <= 0 are unlimited. Returns false when the request must be denied
// with 429.
func (a *App) allowKey(name string) bool {
	vk := a.virtualKeyFor(name)
	if vk == nil || vk.RequestsPerMinute <= 0 {
		return true
	}
	now := time.Now()
	a.vkMu.Lock()
	w := a.vkWindows[name]
	if w == nil || now.After(w.resetAt) {
		w = &keyWindow{resetAt: now.Add(time.Minute)}
		a.vkWindows[name] = w
	}
	w.count++
	allowed := w.count <= vk.RequestsPerMinute
	a.vkMu.Unlock()
	if !allowed {
		logger.Warn("[vkey] rate limit exceeded key=%s rpm=%d", name, vk.RequestsPerMinute)
	}
	return allowed
}

// keyAllowsModel reports whether the virtual key may call the given model.
// An empty Models list allows everything; otherwise the model (or any of its
// fallback candidates) must carry one of the allowed prefixes.
func keyAllowsModel(vk *types.VirtualKey, candidates []string) bool {
	if vk == nil || len(vk.Models) == 0 {
		return true
	}
	for _, model := range candidates {
		for _, prefix := range vk.Models {
			if model == prefix || strings.HasPrefix(model, strings.TrimSuffix(prefix, "/")+"/") || strings.HasPrefix(model, prefix) {
				return true
			}
		}
	}
	return false
}

// enforceVirtualKey applies the per-key rate limit and model allowlist for the
// authenticated key. It writes the error response and returns false when the
// request must not proceed.
func (a *App) enforceVirtualKey(w http.ResponseWriter, r *http.Request, candidates []string) bool {
	name := middleware.KeyName(r)
	if name == "" {
		return true
	}
	vk := a.virtualKeyFor(name)
	if vk == nil {
		return true // master key: no per-key limits
	}
	if !keyAllowsModel(vk, candidates) {
		logger.Warn("[vkey] model not allowed key=%s", name)
		utils.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "model not allowed for this API key"}, nil)
		return false
	}
	if !a.allowKey(name) {
		w.Header().Set("Retry-After", "60")
		utils.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded for this API key"}, nil)
		return false
	}
	return true
}
