package compress

import (
	"strconv"
	"strings"
)

// TextCrusher — Go port of headroom's text_crusher.py: line-level BM25
// relevance against the query plus error-keyword boost; keeps the first/last
// lines and the top-K scored lines, eliding the middle behind a CCR marker.

// CrushText compresses prose/log/search text. Returns compressed text and
// whether it changed.
func CrushText(content, query string, store *CcrStore) (string, bool) {
	lines := strings.Split(content, "\n")
	n := len(lines)
	if n <= 20 || len(content) < 800 {
		return content, false
	}
	const (
		firstKeep = 2
		lastKeep  = 2
	)
	k := n / 5
	if k < 5 {
		k = 5
	}
	if k > 30 {
		k = 30
	}
	// Average doc length for BM25 normalization.
	totalTok := 0
	tokLens := make([]int, n)
	for i, ln := range lines {
		tokLens[i] = len(Tokenize(ln))
		totalTok += tokLens[i]
	}
	avgdl := float64(totalTok) / float64(n)

	type scored struct {
		idx   int
		score float64
	}
	cands := make([]scored, 0, n)
	for i, ln := range lines {
		s := ScoreLine(ln, query, avgdl)
		if containsErrorKeyword(strings.ToLower(ln)) {
			s += 0.5
			if s > 1 {
				s = 1
			}
		}
		cands = append(cands, scored{i, s})
	}
	// Sort by score desc, stable by index.
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && (cands[j].score > cands[j-1].score || (cands[j].score == cands[j-1].score && cands[j].idx < cands[j-1].idx)); j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	keep := map[int]bool{}
	for i := 0; i < firstKeep && i < n; i++ {
		keep[i] = true
	}
	for i := n - lastKeep; i < n; i++ {
		if i >= 0 {
			keep[i] = true
		}
	}
	added := 0
	for _, c := range cands {
		if added >= k {
			break
		}
		if !keep[c.idx] && c.score >= 0.3 {
			keep[c.idx] = true
			added++
		}
	}
	out := make([]string, 0, len(keep)+1)
	elided := 0
	for i, ln := range lines {
		if keep[i] {
			out = append(out, ln)
		} else {
			elided++
		}
	}
	if elided == 0 {
		return content, false
	}
	marker := ""
	if store != nil {
		marker = store.Stash(content)
	}
	elision := "… [" + strconv.Itoa(elided) + " lines elided"
	if marker != "" {
		elision += " — " + marker
	}
	elision += "] …"
	// Insert the elision marker at the first gap.
	final := make([]string, 0, len(out)+1)
	inserted := false
	for i, ln := range lines {
		if keep[i] {
			final = append(final, ln)
		} else if !inserted {
			final = append(final, elision)
			inserted = true
		}
	}
	if !inserted {
		final = append(final, elision)
	}
	return strings.Join(final, "\n"), true
}
