package controllers

import (
	"net/http"

	"proxy-llms-go/internal/utils"
)

// HandleSlotDebug exposes the live rate-limit slot grid plus the last context
// token estimate (for the TUI).
func (a *App) HandleSlotDebug(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		provider = "nvidia"
	}
	snap := a.Limiter.DebugSnapshot(provider)
	body := map[string]any{
		"provider":             snap.Provider,
		"limit":                snap.Limit,
		"windowMs":             snap.WindowMs,
		"dispatchesInWindow":   snap.DispatchesInWindow,
		"dispatchWindowMs":     snap.DispatchWindowMs,
		"dispatchNextExpiryMs": snap.DispatchNextExpiry,
		"used":                 snap.Used,
		"free":                 snap.Free,
		"slots":                snap.Slots,
		"byKind":               snap.ByKind,
		"inflight":             snap.Inflight,
		"maxConcurrent":        snap.MaxConcurrent,
		"circuitOpen":          snap.CircuitOpen,
		"circuitRemainingMs":   snap.CircuitRemainingMs,
		"traces":               a.RecentTraces(8),
	}
	if h := a.GinapseStatus(); h != nil {
		body["ginapse"] = h
	}
	if ctx := a.LastContext(); ctx != nil {
		body["context"] = ctx
	}
	if lm := a.LastMetrics(); lm != nil {
		body["lastRequest"] = map[string]any{
			"id":             lm.RequestID,
			"model":          lm.Model,
			"provider":       lm.Provider,
			"status":         lm.UpstreamStatus,
			"stream":         lm.IsStream,
			"ttftMs":         lm.TTFTMs,
			"genMs":          lm.GenerationTimeMs,
			"totalMs":        lm.TotalProxyMs,
			"promptTokens":   lm.PromptTokens,
			"completion":     lm.CompletionTokens,
			"tokPerSec":      lm.TokensPerSecond,
			"finish":         lm.FinishReason,
			"error":          lm.ErrorType,
			"chunks":         lm.Chunks,
			"chars":          lm.Chars,
			"retries":        lm.Retries,
			"firstContentMs": lm.FirstContentMs,
			"maxGapMs":       lm.MaxGapMs,
			"upstreamMs":     lm.UpstreamMs,
			"eofKind":        lm.EOFKind,
			"upstreamId":     lm.UpstreamRequestID,
		}
	}
	utils.WriteJSON(w, http.StatusOK, body, nil)
}
