package compress

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// SmartCrusher — Go port of the core of headroom's SmartCrusher
// (headroom/transforms/smart_crusher.py). Compresses JSON arrays by keeping
// anchor rows (errors, rare status values, outliers), boundary rows
// (k-split) and eliding the middle behind a CCR marker. Defaults mirror
// SmartCrusherConfig::default() in headroom-core.

// ErrorKeywords is the canonical preservation set (error_detection.py).
var ErrorKeywords = []string{
	"error", "exception", "failed", "failure", "critical", "fatal",
	"crash", "panic", "abort", "timeout", "denied", "rejected",
}

type CrusherConfig struct {
	MinItemsToAnalyze  int     // default 5
	MinTokensToCrush   int     // default 200
	MaxItemsAfterCrush int     // default 15
	FirstFraction      float64 // default 0.3
	LastFraction       float64 // default 0.15
	RelevanceThreshold float64 // default 0.3
	DedupIdentical     bool    // default true
	EnableCCRMarker    bool    // default true
	MaxStringFieldLen  int     // strings longer than this become CCR markers
}

func DefaultCrusherConfig() CrusherConfig {
	return CrusherConfig{
		MinItemsToAnalyze:  5,
		MinTokensToCrush:   200,
		MaxItemsAfterCrush: 15,
		FirstFraction:      0.3,
		LastFraction:       0.15,
		RelevanceThreshold: 0.3,
		DedupIdentical:     true,
		EnableCCRMarker:    true,
		MaxStringFieldLen:  400,
	}
}

// CrushResult mirrors headroom's CrushResult.
type CrushResult struct {
	Compressed  string
	WasModified bool
	Strategy    string
}

// CrushJSON compresses a JSON content string. Non-JSON input passes through
// unchanged.
func CrushJSON(content, query string, store *CcrStore, cfg CrusherConfig) CrushResult {
	given := content
	if norm, ok := NormalizeConcatenatedJSON(content); ok {
		content = norm
	}
	var v any
	if err := json.Unmarshal([]byte(content), &v); err != nil {
		return CrushResult{Compressed: given, Strategy: "passthrough"}
	}
	switch root := v.(type) {
	case []any:
		out, modified, strategy := crushArray(root, query, store, cfg)
		if !modified {
			return CrushResult{Compressed: given, Strategy: strategy}
		}
		// canonJSON disables HTML escaping so <<ccr:...>> markers survive.
		return CrushResult{Compressed: canonJSON(out), WasModified: true, Strategy: strategy}
	case map[string]any:
		out, modified := crushObjectFields(root, query, store, cfg)
		if !modified {
			return CrushResult{Compressed: given, Strategy: "passthrough"}
		}
		return CrushResult{Compressed: canonJSON(out), WasModified: true, Strategy: "object:field-crush"}
	}
	return CrushResult{Compressed: given, Strategy: "passthrough"}
}

func estimateTokens(s string) int { return len(s) / 4 }

func crushArray(items []any, query string, store *CcrStore, cfg CrusherConfig) ([]any, bool, string) {
	n := len(items)
	if n <= 8 || n < cfg.MinItemsToAnalyze || estimateTokens(mustJSON(items)) < cfg.MinTokensToCrush {
		return items, false, "array:passthrough"
	}
	// Dedup identical items (canonical JSON), keeping first occurrence order.
	if cfg.DedupIdentical {
		seen := map[string]int{}
		deduped := make([]any, 0, n)
		for _, it := range items {
			c := canonJSON(it)
			if _, ok := seen[c]; ok {
				continue
			}
			seen[c] = len(deduped)
			deduped = append(deduped, it)
		}
		if len(deduped) < n {
			items = deduped
			n = len(items)
			if n <= 8 {
				return items, false, "array:passthrough-dedup"
			}
		}
	}
	switch classifyArray(items) {
	case "objects":
		return crushObjectArray(items, query, store, cfg)
	case "strings":
		return crushStringArray(items, query, store, cfg)
	case "numbers":
		return crushNumberArray(items, query, store, cfg)
	}
	return items, false, "array:mixed-passthrough"
}

func classifyArray(items []any) string {
	objects, strings_, numbers := 0, 0, 0
	for _, it := range items {
		switch it.(type) {
		case map[string]any:
			objects++
		case string:
			strings_++
		case float64, json.Number, int:
			numbers++
		}
	}
	n := len(items)
	switch {
	case objects == n:
		return "objects"
	case strings_ == n:
		return "strings"
	case numbers == n:
		return "numbers"
	}
	return "mixed"
}

