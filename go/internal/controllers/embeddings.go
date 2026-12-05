package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/utils"
)

// HandleEmbeddings handles OpenAI-compatible POST /v1/embeddings. Concurrent
// requests with identical provider/model/options are combined during a short
// window and split back into their original per-request responses.
func (a *App) HandleEmbeddings(w http.ResponseWriter, r *http.Request) {
	payload, err := utils.ParseRequestBody(r)
	if err != nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, err.Error(), nil)
		return
	}
	model := payload.Model()
	if model == "" {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Model not specified in request body", nil)
		return
	}
	inputs, ok := embeddingInputs(payload["input"])
	if !ok || len(inputs) == 0 {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "input must be a string or a non-empty array", nil)
		return
	}
	providerName := strings.SplitN(model, "/", 2)[0]
	providerConfig, ok := config.ProviderConfigs[providerName]
	if !ok {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, "Invalid model format. Expected \"provider/model\"", nil)
		return
	}
	if _, resolveErr := config.ResolveModel(providerConfig, model); resolveErr != nil {
		if id, found := a.dynamicProviderModel(providerName, model); found {
			providerConfig = cloneProviderConfig(providerConfig)
			providerConfig.Models[strings.TrimPrefix(model, providerName+"/")] = id
		}
	}
	upstreamModel, err := config.ResolveModel(providerConfig, model)
	if err != nil {
		utils.WriteAPIResponse(w, http.StatusBadRequest, false, nil, err.Error(), nil)
		return
	}
	provider, err := providers.GetProviderByName(a.Cfg, providerName, a.Limiter)
	if err != nil {
		writeChatError(w, err, nil)
		return
	}
	upstreamPayload := payload.Clone()
	upstreamPayload["model"] = upstreamModel
	keyPayload := upstreamPayload.Clone()
	delete(keyPayload, "input")
	encoded, err := json.Marshal(keyPayload)
	if err != nil {
		encoded = []byte("{}")
	}
	key := providerName + ":" + string(encoded)
	result, err := a.embedBatch.Submit(r.Context(), key, inputs, func(ctx context.Context, grouped []any) (any, error) {
		batchPayload := upstreamPayload.Clone()
		batchPayload["input"] = grouped
		return provider.MakeRequest(ctx, "/embeddings", batchPayload, "openai")
	})
	if err != nil {
		writeChatError(w, err, nil)
		return
	}
	response, ok := result.Response.(map[string]any)
	if !ok {
		utils.WriteAPIResponse(w, http.StatusBadGateway, false, nil, "Invalid embeddings response from upstream provider", nil)
		return
	}
	data, ok := response["data"].([]any)
	if !ok || result.Offset+result.Count > len(data) {
		utils.WriteAPIResponse(w, http.StatusBadGateway, false, nil, "Incomplete embeddings response from upstream provider", nil)
		return
	}
	out := make(map[string]any, len(response))
	for k, v := range response {
		if k != "data" && k != "usage" {
			out[k] = v
		}
	}
	rows := make([]any, result.Count)
	for i := range result.Count {
		row, _ := data[result.Offset+i].(map[string]any)
		if row == nil {
			rows[i] = data[result.Offset+i]
			continue
		}
		copyRow := make(map[string]any, len(row))
		for k, v := range row {
			if k != "index" {
				copyRow[k] = v
			}
		}
		copyRow["index"] = i
		rows[i] = copyRow
	}
	out["data"] = rows
	utils.WriteJSON(w, http.StatusOK, out, nil)
}

func embeddingInputs(v any) ([]any, bool) {
	switch x := v.(type) {
	case string:
		return []any{x}, true
	case []any:
		if len(x) == 0 {
			return nil, false
		}
		// A flat array of numbers is one tokenized input; string/object arrays
		// represent a batch of inputs according to the OpenAI embeddings API.
		if _, isNumber := x[0].(float64); isNumber {
			return []any{x}, true
		}
		return x, true
	default:
		return nil, false
	}
}
