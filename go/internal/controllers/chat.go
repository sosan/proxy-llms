package controllers

import (
	"net/http"
	"strings"
	"time"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/metrics"
	"proxy-llms-go/internal/middleware"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/tracing"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// chatAttempt is one resolved fallback candidate, ready to call upstream.
type chatAttempt struct {
	providerDC    string
	provider      providers.Provider
	finalPayload  types.Payload
	endpoint      string
	modelFormat   string
	resolvedModel string
	gctx          *GinapseContext
}

// prepareCandidate resolves one "provider/model" candidate into an upstream
// call. It returns an error for resolution problems (unknown provider, model
// not resolvable) that the fallback loop treats as "try the next candidate".
func (a *App) prepareCandidate(r *http.Request, payload types.Payload, model string) (*chatAttempt, error) {
	providerDC := extractProviderFromModel(model)
	if providerDC == nil {
		return nil, apierror.New("Invalid model format. Expected \"provider/model\"", http.StatusBadRequest, "invalid_model", "Invalid model format. Expected \"provider/model\"", nil)
	}
	providerConfig, ok := config.ProviderConfigs[*providerDC]
	dynamicResolved := false
	if !ok {
		return nil, apierror.New(`Unknown provider: "`+*providerDC+`". Supported: `+config.SupportedProviders(), http.StatusBadRequest, "unknown_provider", `Unknown provider: "`+*providerDC+`". Supported: `+config.SupportedProviders(), nil)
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
		return nil, err
	}
	// The payload's "model" may be a fallback list; pin it to this candidate
	// so TransformRequest sees a plain string.
	candidatePayload := payload.Clone()
	candidatePayload.SetModel(model)
	transformed, err := provider.TransformRequest(candidatePayload, providerConfig)
	if err != nil {
		return nil, err
	}
	if *providerDC == "nvidia" {
		if err := applyDeepSeekThinking(transformed, payload, model); err != nil {
			return nil, apierror.New(err.Error(), http.StatusBadRequest, "invalid_reasoning_effort", err.Error(), nil)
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
		return nil, apierror.New("Invalid model format. Expected \"provider/model\"", http.StatusBadRequest, "invalid_model", "Invalid model format. Expected \"provider/model\"", nil)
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
	return &chatAttempt{
		providerDC:    *providerDC,
		provider:      provider,
		finalPayload:  finalPayload,
		endpoint:      endpoint,
		modelFormat:   modelFormat,
		resolvedModel: resolvedModel,
		gctx:          a.applyGinapseContext(r, finalPayload),
	}, nil
}

// HandleChatCompletions handles POST /:proxyToken/v1/chat/completions.
// The "model" field may be a string or an ordered list of "provider/model"
// candidates; on a retryable upstream failure (network, 429, 5xx) the next
// candidate is tried. Streaming falls back only before the first byte is sent.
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
	candidates := payload.ModelList()
	if len(candidates) == 0 {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Model not specified in request body", nil)
		return
	}
	if !a.enforceVirtualKey(w, r, candidates) {
		return
	}

	// Resolve candidates up front; unresolvable ones are skipped so the chain
	// only contains callable attempts.
	var attempts []*chatAttempt
	var resolveErr error
	for _, candidate := range candidates {
		att, perr := a.prepareCandidate(r, payload, candidate)
		if perr != nil {
			logger.Warn("[fallback] skipping candidate %q: %v", candidate, perr)
			resolveErr = perr
			continue
		}
		attempts = append(attempts, att)
	}
	if len(attempts) == 0 {
		if resolveErr != nil {
			writeChatError(w, resolveErr, nil)
		} else {
			utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Model not specified in request body", nil)
		}
		return
	}

	first := attempts[0]
	isStream := first.finalPayload.Stream()
	id := requestID()
	if first.gctx != nil {
		logger.Debug("[ginapse] session=%s project=%s", first.gctx.SessionID, first.gctx.Project)
	}
	maxTokens := 0.0
	if v, ok := first.finalPayload.MaxTokens(); ok {
		maxTokens = v
	}
	collector = metrics.NewCollector(a.Store, a.Cfg, id, first.resolvedModel, first.providerDC, isStream, maxTokens)
	collector.OnMetrics = a.trackMetrics
	collector.OnTrace = a.recordTrace
	collector.SetAPIKey(middleware.KeyName(r))
	collector.ObserveInput(first.finalPayload)
	attachTraceContext(w, r, collector)

	var lastErr error
	for i, att := range attempts {
		collector.SetAttempts(i + 1)
		if i > 0 {
			collector.SetModelProvider(att.resolvedModel, att.providerDC)
			logger.Info("[fallback] attempt %d/%d model=%s provider=%s", i+1, len(attempts), att.resolvedModel, att.providerDC)
		}
		upstreamCtx := tracing.WithRequest(r.Context(), collector.Trace())

		if isStream {
			logger.Debug("[chat] entering streaming path (requestId=%s model=%s provider=%s endpoint=%s)",
				id, att.resolvedModel, att.providerDC, att.endpoint)
			upstream, err := att.provider.MakeStreamRequest(upstreamCtx, att.endpoint, att.finalPayload)
			if err != nil && isRetryableUpstream(err) && i+1 < len(attempts) {
				logger.Warn("[fallback] stream attempt %d failed retryable: %v", i+1, err)
				lastErr = err
				continue
			}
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
				return att.provider.MakeStreamRequest(upstreamCtx, att.endpoint, att.finalPayload)
			}
			proxySSE(w, upstream, collector,
				time.Duration(a.Cfg.NIMStreamIdleTimeoutMs)*time.Millisecond, false, retry)
			if att.gctx != nil && att.gctx.DoEnd && a.ginapseBaseURL() != "" {
				go a.ginapseSessionEnd(att.gctx.effectiveSessionID())
			}
			return
		}

		response, err := att.provider.MakeRequest(upstreamCtx, att.endpoint, att.finalPayload, att.modelFormat)
		if err != nil && isRetryableUpstream(err) && i+1 < len(attempts) {
			logger.Warn("[fallback] attempt %d failed retryable: %v", i+1, err)
			lastErr = err
			continue
		}
		if err != nil {
			writeChatError(w, err, collector)
			return
		}
		collector.RecordNonStreaming(http.StatusOK, response, nil)
		if att.gctx != nil && att.gctx.DoEnd && a.ginapseBaseURL() != "" {
			go a.ginapseSessionEnd(att.gctx.effectiveSessionID())
		}
		utils.WriteAPIResponse(w, http.StatusOK, true, response, nil, nil)
		return
	}
	// Every candidate failed with a retryable error.
	if lastErr != nil {
		if _, ok := lastErr.(*apierror.Error); !ok {
			lastErr = apierror.New(lastErr.Error(), http.StatusBadGateway, "upstream_network_error",
				"Could not reach any upstream provider. Retry the request in a few seconds.", nil)
		}
		writeChatError(w, lastErr, collector)
		return
	}
	utils.WriteAPIResponse(w, http.StatusBadGateway, false, nil, "All fallback candidates failed", nil)
}