func canonJSON(v any) string {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func mustJSON(v any) string { return canonJSON(v) }

// computeKSplit mirrors compute_k_split (crushers.rs) with the bug-4 clamp:
// k_first + k_last <= k_total.
func computeKSplit(kTotal int, cfg CrusherConfig) (kFirst, kLast, kImportance int) {
	kFirst = max(1, int(math.RoundToEven(float64(kTotal)*cfg.FirstFraction)))
	kLast = max(1, int(math.RoundToEven(float64(kTotal)*cfg.LastFraction)))
	kFirst = min(kFirst, kTotal)
	kLast = min(kLast, kTotal-kFirst)
	return kFirst, kLast, kTotal - kFirst - kLast
}

// adaptiveK picks the keep-budget: bounded by MaxItemsAfterCrush, scaled with
// array size (scoped stand-in for the Kneedle adaptive K).
func adaptiveK(n int, cfg CrusherConfig) int {
	k := n / 4
	if k < 3 {
		k = 3
	}
	if cfg.MaxItemsAfterCrush > 0 && k > cfg.MaxItemsAfterCrush {
		k = cfg.MaxItemsAfterCrush
	}
	return k
}

func containsErrorKeyword(lower string) bool {
	for _, kw := range ErrorKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// crushObjectArray keeps error rows, rare-status rows, boundary rows and
// fills the remaining budget with query-relevant rows; the elided middle is
// stashed in CCR.
func crushObjectArray(items []any, query string, store *CcrStore, cfg CrusherConfig) ([]any, bool, string) {
	n := len(items)
	kTotal := adaptiveK(n, cfg)
	kFirst, kLast, kImp := computeKSplit(kTotal, cfg)

	keep := map[int]bool{}
	// Anchors: error rows and rare status values are always kept.
	statusVals := map[string]int{}
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			for k, v := range m {
				if strings.Contains(strings.ToLower(k), "status") {
					if s, ok := v.(string); ok {
						statusVals[s]++
					}
				}
			}
		}
	}
	for i, it := range items {
		c := strings.ToLower(canonJSON(it))
		if containsErrorKeyword(c) {
			keep[i] = true
			continue
		}
		if m, ok := it.(map[string]any); ok {
			for k, v := range m {
				if strings.Contains(strings.ToLower(k), "status") {
					if s, ok := v.(string); ok && statusVals[s]*10 <= n { // rare value
						keep[i] = true
					}
				}
			}
		}
	}
	// Boundary keep.
	for i := 0; i < kFirst && i < n; i++ {
		keep[i] = true
	}
	for i := n - kLast; i < n; i++ {
		if i >= 0 {
			keep[i] = true
		}
	}
	// Importance fill with query relevance.
	if kImp > 0 && query != "" {
		type scored struct {
			idx   int
			score float64
		}
		var cands []scored
		avgdl := float64(len(Tokenize(mustJSON(items))) / n)
		for i := range items {
			if keep[i] {
				continue
			}
			cands = append(cands, scored{i, ScoreLine(canonJSON(items[i]), query, avgdl)})
		}
		sort.Slice(cands, func(a, b int) bool { return cands[a].score > cands[b].score })
		for _, c := range cands {
			if kImp <= 0 {
				break
			}
			if c.score >= cfg.RelevanceThreshold {
				keep[c.idx] = true
				kImp--
			}
		}
	}
	// Long string fields become CCR markers.
	modified := false
	out := make([]any, 0, len(keep)+1)
	elided := make([]any, 0, n-len(keep))
	for i, it := range items {
		if keep[i] {
			out = append(out, crushLongFields(it, store, cfg))
		} else {
			elided = append(elided, it)
		}
	}
	if len(elided) > 0 {
		modified = true
		if cfg.EnableCCRMarker && store != nil {
			marker := store.Stash(mustJSON(elided))
			out = append(out, map[string]any{"__elided__": len(elided), "ccr": marker})
		} else {
			out = append(out, map[string]any{"__elided__": len(elided)})
		}
	}
	if len(out) >= n {
		return items, false, "object:passthrough"
	}
	return out, modified || len(elided) > 0, "object:crush"
}

