package compress

import (
	"math"
	"regexp"
	"strings"
)

// BM25 keyword relevance scorer — port of headroom-core relevance/bm25.rs
// (k1=1.5, b=0.75, idf=ln(2), normalize by max_score=10, +0.3 bonus for
// matched tokens of length >= 8, clamped to [0,1]).

var tokenPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|\b\d{4,}\b|[a-zA-Z0-9_]+`)

const (
	bm25K1       = 1.5
	bm25B        = 0.75
	bm25MaxScore = 10.0
	bm25LongTok  = 8
	bm25LongBias = 0.3
)

// Tokenize lowercases and extracts tokens in document order (UUIDs and long
// numeric IDs first so they are not split by the alphanumeric arm).
func Tokenize(text string) []string {
	if text == "" {
		return nil
	}
	return tokenPattern.FindAllString(strings.ToLower(text), -1)
}

// BM25Score scores docTokens against queryFreq with the simplified
// single-corpus IDF (ln 2), mirroring Python's _bm25_score.
func BM25Score(docTokens []string, queryFreq map[string]int, avgDocLen float64) (float64, []string) {
	if len(docTokens) == 0 || len(queryFreq) == 0 {
		return 0, nil
	}
	docLen := float64(len(docTokens))
	avgdl := avgDocLen
	if avgdl <= 0 {
		avgdl = docLen
	}
	docFreq := map[string]int{}
	for _, t := range docTokens {
		docFreq[t]++
	}
	idf := math.Ln2
	score := 0.0
	var matched []string
	for term, qf := range queryFreq {
		tf := docFreq[term]
		if tf == 0 {
			continue
		}
		matched = append(matched, term)
		score += idf * (float64(tf) * (bm25K1 + 1)) / (float64(tf) + bm25K1*(1-bm25B+bm25B*docLen/avgdl)) * float64(qf)
	}
	return score, matched
}

// ScoreLine returns the normalized [0,1] relevance of a line for a query,
// with the long-token bonus applied.
func ScoreLine(line, query string, avgDocLen float64) float64 {
	qTokens := Tokenize(query)
	if len(qTokens) == 0 {
		return 0
	}
	qf := map[string]int{}
	for _, t := range qTokens {
		qf[t]++
	}
	raw, matched := BM25Score(Tokenize(line), qf, avgDocLen)
	bonus := 0.0
	for _, m := range matched {
		if len(m) >= bm25LongTok {
			bonus = bm25LongBias
			break
		}
	}
	s := (raw + bonus) / bm25MaxScore
	if s > 1 {
		s = 1
	}
	if s < 0 {
		s = 0
	}
	return s
}
