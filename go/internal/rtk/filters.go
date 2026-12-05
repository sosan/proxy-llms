package rtk

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Filter is a named text compressor. Name matches the TS `filterName` tag and
// is used in compression statistics and log lines.
type Filter struct {
	Name string
	Fn   func(string) string
}

// SafeApply runs a filter, recovering from a panic and passing the original
// text through (the Go equivalent of the TS safeApply/catch_unwind wrapper).
func SafeApply(filter *Filter, input string) (out string) {
	if filter == nil || filter.Fn == nil {
		return input
	}
	defer func() {
		// Recover deliberately: a broken filter must never drop tool output.
		if recover() != nil {
			out = input
		}
	}()
	out = filter.Fn(input)
	if out == "" {
		return input
	}
	return out
}

var (
	grepLineRE     = regexp.MustCompile(`^\d+$`)
	lsDateRE       = regexp.MustCompile(`\s+(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+\d{1,2}\s+(\d{4}|\d{2}:\d{2})\s+`)
	treeSummaryRE  = regexp.MustCompile(`^\d+ director(ies|y), \d+ files?$`)
	porcelainRE    = regexp.MustCompile(`^[ MADRCU?!][ MADRCU?!] `)
	longBranchRE   = regexp.MustCompile(`^On branch (\S+)`)
	longStatusRE   = regexp.MustCompile(`^\s*(modified|new file|deleted|renamed|both modified):\s+(.+)$`)
	numberedLineRE = regexp.MustCompile(`^\s*\d+\|`)
	searchHeaderRE = regexp.MustCompile(`^Result of search in '[^']*' \(total (\d+) files?\):`)
)

// Grep compacts "file:line:content" output, grouping matches by file and
// showing at most GrepPerFileMax matches per file.
func Grep(input string) string {
	byFile := make(map[string][][2]string)
	total := 0
	for _, line := range strings.Split(input, "\n") {
		first := strings.IndexByte(line, ':')
		if first < 0 {
			continue
		}
		second := strings.IndexByte(line[first+1:], ':')
		if second < 0 {
			continue
		}
		second += first + 1
		file := line[:first]
		lineNum := line[first+1 : second]
		content := line[second+1:]
		if !grepLineRE.MatchString(lineNum) {
			continue
		}
		total++
		byFile[file] = append(byFile[file], [2]string{lineNum, content})
	}
	if total == 0 {
		return input
	}
	files := make([]string, 0, len(byFile))
	for file := range byFile {
		files = append(files, file)
	}
	sort.Strings(files)

	var out strings.Builder
	fmt.Fprintf(&out, "%d matches in %dF:\n\n", total, len(files))
	for _, file := range files {
		matches := byFile[file]
		fmt.Fprintf(&out, "[file] %s (%d):\n", file, len(matches))
		for _, match := range matches[:min(len(matches), GrepPerFileMax)] {
			fmt.Fprintf(&out, "%4s: %s\n", match[0], strings.TrimSpace(match[1]))
		}
		if len(matches) > GrepPerFileMax {
			fmt.Fprintf(&out, "  +%d\n", len(matches)-GrepPerFileMax)
		}
		out.WriteByte('\n')
	}
	return out.String()
}

