package controllers

import (
	"io"
	"net/http"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/utils"
)

// HandleHealth handles GET /health.
func HandleHealth(w http.ResponseWriter, _ *http.Request) {
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	utils.WriteAPIResponse(w, http.StatusOK, true, map[string]any{
		"status":    "healthy",
		"timestamp": now,
		"version":   "1.0.0",
	}, nil, nil)
}

// HandleRoot handles GET /.
func HandleRoot(w http.ResponseWriter, _ *http.Request) {
	utils.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"}, nil)
}

// HandleProbe returns a handler for HEAD/OPTIONS requests.
func HandleProbe(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", allow)
		w.WriteHeader(http.StatusNoContent)
	}
}

// HandleStop handles POST /stop (a placeholder in the original code).
func HandleStop(w http.ResponseWriter, _ *http.Request) {
	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]any{"status": "stopped", "cancelled_count": 0},
		"error":   nil,
	}, nil)
}

// HandleCountTokens handles POST /:token/v1/messages/count_tokens.
func HandleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || !utils.IsJSONObject(body) {
		utils.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "data": nil, "error": "Invalid JSON body",
		}, nil)
		return
	}
	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    map[string]any{"input_tokens": 0, "output_tokens": 0},
		"error":   nil,
	}, nil)
}

// HandleModels handles GET /:token/v1/models.
func HandleModels(w http.ResponseWriter, _ *http.Request) {
	utils.WriteJSON(w, http.StatusOK, config.CreateAllModelsList(), nil)
}

// HandleOpenAIModels is the (unregistered) legacy endpoint.
func HandleOpenAIModels(w http.ResponseWriter, _ *http.Request) {
	utils.WriteJSON(w, http.StatusOK, config.CreateModelsList("nvidia"), nil)
}

// HandleClaudeModels is the (unregistered) legacy endpoint.
func HandleClaudeModels(w http.ResponseWriter, _ *http.Request) {
	utils.WriteJSON(w, http.StatusOK, config.CreateModelsList("claude"), nil)
}
