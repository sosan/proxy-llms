package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/providers"
	"proxy-llms-go/internal/utils"
)

const (
	// catalogTTL is how long a provider catalog (successful or not) is reused
	// before another live fetch is attempted.
	catalogTTL = 5 * time.Minute
	// catalogTimeout bounds a single live /models fetch.
	catalogTimeout = 4 * time.Second
)

// catalogEntry caches one provider's live model catalog. refreshed is set on
// every attempt, so a failing provider is not retried on every request
// (negative caching with stale data).
type catalogEntry struct {
	models    map[string]time.Time
	refreshed time.Time
}

// catalogSource describes how to reach a provider's OpenAI-compatible
// GET /models endpoint.
type catalogSource struct {
	baseURL string
	apiKey  string
}

// catalogSourceFor returns the /models source for providers that expose a
// live catalog. claude and google have no configured upstream credentials
// here, so they stay on their hardcoded model lists.
func (a *App) catalogSourceFor(provider string) (catalogSource, bool) {
	switch provider {
	case "nvidia":
		base := a.Cfg.NVIDIABaseURL
		if base == "" {
			base = providers.DefaultNvidiaBaseURL
		}
		return catalogSource{base, a.Cfg.NVIDIAAPIKey}, true
	case "openrouter":
		base := a.Cfg.OpenRouterBaseURL
		if base == "" {
			base = providers.DefaultOpenRouterBaseURL
		}
		return catalogSource{base, a.Cfg.OpenRouterAPIKey}, true
	case "lmstudio":
		base := a.Cfg.LMStudioBaseURL
		if base == "" {
			base = providers.DefaultLMStudioBaseURL
		}
		return catalogSource{base, ""}, true
	case "llamacpp":
		base := a.Cfg.LlamaCppBaseURL
		if base == "" {
			base = providers.DefaultLlamaCppBaseURL
		}
		return catalogSource{base, ""}, true
	case "ollama":
		base := a.Cfg.OllamaBaseURL
		if base == "" {
			base = providers.DefaultOllamaBaseURL
		}
		return catalogSource{base, ""}, true
	}
	return catalogSource{}, false
}

// HandleModels returns configured models plus every provider's live catalog.
// Catalog failures are soft: configured models remain available.
func (a *App) HandleModels(w http.ResponseWriter, r *http.Request) {
	list := config.CreateAllModelsList()
	known := make(map[string]bool, len(list.Data))
	for _, item := range list.Data {
		known[item.ID] = true
	}
	for _, provider := range config.ProviderOrder {
		for _, id := range a.discoverProviderModels(provider) {
			alias := provider + "/" + id
			if !known[alias] {
				list.Data = append(list.Data, config.ModelInfo{ID: alias, Object: "model", Created: 0, CreatedAt: "1970-01-01T00:00:00.000Z", OwnedBy: strings.SplitN(id, "/", 2)[0], DisplayName: id, Type: "model"})
				known[alias] = true
			}
		}
	}
	utils.WriteJSON(w, http.StatusOK, list, nil)
}

// discoverProviderModels returns the provider's cached catalog, refreshing it
// from the live /models endpoint when the TTL expired. The fetch uses a
// detached context: tying it to the incoming request made the refresh die
// with "context canceled" whenever the client disconnected first.
func (a *App) discoverProviderModels(provider string) []string {
	src, ok := a.catalogSourceFor(provider)
	if !ok {
		return nil
	}
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	now := time.Now()
	if e, ok := a.catalogs[provider]; ok && now.Sub(e.refreshed) <= catalogTTL {
		return sortedCatalog(e.models)
	}
	cached := a.catalogs[provider].models
	u, err := url.Parse(strings.TrimRight(src.baseURL, "/") + "/models")
	if err != nil {
		a.catalogs[provider] = catalogEntry{models: cached, refreshed: now}
		return sortedCatalog(cached)
	}
	ctx, cancel := context.WithTimeout(context.Background(), catalogTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		a.catalogs[provider] = catalogEntry{models: cached, refreshed: now}
		return sortedCatalog(cached)
	}
	if src.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+src.apiKey)
	}
	if provider == "nvidia" && a.Limiter != nil {
		allowed, retryAfterMs, reason := a.Limiter.TryDispatchForRequest(provider, "models-catalog")
		if !allowed {
			logger.Warn("[models] nvidia catalog request blocked reason=%s retryAfterMs=%.0f — no request sent", reason, retryAfterMs)
			a.catalogs[provider] = catalogEntry{models: cached, refreshed: now}
			return sortedCatalog(cached)
		}
	}
	logger.Info("[models] %s catalog dispatch GET /models", provider)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// This GET is idempotent, so net/http may transparently retry it on a
	// reused stale connection. Avoid that hidden retry for the metered catalog
	// endpoint by using a fresh connection for each request.
	transport.DisableKeepAlives = true
	client := &http.Client{
		Timeout:   catalogTimeout,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("[models] %s catalog refresh failed: %v", provider, err)
		a.catalogs[provider] = catalogEntry{models: cached, refreshed: now}
		return sortedCatalog(cached)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("[models] %s catalog returned HTTP %d upstreamRequestId=%s retryAfter=%s", provider, resp.StatusCode,
			resp.Header.Get("X-Request-Id"), resp.Header.Get("Retry-After"))
		if provider == "nvidia" && resp.StatusCode == http.StatusTooManyRequests && a.Limiter != nil {
			a.Limiter.OpenCircuit(provider, 0)
		}
		a.catalogs[provider] = catalogEntry{models: cached, refreshed: now}
		return sortedCatalog(cached)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		logger.Warn("[models] invalid %s catalog: %v", provider, err)
		a.catalogs[provider] = catalogEntry{models: cached, refreshed: now}
		return sortedCatalog(cached)
	}
	refreshed := make(map[string]time.Time, len(body.Data))
	for _, item := range body.Data {
		if item.ID != "" {
			refreshed[item.ID] = now
		}
	}
	a.catalogs[provider] = catalogEntry{models: refreshed, refreshed: now}
	return sortedCatalog(refreshed)
}

func sortedCatalog(models map[string]time.Time) []string {
	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	// Catalog order has no semantic meaning; stable order helps client diffs.
	sort.Strings(ids)
	return ids
}

// dynamicProviderModel resolves a "provider/model" alias against the
// provider's live catalog when it is not in the hardcoded model map.
func (a *App) dynamicProviderModel(provider, model string) (string, bool) {
	prefix := provider + "/"
	if !strings.HasPrefix(model, prefix) {
		return "", false
	}
	id := strings.TrimPrefix(model, prefix)
	for _, candidate := range a.discoverProviderModels(provider) {
		if candidate == id {
			return id, true
		}
	}
	return "", false
}