// Ls compacts `ls -la` output into directories, files with human sizes and an
// extension summary.
func Ls(input string) string {
	dirs := make([]string, 0)
	files := make([][2]string, 0)
	byExt := make(map[string]int)
	extOrder := make([]string, 0)

	for _, line := range strings.Split(input, "\n") {
		if strings.HasPrefix(line, "total ") || line == "" {
			continue
		}
		parsed := parseLsLine(line)
		if parsed == nil || parsed.name == "." || parsed.name == ".." {
			continue
		}
		if contains(LSNoiseDirs, parsed.name) {
			continue
		}
		switch parsed.fileType {
		case "d":
			dirs = append(dirs, parsed.name)
		case "-", "l":
			ext := "no ext"
			if dot := strings.LastIndexByte(parsed.name, '.'); dot > 0 {
				ext = parsed.name[dot:]
			}
			if _, seen := byExt[ext]; !seen {
				extOrder = append(extOrder, ext)
			}
			byExt[ext]++
			files = append(files, [2]string{parsed.name, humanSize(parsed.size)})
		}
	}
	if len(dirs) == 0 && len(files) == 0 {
		return input
	}

	var out strings.Builder
	for _, dir := range dirs {
		out.WriteString(dir)
		out.WriteString("/\n")
	}
	for _, file := range files {
		fmt.Fprintf(&out, "%s  %s\n", file[0], file[1])
	}
	fmt.Fprintf(&out, "\nSummary: %d files, %d dirs", len(files), len(dirs))
	if len(extOrder) > 0 {
		sort.SliceStable(extOrder, func(i, j int) bool { return byExt[extOrder[i]] > byExt[extOrder[j]] })
		parts := make([]string, 0, LSExtSummaryTop)
		for _, ext := range extOrder[:min(len(extOrder), LSExtSummaryTop)] {
			parts = append(parts, fmt.Sprintf("%d %s", byExt[ext], ext))
		}
		out.WriteString(" (" + strings.Join(parts, ", "))
		if len(extOrder) > LSExtSummaryTop {
			fmt.Fprintf(&out, ", +%d more", len(extOrder)-LSExtSummaryTop)
		}
		out.WriteByte(')')
	}
	return out.String()
}

type parsedLsLine struct {
	fileType string
	size     int
	name     string
}

func parseLsLine(line string) *parsedLsLine {
	loc := lsDateRE.FindStringIndex(line)
	if loc == nil {
		return nil
	}
	name := line[loc[1]:]
	parts := strings.Fields(line[:loc[0]])
	if len(parts) < 4 {
		return nil
	}
	size := 0
	for i := len(parts) - 1; i >= 0; i-- {
		n, err := strconv.Atoi(parts[i])
		if err == nil && strconv.Itoa(n) == parts[i] {
			size = n
			break
		}
	}
	return &parsedLsLine{fileType: parts[0][:1], size: size, name: name}
}

func humanSize(bytes int) string {
	if bytes >= 1024*1024 {
		return strconv.FormatFloat(float64(bytes)/(1024*1024), 'f', 1, 64) + "M"
	}
	if bytes >= 1024 {
		return strconv.FormatFloat(float64(bytes)/1024, 'f', 1, 64) + "K"
	}
	return strconv.Itoa(bytes) + "B"
}

// Find groups path-like output by parent directory, showing basenames with
// FindPerDirMax files per directory and FindTotalDirMax directories.
func Find(input string) string {
	lines := make([]string, 0)
	for _, line := range strings.Split(input, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return input
	}
	byDir := make(map[string][]string)
	for _, path := range lines {
		dir, base := ".", path
		if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
			dir, base = path[:slash], path[slash+1:]
			if dir == "" {
				dir = "/"
			}
		}
		byDir[dir] = append(byDir[dir], base)
	}
	dirs := make([]string, 0, len(byDir))
	for dir := range byDir {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	var out strings.Builder
	fmt.Fprintf(&out, "%d files in %d dirs:\n\n", len(lines), len(dirs))
	for _, dir := range dirs[:min(len(dirs), FindTotalDirMax)] {
		files := byDir[dir]
		fmt.Fprintf(&out, "%s/ (%d):\n", dir, len(files))
		for _, file := range files[:min(len(files), FindPerDirMax)] {
			fmt.Fprintf(&out, "  %s\n", file)
		}
		if len(files) > FindPerDirMax {
			fmt.Fprintf(&out, "  +%d\n", len(files)-FindPerDirMax)
		}
		out.WriteByte('\n')
	}
	if len(dirs) > FindTotalDirMax {
		fmt.Fprintf(&out, "+%d more dirs\n", len(dirs)-FindTotalDirMax)
	}
	return out.String()
}

