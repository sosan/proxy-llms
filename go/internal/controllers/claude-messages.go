package controllers

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"time"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/transformers"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// HandleClaudeMessages handles POST /:proxyToken/v1/messages.
func (a *App) HandleClaudeMessages(w http.ResponseWriter, r *http.Request) {
	payload, err := utils.ParseRequestBody(r)
	if err != nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, err.Error(), nil)
		return
	}
	if !a.enforceContextLimits(w, payload) {
		return
	}
	claudeModel := payload.Model()
	if claudeModel == "" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Model not specified in request body", nil)
		return
	}
	mappedModel := config.ResolveAnthropicModel(a.Cfg, claudeModel)
	if mappedModel == "" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Mapped model is empty", nil)
		return
	}
	if mappedModel == claudeModel {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "not supported", nil)
		return
	}
	providerDC := extractProviderFromModel(mappedModel)
	if providerDC == nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil,
			"Invalid model format. Expected \"provider/model\"", nil)
		return
	}
	providerConfig, ok := config.ProviderConfigs[*providerDC]
	if !ok {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil,
			`Unknown provider: "`+*providerDC+`". Supported: `+config.SupportedProviders(), nil)
		return
	}
	format := config.ResolveModelFormat(claudeModel)
	if format != "openai" && format != "anthropic" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil,
			`Provider "`+*providerDC+`" format "`+format+`" is not supported by the /messages endpoint.`, nil)
		return
	}

	var generic types.Payload
	if format == "openai" {
		generic = transformers.ClaudeToOpenAI(payload)
	} else {
		generic = payload.Clone()
	}
	generic.SetModel(mappedModel)
	// Keep tools/tool_choice whenever the harness sent them. A model-level
	// supportsToolCalling flag is metadata, not a reason to silently drop the
	// client's tool definitions: NIM may still accept them for tool calls.
	finalPayload := applyPayloadMiddlewares(generic, a.Cfg, format, a.compressStore)
	provider, err := providers.GetProviderByName(a.Cfg, *providerDC, a.Limiter)
	if err != nil {
		writeClaudeError(w, err, nil)
		return
	}
	transformed, err := provider.TransformRequest(finalPayload, providerConfig)
	if err != nil {
		writeClaudeError(w, err, nil)
		return
	}
	model := "unknown"
	if m, ok := transformed["model"].(string); ok && m != "" {
		model = m
	}
	isStream := transformed.Stream()
	collector := metrics.NewCollector(a.Store, a.Cfg, requestID(), model, *providerDC, isStream, 0)
	collector.OnMetrics = a.trackMetrics
	collector.OnTrace = a.recordTrace
	collector.ObserveInput(transformed)
	r = r.WithContext(tracing.WithRequest(r.Context(), collector.Trace()))

	endpoint := ""
	if defaults, ok := config.ResolveModelDefaults(mappedModel); ok {
		endpoint = defaults.Endpoint
	}
	if endpoint == "" {
		if format == "anthropic" && providerConfig.AlterEndpoint != "" {
			endpoint = providerConfig.AlterEndpoint
		} else {
			endpoint = providerConfig.Endpoint
		}
	}

	if isStream {
		a.streamClaudeResponse(w, r, provider, endpoint, transformed, format, providerConfig.Endpoint, collector)
		return
	}

	upstreamJSON, err := provider.MakeRequest(r.Context(), endpoint, transformed, format)
	if err != nil {
		writeClaudeError(w, err, collector)
		return
	}
	collector.RecordNonStreaming(http.StatusOK, upstreamJSON, nil)
	claudeResponse := transformers.OpenAIToClaude(utils.AsMap(upstreamJSON))
	utils.WriteJSON(w, http.StatusOK, claudeResponse, nil)
}

func (a *App) streamClaudeResponse(
	w http.ResponseWriter,
	r *http.Request,
	provider providers.Provider,
	endpoint string,
	payload types.Payload,
	format string,
	configFormat string,
	collector *metrics.Collector,
) {
	upstream, err := provider.MakeStreamRequest(r.Context(), endpoint, payload)
	if err != nil {
		writeClaudeError(w, err, collector)
		return
	}
	collector.SetUpstreamStatus(upstream.StatusCode)
	if upstream.Body == nil {
		writeClaudeError(w, apierror.New("Provider returned an empty stream", http.StatusBadGateway,
			"upstream_empty_stream", "Provider returned an empty stream. Retry the request in a few seconds.", nil), collector)
		return
	}
	defer upstream.Body.Close()

	converter := transformers.NewStreamConverter()
	upstream.Body = newIdleTimeoutReader(upstream.Body,
		time.Duration(a.Cfg.NIMStreamIdleTimeoutMs)*time.Millisecond)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(upstream.StatusCode)
	flusher, _ := w.(http.Flusher)
	// Flush headers immediately so the client sees the 200 + SSE headers at
	// once instead of waiting for the first upstream line.
	if flusher != nil {
		flusher.Flush()
	}
	scanner := bufio.NewScanner(upstream.Body)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	scratch := make([]byte, 0, 64*1024) // reused per line: one Write, no per-line alloc
	for scanner.Scan() {
		line := scanner.Text()
		collector.ProcessSSELine(line)
		if format == "openai" {
			for _, event := range converter.ProcessLine(line) {
				_, _ = io.WriteString(w, event)
			}
		} else if format == "anthropic" {
			_, _ = w.Write(append(append(scratch[:0], line...), '\n'))
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if err := scanner.Err(); err != nil {
		kind := "upstream_stream_read_error"
		if errors.Is(err, ErrStreamIdle) {
			kind = "stream_idle_timeout"
		}
		logger.Warn("[stream] upstream stream interrupted: %v", err)
		writeStreamErrorEventAs(w, flusher, err.Error(), true, kind)
		collector.RecordStreaming(upstream.StatusCode, &metrics.ErrorInfo{Type: kind, Message: err.Error()})
		return
	}
	if !collector.StreamFinished() {
		message := "Upstream stream ended before its terminal marker"
		writeStreamErrorEvent(w, flusher, message, true)
		collector.RecordStreaming(upstream.StatusCode, &metrics.ErrorInfo{Type: "incomplete_stream", Message: message})
		return
	}
	collector.Flush(upstream.StatusCode)
	if format == "openai" {
		for _, event := range converter.Finish() {
			_, _ = io.WriteString(w, event)
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func isEmptyArray(v any) bool {
	arr, ok := v.([]any)
	return !ok || len(arr) == 0
}
