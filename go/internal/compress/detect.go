package compress

import (
	"encoding/json"
	"strconv"
	"strings"
)

// ContentType mirrors headroom's ContentType enum (lexical tiers only; the
// ONNX/magika tier is out of scope for this port).
type ContentType int

const (
	TypeProse ContentType = iota
	TypeJSON
	TypeDiff
	TypeSearch
	TypeLog
	TypeCode
)

func (t ContentType) String() string {
	switch t {
	case TypeJSON:
		return "json"
	case TypeDiff:
		return "diff"
	case TypeSearch:
		return "search"
	case TypeLog:
		return "log"
	case TypeCode:
		return "code"
	}
	return "prose"
}

// DetectContentType classifies a tool-output / message string using the
// deterministic detection tiers of headroom's content_detector.py.
func DetectContentType(content string) ContentType {
	s := strings.TrimSpace(content)
	if s == "" {
		return TypeProse
	}
	if t, ok := tryDetectJSON(s); ok {
		_ = t
		return TypeJSON
	}
	if isDiff(s) {
		return TypeDiff
	}
	if isSearchResult(s) {
		return TypeSearch
	}
	if isLog(s) {
		return TypeLog
	}
	if isCode(s) {
		return TypeCode
	}
	return TypeProse
}

// NormalizeConcatenatedJSON converts space-separated JSON objects
// (`{...} {...}`) into a real JSON array, mirroring
// normalize_concatenated_json (#1741).
func NormalizeConcatenatedJSON(content string) (string, bool) {
	s := strings.TrimSpace(content)
	if !strings.HasPrefix(s, "{") {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	var items []json.RawMessage
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			break
		}
		items = append(items, raw)
	}
	if len(items) > 1 {
		out, err := json.Marshal(items)
		if err == nil {
			return string(out), true
		}
	}
	return "", false
}

func tryDetectJSON(s string) (ContentType, bool) {
	if norm, ok := NormalizeConcatenatedJSON(s); ok {
		s = norm
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		switch v.(type) {
		case map[string]any, []any:
			return TypeJSON, true
		}
	}
	return TypeProse, false
}

func isDiff(s string) bool {
	if strings.HasPrefix(s, "diff --git ") || strings.HasPrefix(s, "Index: ") {
		return true
	}
	return strings.Contains(s, "\n@@ ") && (strings.Contains(s, "\n+++ ") || strings.Contains(s, "\n--- "))
}

// isSearchResult matches grep-style `path:line:content` / `path:content`.
func isSearchResult(s string) bool {
	lines := strings.Split(s, "\n")
	if len(lines) < 3 {
		return false
	}
	hits := 0
	for _, ln := range lines {
		if isSearchResultLine(ln) {
			hits++
		}
	}
	return hits >= 3 && hits >= len(lines)/2
}

func isSearchResultLine(line string) bool {
	// path:NNN:text or path:text — path must contain a dot or slash.
	idx := strings.Index(line, ":")
	if idx <= 0 {
		return false
	}
	prefix := line[:idx]
	if !strings.ContainsAny(prefix, "./") {
		return false
	}
	rest := line[idx+1:]
	if n, err := strconv.Atoi(rest); err == nil && n > 0 {
		// path:line:text
		return strings.Contains(rest[len(strconv.Itoa(n)):], ":")
	}
	return true
}

var logPrefixChars = func() map[rune]bool {
	m := map[rune]bool{}
	for _, r := range "0123456789-:T.Z[] " {
		m[r] = true
	}
	return m
}()

// isLog: most lines start with a timestamp-like prefix (ISO-8601 or
// [2026-12-05 10:00:00]).
func isLog(s string) bool {
	lines := strings.Split(s, "\n")
	if len(lines) < 5 {
		return false
	}
	hits := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if len(ln) < 10 {
			continue
		}
		end := 0
		for end < len(ln) && end < 25 && logPrefixChars[rune(ln[end])] {
			end++
		}
		if end >= 8 && strings.ContainsAny(ln[:end], "-:T") {
			hits++
		}
	}
	return hits >= len(lines)/2
}

var codeIndicators = []string{
	"func ", "def ", "class ", "import ", "package ", "fn ", "let ", "const ", "var ",
	"public ", "private ", "=>", "{", "}", "#include", "<?php",
}

// isCode: brace-heavy or keyword-heavy content.
func isCode(s string) bool {
	lines := strings.Split(s, "\n")
	if len(lines) < 3 {
		return false
	}
	braces := strings.Count(s, "{") + strings.Count(s, "}")
	kw := 0
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		for _, ind := range codeIndicators {
			if strings.HasPrefix(t, ind) || strings.Contains(t, ind) {
				kw++
				break
			}
		}
	}
	return braces >= len(lines)/2 || kw >= len(lines)/3
}