// Tree removes the summary line and blank edges from `tree` output, capping it
// at TreeMaxLines.
func Tree(input string) string {
	lines := strings.Split(input, "\n")
	if len(lines) == 0 {
		return input
	}
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if treeSummaryRE.MatchString(line) {
			continue
		}
		if strings.TrimSpace(line) == "" && len(filtered) == 0 {
			continue
		}
		filtered = append(filtered, line)
	}
	for len(filtered) > 0 && strings.TrimSpace(filtered[len(filtered)-1]) == "" {
		filtered = filtered[:len(filtered)-1]
	}
	if len(filtered) > TreeMaxLines {
		cut := len(filtered) - TreeMaxLines
		return strings.Join(filtered[:TreeMaxLines], "\n") + fmt.Sprintf("\n... +%d more lines", cut)
	}
	return strings.Join(filtered, "\n")
}

// GitStatus compacts long-form or porcelain `git status` output.
func GitStatus(input string) string {
	lines := strings.Split(input, "\n")
	if len(lines) == 0 || (len(lines) == 1 && strings.TrimSpace(lines[0]) == "") {
		return "Clean working tree"
	}

	branch := ""
	stagedFiles, modifiedFiles, untrackedFiles := []string{}, []string{}, []string{}
	staged, modified, untracked, conflicts := 0, 0, 0, 0

	for _, raw := range lines {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if match := longBranchRE.FindStringSubmatch(raw); match != nil {
			branch = match[1]
			continue
		}
		if strings.HasPrefix(raw, "##") {
			branch = regexp.MustCompile(`^##\s*`).ReplaceAllString(raw, "")
			continue
		}
		if len(raw) >= 3 && porcelainRE.MatchString(raw) {
			x, y := raw[0], raw[1]
			file := raw[3:]
			if raw[:2] == "??" {
				untracked++
				untrackedFiles = append(untrackedFiles, file)
				continue
			}
			if strings.ContainsRune("MADRC", rune(x)) {
				staged++
				stagedFiles = append(stagedFiles, file)
			} else if x == 'U' {
				conflicts++
			}
			if y == 'M' || y == 'D' {
				modified++
				modifiedFiles = append(modifiedFiles, file)
			}
			continue
		}
		if match := longStatusRE.FindStringSubmatch(raw); match != nil {
			switch match[1] {
			case "both modified":
				conflicts++
			case "modified", "deleted":
				modified++
				modifiedFiles = append(modifiedFiles, strings.TrimSpace(match[2]))
			case "new file", "renamed":
				staged++
				stagedFiles = append(stagedFiles, strings.TrimSpace(match[2]))
			}
		}
	}

	var out strings.Builder
	if branch != "" {
		fmt.Fprintf(&out, "* %s\n", branch)
	}
	appendStatusFiles(&out, "+ Staged", staged, stagedFiles, StatusMaxFiles)
	appendStatusFiles(&out, "~ Modified", modified, modifiedFiles, StatusMaxFiles)
	appendStatusFiles(&out, "? Untracked", untracked, untrackedFiles, StatusMaxUntracked)
	if conflicts > 0 {
		fmt.Fprintf(&out, "conflicts: %d files\n", conflicts)
	}
	if staged == 0 && modified == 0 && untracked == 0 && conflicts == 0 {
		out.WriteString("clean — nothing to commit\n")
	}
	return strings.TrimRight(out.String(), "\n")
}

func appendStatusFiles(out *strings.Builder, label string, count int, files []string, max int) {
	if count == 0 {
		return
	}
	fmt.Fprintf(out, "%s: %d files\n", label, count)
	for _, file := range files[:min(len(files), max)] {
		fmt.Fprintf(out, "   %s\n", file)
	}
	if len(files) > max {
		fmt.Fprintf(out, "   ... +%d more\n", len(files)-max)
	}
}

