package controllers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/types"
	"proxy-llms-go/internal/utils"
)

// HandleModels returns configured models plus NVIDIA's live NIM catalog.
// Catalog failures are soft: configured models remain available.
func (a *App) HandleModels(w http.ResponseWriter, r *http.Request) {
	list := config.CreateAllModelsList()
	known := make(map[string]bool, len(list.Data))
	for _, item := range list.Data {
		known[item.ID] = true
	}
	for _, id := range a.discoverNvidiaModels(r) {
		alias := "nvidia/" + id
		if !known[alias] {
			list.Data = append(list.Data, config.ModelInfo{ID: alias, Object: "model", Created: 0, CreatedAt: "1970-01-01T00:00:00.000Z", OwnedBy: strings.SplitN(id, "/", 2)[0], DisplayName: id, Type: "model"})
		}
	}
	utils.WriteJSON(w, http.StatusOK, list, nil)
}

func (a *App) discoverNvidiaModels(r *http.Request) []string {
	a.modelsMu.Lock()
	defer a.modelsMu.Unlock()
	now := time.Now()
	if !a.nvidiaModelsRefreshed.IsZero() && now.Sub(a.nvidiaModelsRefreshed) <= 5*time.Minute {
		return sortedNvidiaModels(a.nvidiaModels)
	}
	base := a.Cfg.NVIDIABaseURL
	if base == "" {
		base = providers.DefaultNvidiaBaseURL
	}
	u, err := url.Parse(strings.TrimRight(base, "/") + "/models")
	if err != nil {
		return sortedNvidiaModels(a.nvidiaModels)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		return sortedNvidiaModels(a.nvidiaModels)
	}
	if a.Cfg.NVIDIAAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.Cfg.NVIDIAAPIKey)
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("[models] NVIDIA catalog refresh failed: %v", err)
		return sortedNvidiaModels(a.nvidiaModels)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("[models] NVIDIA catalog returned HTTP %d", resp.StatusCode)
		return sortedNvidiaModels(a.nvidiaModels)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		logger.Warn("[models] invalid NVIDIA catalog: %v", err)
		return sortedNvidiaModels(a.nvidiaModels)
	}
	refreshed := make(map[string]time.Time, len(body.Data))
	for _, item := range body.Data {
		if item.ID != "" {
			refreshed[item.ID] = now
		}
	}
	a.nvidiaModels = refreshed
	a.nvidiaModelsRefreshed = now
	return sortedNvidiaModels(a.nvidiaModels)
}

func sortedNvidiaModels(models map[string]time.Time) []string {
	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	// Catalog order has no semantic meaning; stable order helps client diffs.
	sort.Strings(ids)
	return ids
}

func (a *App) dynamicNvidiaModel(r *http.Request, model string) (string, bool) {
	if !strings.HasPrefix(model, "nvidia/") {
		return "", false
	}
	id := strings.TrimPrefix(model, "nvidia/")
	for _, candidate := range a.discoverNvidiaModels(r) {
		if candidate == id {
			return id, true
		}
	}
	return "", false
}

func cloneProviderConfig(src types.ProviderConfig) types.ProviderConfig {
	dst := src
	dst.Models = make(map[string]string, len(src.Models))
	for k, v := range src.Models {
		dst.Models[k] = v
	}
	dst.ModelOrder = append([]string(nil), src.ModelOrder...)
	return dst
}

func applyDeepSeekThinking(out, in types.Payload, model string) error {
	if !strings.Contains(strings.ToLower(model), "deepseek") {
		return nil
	}
	var mode string
	if v, ok := in["reasoning_effort"].(string); ok {
		mode = strings.ToLower(v)
	} else if _, exists := in["reasoning_effort"]; exists {
		return fmt.Errorf("NVIDIA DeepSeek reasoning_effort must be one of: none, high, max")
	}
	if value, ok := in["thinking"]; ok {
		delete(out, "thinking")
		switch v := value.(type) {
		case bool:
			if v {
				mode = "high"
			} else {
				mode = "none"
			}
		case map[string]any:
			if v["type"] == "enabled" {
				mode = "high"
			} else if v["type"] == "disabled" {
				mode = "none"
			} else {
				return fmt.Errorf("NVIDIA DeepSeek thinking.type must be enabled or disabled")
			}
		default:
			return fmt.Errorf("NVIDIA DeepSeek thinking must be a boolean or an object with type")
		}
	}
	if mode == "" {
		return nil
	}
	if mode != "none" && mode != "high" && mode != "max" {
		return fmt.Errorf("NVIDIA DeepSeek reasoning_effort %q is unsupported; use none, high, or max", mode)
	}
	kwargs := map[string]any{}
	if existing, ok := out["chat_template_kwargs"].(map[string]any); ok {
		for k, v := range existing {
			kwargs[k] = v
		}
	}
	kwargs["thinking"] = mode != "none"
	out["chat_template_kwargs"] = kwargs
	out["reasoning_effort"] = mode
	return nil
}
