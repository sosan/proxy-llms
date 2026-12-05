package controllers

import (
	"net/http"
	"strings"
	"time"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/utils"
)

// HandleChatCompletions handles POST /:proxyToken/v1/chat/completions.
func (a *App) HandleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var collector *metrics.Collector
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("Application Error: %v", rec)
			utils.WriteAPIResponse(w, http.StatusInternalServerError, false, nil,
				"Internal Server Error: "+errorText(rec), nil)
		}
	}()

	payload, err := utils.ParseRequestBody(r)
	if err != nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, err.Error(), nil)
		return
	}
	if !a.enforceContextLimits(w, payload) {
		return
	}
	model := payload.Model()
	if model == "" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Model not specified in request body", nil)
		return
	}
	providerDC := extractProviderFromModel(model)
	if providerDC == nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil,
			"Invalid model format. Expected \"provider/model\"", nil)
		return
	}
	providerConfig, ok := config.ProviderConfigs[*providerDC]
	dynamicResolved := false
	if !ok {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil,
			`Unknown provider: "`+*providerDC+`". Supported: `+config.SupportedProviders(), nil)
		return
	}
	if _, resolveErr := config.ResolveModel(providerConfig, model); resolveErr != nil {
		if dynModel, ok := a.dynamicProviderModel(*providerDC, model); ok {
			providerConfig = cloneProviderConfig(providerConfig)
			alias := strings.TrimPrefix(model, *providerDC+"/")
			providerConfig.Models[alias] = dynModel
			providerConfig.ModelOrder = append(providerConfig.ModelOrder, alias)
			dynamicResolved = true
		}
	}
	provider, err := providers.GetProviderByName(a.Cfg, *providerDC, a.Limiter)
	if err != nil {
		writeChatError(w, err, nil)
		return
	}
	transformed, err := provider.TransformRequest(payload, providerConfig)
	if err != nil {
		writeChatError(w, err, nil)
		return
	}
	if *providerDC == "nvidia" {
		if err := applyDeepSeekThinking(transformed, payload, model); err != nil {
			writeChatError(w, apierror.New(err.Error(), http.StatusBadRequest, "invalid_reasoning_effort", err.Error(), nil), nil)
			return
		}
		normalizeNvidiaReasoningEffort(transformed, model)
	}
	resolvedModel := "unknown"
	if m, ok := transformed["model"].(string); ok && m != "" {
		resolvedModel = m
	}
	modelFormat := config.ResolveModelFormat(model)
	defaults, hasDefaults := config.ResolveModelDefaults(model)
	if !hasDefaults && !dynamicResolved {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil,
			"Invalid model format. Expected \"provider/model\"", nil)
		return
	}
	endpoint := defaults.Endpoint
	if endpoint == "" {
		if modelFormat == "anthropic" {
			endpoint = "/messages"
		} else {
			endpoint = "/chat/completions"
		}
	}
	finalPayload := applyPayloadMiddlewares(transformed, a.Cfg, modelFormat, a.compressStore)

	gctx := a.applyGinapseContext(r, finalPayload)
	isStream := finalPayload.Stream()
	id := requestID()
	if gctx != nil {
		logger.Debug("[ginapse] session=%s project=%s", gctx.SessionID, gctx.Project)
	}
	maxTokens := 0.0
	if v, ok := finalPayload.MaxTokens(); ok {
		maxTokens = v
	}
	collector = metrics.NewCollector(a.Store, a.Cfg, id, resolvedModel, *providerDC, isStream, maxTokens)
	collector.OnMetrics = a.trackMetrics
	collector.OnTrace = a.recordTrace
	collector.ObserveInput(finalPayload)
	attachTraceContext(w, r, collector)
	upstreamCtx := tracing.WithRequest(r.Context(), collector.Trace())

	if isStream {
		logger.Debug("[chat] entering streaming path (requestId=%s model=%s provider=%s endpoint=%s)",
			id, resolvedModel, *providerDC, endpoint)
		upstream, err := provider.MakeStreamRequest(upstreamCtx, endpoint, finalPayload)
		if err != nil {
			if _, ok := err.(*apierror.Error); !ok {
				err = apierror.New(err.Error(), http.StatusBadGateway, "upstream_network_error",
					"Could not reach the upstream provider. Retry the request in a few seconds.", nil)
			}
			writeChatError(w, err, collector)
			return
		}
		collector.SetUpstreamStatus(upstream.StatusCode)
		if upstream.Body == nil {
			writeChatError(w, apierror.New("Upstream returned a streaming response without a body",
				http.StatusBadGateway, "upstream_empty_stream",
				"Upstream returned an empty stream. Retry the request in a few seconds.", nil), collector)
			return
		}
		defer upstream.Body.Close()
		retry := func() (*http.Response, error) {
			return provider.MakeStreamRequest(upstreamCtx, endpoint, finalPayload)
		}
		proxySSE(w, upstream, collector,
			time.Duration(a.Cfg.NIMStreamIdleTimeoutMs)*time.Millisecond, false, retry)
		return
	}

	response, err := provider.MakeRequest(upstreamCtx, endpoint, finalPayload, modelFormat)
	if err != nil {
		writeChatError(w, err, collector)
		return
	}
	collector.RecordNonStreaming(http.StatusOK, response, nil)

	if gctx != nil && gctx.DoEnd && a.ginapseBaseURL() != "" {
		go a.ginapseSessionEnd(gctx.SessionID)
	}
	utils.WriteAPIResponse(w, http.StatusOK, true, response, nil, nil)
}