// GitDiff compacts a unified diff: file headers, hunk-level truncation at
// GitDiffHunkMaxLines and added/removed counters.
func GitDiff(input string) string { return gitDiffWithLimit(input, 500) }

// GitDiffWithLimit is GitDiff with an explicit total output line cap.
func GitDiffWithLimit(input string, maxLines int) string { return gitDiffWithLimit(input, maxLines) }

func gitDiffWithLimit(diff string, maxLines int) string {
	result := make([]string, 0)
	currentFile := ""
	added, removed := 0, 0
	inHunk := false
	hunkShown, hunkSkipped := 0, 0
	wasTruncated := false

	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git"):
			if hunkSkipped > 0 {
				result = append(result, fmt.Sprintf("  ... (%d lines truncated)", hunkSkipped))
				wasTruncated, hunkSkipped = true, 0
			}
			if currentFile != "" && (added > 0 || removed > 0) {
				result = append(result, fmt.Sprintf("  +%d -%d", added, removed))
			}
			currentFile = "unknown"
			if idx := strings.Index(line, " b/"); idx >= 0 {
				currentFile = line[idx+3:]
			}
			result = append(result, "\n"+currentFile)
			added, removed, inHunk, hunkShown = 0, 0, false, 0

		case strings.HasPrefix(line, "@@"):
			if hunkSkipped > 0 {
				result = append(result, fmt.Sprintf("  ... (%d lines truncated)", hunkSkipped))
				wasTruncated, hunkSkipped = true, 0
			}
			inHunk, hunkShown = true, 0
			result = append(result, "  "+line)

		case inHunk:
			switch {
			case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
				added++
				if hunkShown < GitDiffHunkMaxLines {
					result = append(result, "  "+line)
					hunkShown++
				} else {
					hunkSkipped++
				}
			case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
				removed++
				if hunkShown < GitDiffHunkMaxLines {
					result = append(result, "  "+line)
					hunkShown++
				} else {
					hunkSkipped++
				}
			case hunkShown < GitDiffHunkMaxLines && !strings.HasPrefix(line, "\\"):
				if hunkShown > 0 {
					result = append(result, "  "+line)
					hunkShown++
				}
			}
		}

		if len(result) >= maxLines {
			result = append(result, "\n... (more changes truncated)")
			wasTruncated = true
			break
		}
	}
	if hunkSkipped > 0 {
		result = append(result, fmt.Sprintf("  ... (%d lines truncated)", hunkSkipped))
		wasTruncated = true
	}
	if currentFile != "" && (added > 0 || removed > 0) {
		result = append(result, fmt.Sprintf("  +%d -%d", added, removed))
	}
	if wasTruncated {
		result = append(result, "[full diff: rtk git diff --no-compact]")
	}
	return strings.Join(result, "\n")
}

// DedupLog collapses consecutive duplicate lines and blank-line runs, with a
// hard cap of DedupLineMax lines.
func DedupLog(input string) string {
	lines := strings.Split(input, "\n")
	out := make([]string, 0, len(lines))
	prev := ""
	runCount, blankStreak, hasPrev := 0, 0, false

	flushRun := func() {
		if hasPrev && runCount > 1 {
			out = append(out, fmt.Sprintf("  ... (%d duplicate lines)", runCount-1))
		}
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			if blankStreak < 1 {
				out = append(out, line)
			}
			blankStreak++
			flushRun()
			prev, runCount, hasPrev = "", 0, false
			continue
		}
		blankStreak = 0
		if hasPrev && line == prev {
			runCount++
			continue
		}
		flushRun()
		out = append(out, line)
		prev, runCount, hasPrev = line, 1, true
		if len(out) >= DedupLineMax {
			out = append(out, fmt.Sprintf("... (truncated at %d lines)", DedupLineMax))
			return strings.Join(out, "\n")
		}
	}
	flushRun()
	return strings.Join(out, "\n")
}

