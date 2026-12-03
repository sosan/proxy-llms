package controllers

import (
	"net/http"
	"regexp"
	"strconv"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/utils"
)

var (
	windowPattern = regexp.MustCompile(`^(\d+)([h|d])?$`)
	bucketPattern = regexp.MustCompile(`^(\d+)([m|h])?$`)
)

// parseWindow mirrors parseWindow in controllers/metrics.ts. Note that the
// original character classes contain a literal '|', which is preserved here.
func parseWindow(v string) int {
	if v == "" {
		return 1
	}
	m := windowPattern.FindStringSubmatch(v)
	if m == nil {
		return 1
	}
	n, _ := strconv.Atoi(m[1])
	if m[2] == "d" {
		return n * 24
	}
	return n
}

// parseBucket mirrors parseBucket in controllers/metrics.ts.
func parseBucket(v string) int {
	if v == "" {
		return 5
	}
	m := bucketPattern.FindStringSubmatch(v)
	if m == nil {
		return 5
	}
	n, _ := strconv.Atoi(m[1])
	if m[2] == "h" {
		return n * 60
	}
	return n
}

// checkMetricsAuth enforces the optional X-Metrics-Token header.
func (a *App) checkMetricsAuth(w http.ResponseWriter, r *http.Request) bool {
	if a.Cfg.MetricsToken == "" {
		return true
	}
	if r.Header.Get("X-Metrics-Token") != a.Cfg.MetricsToken {
		// The header value is a secret: log only who/where, never its content.
		logger.Error("[metrics] Unauthorized: %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		utils.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "Unauthorized"}, nil)
		return false
	}
	return true
}

// HandleMetrics handles GET /metrics.
func (a *App) HandleMetrics(w http.ResponseWriter, r *http.Request) {
	if !a.checkMetricsAuth(w, r) {
		return
	}
	utils.WriteJSON(w, http.StatusOK, a.Store.Aggregated(parseWindow(r.URL.Query().Get("window"))), nil)
}

// HandleMetricsTimeSeries handles GET /metrics/timeseries.
func (a *App) HandleMetricsTimeSeries(w http.ResponseWriter, r *http.Request) {
	if !a.checkMetricsAuth(w, r) {
		return
	}
	utils.WriteJSON(w, http.StatusOK, a.Store.TimeSeries(
		parseWindow(r.URL.Query().Get("window")),
		parseBucket(r.URL.Query().Get("bucket")),
	), nil)
}

// HandleMetricsProviders handles GET /metrics/providers.
func (a *App) HandleMetricsProviders(w http.ResponseWriter, r *http.Request) {
	if !a.checkMetricsAuth(w, r) {
		return
	}
	utils.WriteJSON(w, http.StatusOK, a.Store.Providers(parseWindow(r.URL.Query().Get("window"))), nil)
}

// HandleMetricsHealth handles GET /metrics/health.
func (a *App) HandleMetricsHealth(w http.ResponseWriter, r *http.Request) {
	if !a.checkMetricsAuth(w, r) {
		return
	}
	utils.WriteJSON(w, http.StatusOK, a.Store.Health(parseWindow(r.URL.Query().Get("window"))), nil)
}