// crushLongFields replaces string fields longer than MaxStringFieldLen with a
// CCR marker (opaque-blob offload).
func crushLongFields(v any, store *CcrStore, cfg CrusherConfig) any {
	m, ok := v.(map[string]any)
	if !ok || store == nil || !cfg.EnableCCRMarker {
		return v
	}
	out := make(map[string]any, len(m))
	changed := false
	for k, val := range m {
		if s, ok := val.(string); ok && len(s) > cfg.MaxStringFieldLen {
			out[k] = store.Stash(s)
			changed = true
		} else {
			out[k] = val
		}
	}
	if !changed {
		return v
	}
	return out
}

func crushStringArray(items []any, query string, store *CcrStore, cfg CrusherConfig) ([]any, bool, string) {
	n := len(items)
	kTotal := adaptiveK(n, cfg)
	kFirst, kLast, _ := computeKSplit(kTotal, cfg)
	keep := map[int]bool{}
	for i, it := range items {
		if s, ok := it.(string); ok && containsErrorKeyword(strings.ToLower(s)) {
			keep[i] = true
		}
	}
	for i := 0; i < kFirst && i < n; i++ {
		keep[i] = true
	}
	for i := n - kLast; i < n; i++ {
		if i >= 0 {
			keep[i] = true
		}
	}
	out := make([]any, 0, len(keep)+1)
	elided := 0
	for i, it := range items {
		if keep[i] {
			out = append(out, it)
		} else {
			elided++
		}
	}
	if elided == 0 || len(out) >= n {
		return items, false, "string:passthrough"
	}
	if cfg.EnableCCRMarker && store != nil {
		var dropped []any
		for i, it := range items {
			if !keep[i] {
				dropped = append(dropped, it)
			}
		}
		out = append(out, store.Stash(mustJSON(dropped)))
	}
	return out, true, "string:crush"
}

func crushNumberArray(items []any, query string, store *CcrStore, cfg CrusherConfig) ([]any, bool, string) {
	n := len(items)
	kTotal := adaptiveK(n, cfg)
	kFirst, kLast, _ := computeKSplit(kTotal, cfg)
	keep := map[int]bool{}
	for i := 0; i < kFirst && i < n; i++ {
		keep[i] = true
	}
	for i := n - kLast; i < n; i++ {
		if i >= 0 {
			keep[i] = true
		}
	}
	// Low-variance series collapse to a summary.
	mean, variance := numberStats(items)
	if variance < 2.0 && n > kFirst+kLast {
		summary := map[string]any{"__summary__": "number-series", "count": n, "mean": round(mean), "min": minOf(items), "max": maxOf(items)}
		if cfg.EnableCCRMarker && store != nil {
			summary["ccr"] = store.Stash(mustJSON(items))
		}
		return []any{summary}, true, "number:summary"
	}
	out := make([]any, 0, len(keep))
	for i, it := range items {
		if keep[i] {
			out = append(out, it)
		}
	}
	if len(out) >= n {
		return items, false, "number:passthrough"
	}
	return out, true, "number:crush"
}

func numberStats(items []any) (float64, float64) {
	var sum float64
	vals := make([]float64, 0, len(items))
	for _, it := range items {
		switch v := it.(type) {
		case float64:
			vals = append(vals, v)
			sum += v
		}
	}
	if len(vals) == 0 {
		return 0, 0
	}
	mean := sum / float64(len(vals))
	var sq float64
	for _, v := range vals {
		d := v - mean
		sq += d * d
	}
	return mean, sq / float64(len(vals))
}

func round(v float64) float64 { return math.Round(v*1000) / 1000 }

func minOf(items []any) float64 {
	m := math.MaxFloat64
	for _, it := range items {
		if v, ok := it.(float64); ok && v < m {
			m = v
		}
	}
	return m
}

func maxOf(items []any) float64 {
	m := -math.MaxFloat64
	for _, it := range items {
		if v, ok := it.(float64); ok && v > m {
			m = v
		}
	}
	return m
}

// crushObjectFields recurses into object fields that are themselves large
// arrays.
func crushObjectFields(obj map[string]any, query string, store *CcrStore, cfg CrusherConfig) (map[string]any, bool) {
	out := make(map[string]any, len(obj))
	changed := false
	for k, v := range obj {
		if arr, ok := v.([]any); ok && len(arr) >= cfg.MinItemsToAnalyze {
			if crushed, modified, _ := crushArray(arr, query, store, cfg); modified {
				out[k] = crushed
				changed = true
				continue
			}
		}
		out[k] = v
	}
	if !changed {
		return obj, false
	}
	return out, true
}