// TruncateHeadTail keeps the first head lines and last tail lines of a blob,
// replacing the middle with a marker line.
func TruncateHeadTail(lines []string, headCount, tailCount int, marker string) []string {
	if headCount <= 0 {
		headCount = SmartTruncateHead
	}
	if tailCount <= 0 {
		tailCount = SmartTruncateTail
	}
	head := lines[:min(len(lines), headCount)]
	tail := lines[max(0, len(lines)-tailCount):]
	cut := len(lines) - len(head) - len(tail)
	if marker == "" {
		marker = fmt.Sprintf("... +%d lines truncated", cut)
	}
	out := make([]string, 0, len(head)+len(tail)+1)
	out = append(out, head...)
	out = append(out, marker)
	out = append(out, tail...)
	return out
}

// ReadNumbered truncates Cursor/Codex numbered file dumps (N|content).
func ReadNumbered(input string) string {
	lines := strings.Split(input, "\n")
	if len(lines) < SmartTruncateMinLines {
		return input
	}
	return strings.Join(TruncateHeadTail(lines, 0, 0, "... +0 lines truncated (file continues)"), "\n")
}

// SmartTruncate keeps the head and tail of very large unstructured output.
func SmartTruncate(input string) string {
	lines := strings.Split(input, "\n")
	if len(lines) < SmartTruncateMinLines {
		return input
	}
	return strings.Join(TruncateHeadTail(lines, 0, 0, ""), "\n")
}

// SearchList compacts Cursor Glob "Result of search in ..." lists, grouping
// paths by parent directory.
func SearchList(input string) string {
	lines := strings.Split(input, "\n")
	if len(lines) == 0 {
		return input
	}
	header := lines[0]
	paths := make([]string, 0)
	for _, raw := range lines[1:] {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "- ") {
			paths = append(paths, trimmed[2:])
		}
	}
	if len(paths) == 0 {
		return input
	}
	byDir := make(map[string][]string)
	for _, path := range paths {
		dir, name := ".", path
		if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
			dir, name = path[:slash], path[slash+1:]
			if dir == "" {
				dir = "/"
			}
		}
		byDir[dir] = append(byDir[dir], name)
	}
	dirs := make([]string, 0, len(byDir))
	for dir := range byDir {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	var out strings.Builder
	fmt.Fprintf(&out, "%s\n%d files in %d dirs:\n\n", header, len(paths), len(dirs))
	for _, dir := range dirs[:min(len(dirs), SearchListTotalDirMax)] {
		names := byDir[dir]
		fmt.Fprintf(&out, "%s/ (%d):\n", dir, len(names))
		for _, name := range names[:min(len(names), SearchListPerDirMax)] {
			fmt.Fprintf(&out, "  %s\n", name)
		}
		if len(names) > SearchListPerDirMax {
			fmt.Fprintf(&out, "  +%d\n", len(names)-SearchListPerDirMax)
		}
		out.WriteByte('\n')
	}
	if len(dirs) > SearchListTotalDirMax {
		fmt.Fprintf(&out, "+%d more dirs\n", len(dirs)-SearchListTotalDirMax)
	}
	return strings.TrimRight(out.String(), "\n")
}

