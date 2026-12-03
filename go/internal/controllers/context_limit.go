package controllers

import (
	"fmt"
	"net/http"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// LastContext returns the most recent context estimate, or nil.
func (a *App) LastContext() *utils.ContextEstimate { return a.lastContext.Load() }

// checkContextLimits guards the upstream context window by estimated tokens
func (a *App) checkContextLimits(payload types.Payload) error {
	est := utils.EstimateContext(payload, a.Cfg.NIMMaxContextTokens)
	a.lastContext.Store(&est)
	logger.Debug("[context] messages=%d estTokens=%d lastMessageTokens=%d maxTokens=%d",
		est.Messages, est.Tokens, est.LastMessageTokens, est.MaxTokens)

	if est.MaxTokens > 0 && est.Tokens > est.MaxTokens {
		return fmt.Errorf("estimated context %d tokens > %d (raise NIM_MAX_CONTEXT_TOKENS if needed; last message alone: %d tokens)",
			est.Tokens, est.MaxTokens, est.LastMessageTokens)
	}
	return nil
}

func (a *App) enforceContextLimits(w http.ResponseWriter, payload types.Payload) bool {
	if err := a.checkContextLimits(payload); err != nil {
		logger.Warn("[context] request rejected: %v", err)
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, err.Error(), nil)
		return false
	}
	return true
}
