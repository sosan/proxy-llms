package controllers

import (
	"fmt"
	"net/http"
	"strings"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// HandleProcess handles POST /api/process.
func (a *App) HandleProcess(w http.ResponseWriter, r *http.Request) {
	payload, err := utils.ParseRequestBody(r)
	if err != nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, err.Error(), nil)
		return
	}
	processID, err := a.Proc.Start(r.Context(), payload)
	if err != nil {
		logger.Error("Process Start Error: %v", err)
		utils.WriteAPIResponse(w, http.StatusInternalServerError, false, nil,
			"Failed to start process: "+err.Error(), nil)
		return
	}
	origin := requestOrigin(r)
	utils.WriteAPIResponse(w, http.StatusOK, true, map[string]any{
		"processId":    processID,
		"statusUrl":    origin + "/api/status/" + processID,
		"streamUrl":    origin + "/api/stream/" + processID,
		"websocketUrl": origin + "/api/websocket/" + processID,
	}, nil, nil)
}

func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + host
}

// HandleStatus handles GET /api/status/:processId.
func (a *App) HandleStatus(w http.ResponseWriter, r *http.Request) {
	processID := r.PathValue("processId")
	if processID == "" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Process ID not specified in URL", nil)
		return
	}
	response, ok := a.Proc.Status(processID)
	if !ok {
		response = utils.CreateResponse(true, types.ProcessState{Status: "pending", Progress: 0}, nil)
	}
	utils.WriteJSON(w, http.StatusOK, response, nil)
}

// HandleStreamProcess handles GET /api/stream/:processId. The original emits
// exactly one SSE event and immediately closes the stream.
func (a *App) HandleStreamProcess(w http.ResponseWriter, r *http.Request) {
	processID := r.PathValue("processId")
	if processID == "" {
		http.Error(w, "Process ID not specified in URL", http.StatusBadRequest)
		return
	}
	event, ok := a.Proc.SnapshotEvent(processID)
	if !ok {
		event = "data: " + jsonLine(map[string]any{
			"status": "error", "message": "Failed to get initial status.",
		}) + "\n\n"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(event))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// HandleWebSocket handles GET /api/websocket/:processId. It implements the
// minimal RFC 6455 handshake and text-frame protocol with the standard library.
func (a *App) HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	processID := r.PathValue("processId")
	if processID == "" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Process ID not specified in URL", nil)
		return
	}
	events, unsubscribe := a.Proc.Subscribe(processID)
	defer unsubscribe()

	conn, err := upgradeWebSocket(w, r)
	if err != nil {
		http.Error(w, fmt.Sprintf("WebSocket Connection Error: %v", err), http.StatusInternalServerError)
		return
	}
	defer conn.Close()

	go conn.ReadLoop()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			if err := conn.WriteText(jsonLine(event)); err != nil {
				return
			}
		}
	}
}