var (
	cargoErrContRE  = regexp.MustCompile(`^\s*(-->|\||\d+\s*\||=)`)
	npmErrorRE      = regexp.MustCompile(`(?i)^npm (ERR!|error)`)
	yarnErrorRE     = regexp.MustCompile(`(?i)^yarn error`)
	npmDeprecatedRE = regexp.MustCompile(`(?i)^npm warn deprecated`)
	npmWarnRE       = regexp.MustCompile(`(?i)^npm warn`)
	yarnWarnRE      = regexp.MustCompile(`(?i)^yarn warn`)
	rustErrorRE     = regexp.MustCompile(`(?i)^error(\[|:)`)
	rustWarnRE      = regexp.MustCompile(`(?i)^warning(\[|:)`)
	upperErrorRE    = regexp.MustCompile(`(?i)^ERROR:`)
	mavenErrorRE    = regexp.MustCompile(`(?i)^(\[ERROR\]|BUILD FAILED)`)
	mavenWarnRE     = regexp.MustCompile(`(?i)^\[WARNING\]`)
	compilingRE     = regexp.MustCompile(`(?i)^\s*Compiling\s+\S+`)
	downloadingRE   = regexp.MustCompile(`(?i)^\s*(Downloading\s+\S+|Fetching\s+)`)
	summaryRE       = regexp.MustCompile(`(?i)(^(added|removed|changed|audited|installed)\s+\d+\s+package|^\s*Finished\s+|^BUILD SUCCESS|^\d+\s+(vulnerabilities|packages?|warnings?|errors?)|^Successfully (installed|built)|^To address .* issues|^Run \x60npm (audit|fund)\x60|packages are looking for funding)`)
)

// BuildOutput keeps errors, warnings and summaries from build-tool output,
// dropping progress lines such as Compiling/Downloading.
func BuildOutput(input string) string {
	lines := strings.Split(input, "\n")
	if len(lines) == 0 {
		return input
	}
	errors, warnings, deprecations := []string{}, []string{}, []string{}
	summary := ""
	compilingCount, downloadingCount := 0, 0
	inCargoError := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inCargoError {
			if trimmed == "" {
				inCargoError = false
				continue
			}
			if cargoErrContRE.MatchString(line) {
				errors = append(errors, line)
				continue
			}
			inCargoError = false
		}
		if trimmed == "" {
			continue
		}
		switch {
		case npmErrorRE.MatchString(trimmed) || yarnErrorRE.MatchString(trimmed):
			errors = append(errors, line)
		case npmDeprecatedRE.MatchString(trimmed):
			deprecations = append(deprecations, line)
		case npmWarnRE.MatchString(trimmed) || yarnWarnRE.MatchString(trimmed):
			warnings = append(warnings, line)
		case rustErrorRE.MatchString(trimmed) || strings.HasPrefix(trimmed, "error -->"):
			errors = append(errors, line)
			inCargoError = true
		case rustWarnRE.MatchString(trimmed) || strings.HasPrefix(trimmed, "warning -->"):
			warnings = append(warnings, line)
			inCargoError = true
		case upperErrorRE.MatchString(trimmed), mavenErrorRE.MatchString(trimmed):
			errors = append(errors, line)
		case mavenWarnRE.MatchString(trimmed):
			warnings = append(warnings, line)
		case compilingRE.MatchString(trimmed):
			compilingCount++
		case downloadingRE.MatchString(trimmed):
			downloadingCount++
		case summaryRE.MatchString(trimmed):
			if summary == "" {
				summary = line
			} else {
				summary += "\n" + line
			}
		}
	}

	var out strings.Builder
	for _, d := range deprecations[:min(len(deprecations), 3)] {
		out.WriteString(d)
		out.WriteString("\n")
	}
	if len(deprecations) > 3 {
		fmt.Fprintf(&out, "... +%d more deprecated packages\n", len(deprecations)-3)
	}
	if compilingCount > 0 {
		fmt.Fprintf(&out, "Compiled %d packages\n", compilingCount)
	}
	if downloadingCount > 0 {
		fmt.Fprintf(&out, "Downloaded %d packages\n", downloadingCount)
	}
	for _, e := range errors {
		out.WriteString(e)
		out.WriteString("\n")
	}
	for _, w := range warnings[:min(len(warnings), 5)] {
		out.WriteString(w)
		out.WriteString("\n")
	}
	if len(warnings) > 5 {
		fmt.Fprintf(&out, "... +%d more warnings\n", len(warnings)-5)
	}
	if summary != "" {
		out.WriteString(summary)
		out.WriteString("\n")
	}
	result := strings.TrimRight(out.String(), "\n")
	if result == "" {
		return input
	}
	return result
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
