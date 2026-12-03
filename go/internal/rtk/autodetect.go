package rtk

import (
	"regexp"
	"strings"
)

var (
	reGitDiff       = regexp.MustCompile(`(?m)^diff --git `)
	reGitDiffHunk   = regexp.MustCompile(`(?m)^@@ `)
	reGitStatus     = regexp.MustCompile(`(?m)^On branch |^nothing to commit|^Changes (not |to be )|^Untracked files:`)
	rePorcelain     = regexp.MustCompile(`(?m)^[ MADRCU?!][ MADRCU?!] \S`)
	reBuildOutput   = regexp.MustCompile(`(?im)^(npm (warn|error|ERR!)|yarn (warn|error)|\s*Compiling\s+\S+|\s*Downloading\s+\S+|added \d+ package|\[ERROR\]|BUILD (SUCCESS|FAILED)|\s*Finished\s+|Successfully (installed|built)|ERROR:)`)
	reTreeGlyph     = regexp.MustCompile(`[├└]──|│  `)
	reLSRow         = regexp.MustCompile(`(?m)^[-dlbcps][rwx-]{9}`)
	reLSTotal       = regexp.MustCompile(`(?m)^total \d+$`)
	rePorcelainLine = regexp.MustCompile(`^[ MADRCU?!][ MADRCU?!] \S`)
)

// AutoDetectFilter picks the compressor matching the shape of a tool-result
// blob, following the TS/Rust order:
//
//	git-diff → git-status → build-output → grep → find → tree → ls →
//	search-list → read-numbered → dedup-log → smart-truncate → none
func AutoDetectFilter(text string) *Filter {
	head := text
	if len(head) > DetectWindow {
		head = strings.ToValidUTF8(head[:DetectWindow], "")
	}

	if reGitDiff.MatchString(head) || reGitDiffHunk.MatchString(head) {
		return &Filter{Name: FilterGitDiff, Fn: GitDiff}
	}
	if reGitStatus.MatchString(head) {
		return &Filter{Name: FilterGitStatus, Fn: GitStatus}
	}
	// Build output is checked before porcelain: Cargo "Compiling" lines must
	// not be mistaken for git status.
	if reBuildOutput.MatchString(head) {
		return &Filter{Name: FilterBuildOutput, Fn: BuildOutput}
	}
	if isMostlyPorcelain(head) {
		return &Filter{Name: FilterGitStatus, Fn: GitStatus}
	}

	lines := strings.Split(head, "\n")
	nonEmpty := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			nonEmpty = append(nonEmpty, line)
		}
	}

	first5 := nonEmpty[:min(len(nonEmpty), 5)]
	for _, line := range first5 {
		if isGrepLine(line) {
			return &Filter{Name: FilterGrep, Fn: Grep}
		}
	}
	if len(nonEmpty) >= 3 && allPathLike(nonEmpty) {
		return &Filter{Name: FilterFind, Fn: Find}
	}
	if reTreeGlyph.MatchString(head) {
		return &Filter{Name: FilterTree, Fn: Tree}
	}
	if reLSTotal.MatchString(head) || len(reLSRow.FindAllStringIndex(head, -1)) >= 3 {
		return &Filter{Name: FilterLS, Fn: Ls}
	}
	if searchHeaderRE.MatchString(head) {
		return &Filter{Name: FilterSearchList, Fn: SearchList}
	}
	if len(lines) >= SmartTruncateMinLines && isLineNumbered(lines) {
		return &Filter{Name: FilterReadNumbered, Fn: ReadNumbered}
	}
	if len(nonEmpty) >= 5 {
		return &Filter{Name: FilterDedupLog, Fn: DedupLog}
	}
	if len(strings.Split(text, "\n")) >= SmartTruncateMinLines {
		return &Filter{Name: FilterSmartTruncate, Fn: SmartTruncate}
	}
	return nil
}

func isGrepLine(line string) bool {
	first := strings.IndexByte(line, ':')
	if first < 0 {
		return false
	}
	second := strings.IndexByte(line[first+1:], ':')
	if second < 0 {
		return false
	}
	second += first + 1
	num := line[first+1 : second]
	if num == "" {
		return false
	}
	for _, c := range num {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isPathLike(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" || strings.Contains(t, ":") {
		return false
	}
	return strings.HasPrefix(t, ".") || strings.HasPrefix(t, "/") || strings.Contains(t, "/")
}

func allPathLike(lines []string) bool {
	for _, line := range lines {
		if !isPathLike(line) {
			return false
		}
	}
	return true
}

func isMostlyPorcelain(head string) bool {
	lines := make([]string, 0)
	for _, line := range strings.Split(head, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) < 3 {
		return false
	}
	hits := 0
	for _, line := range lines {
		if rePorcelainLine.MatchString(line) {
			hits++
		}
	}
	return float64(hits)/float64(len(lines)) >= 0.6
}

func isLineNumbered(lines []string) bool {
	hitCount, nonEmpty := 0, 0
	sample := lines[:min(len(lines), 100)]
	for _, line := range sample {
		if line == "" {
			continue
		}
		nonEmpty++
		if numberedLineRE.MatchString(line) {
			hitCount++
		}
	}
	if nonEmpty < 5 {
		return false
	}
	return float64(hitCount)/float64(nonEmpty) >= ReadNumberedMinHitRatio
}
