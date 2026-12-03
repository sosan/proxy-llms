package rtk

import (
	"strings"
	"testing"

	"proxy-llms-go/internal/types"
)

func largeDiff() string {
	var b strings.Builder
	b.WriteString("diff --git a/file.txt b/file.txt\n")
	for i := 0; i < 40; i++ {
		b.WriteString("+added line with padding to exceed minimum size ")
		b.WriteString(strings.Repeat("x", 8))
		b.WriteByte('\n')
	}
	return b.String()
}

func TestGrepFilter(t *testing.T) {
	out := Grep("a.ts:12:  match\nb.ts:7:other\nnot a match\na.ts:13: another")
	if !strings.HasPrefix(out, "3 matches in 2F:") || !strings.Contains(out, "[file] a.ts (2):") || !strings.Contains(out, "  12: match") {
		t.Fatalf("grep output = %q", out)
	}
}

func TestFindAndTreeFilters(t *testing.T) {
	out := Find("src/a.go\nsrc/b.go\ndocs/readme.md")
	if !strings.HasPrefix(out, "3 files in 2 dirs:") || !strings.Contains(out, "src/ (2):") || !strings.Contains(out, "  a.go") {
		t.Fatalf("find output = %q", out)
	}
	tree := Tree("\nroot\n├── a\n└── b\n\n5 directories, 23 files\n")
	if strings.Contains(tree, "directories") || strings.HasPrefix(tree, "\n") || strings.HasSuffix(tree, "\n") {
		t.Fatalf("tree output = %q", tree)
	}
}

func TestLSFilter(t *testing.T) {
	out := Ls("total 8\ndrwxr-xr-x  2 u u 4096 Jan  2 2024 src\n-rw-r--r--  1 u u 1024 Jan  2 2024 main.go\n-rw-r--r--  1 u u   10 Jan  2 2024 notes.md\n")
	if !strings.Contains(out, "src/\n") || !strings.Contains(out, "main.go  1.0K") || !strings.Contains(out, "notes.md  10B") || !strings.Contains(out, "Summary: 2 files, 1 dirs") {
		t.Fatalf("ls output = %q", out)
	}
}

func TestGitStatusFilter(t *testing.T) {
	out := GitStatus("On branch main\nChanges not staged for commit:\n  modified:   src/a.go\nUntracked files:\n  new.txt")
	if !strings.Contains(out, "* main") || !strings.Contains(out, "~ Modified: 1 files") || !strings.Contains(out, "   src/a.go") {
		t.Fatalf("git status output = %q", out)
	}
	if got := GitStatus(""); got != "Clean working tree" {
		t.Fatalf("empty git status = %q", got)
	}
	porcelain := GitStatus("## main\n M modified.go\n?? untracked.go")
	if !strings.Contains(porcelain, "* main") || !strings.Contains(porcelain, "? Untracked: 1 files") {
		t.Fatalf("porcelain status = %q", porcelain)
	}
}

func TestGitDiffFilter(t *testing.T) {
	out := GitDiff("diff --git a/x b/x\n@@ -1 +1 @@\n-old\n+new\n")
	if !strings.Contains(out, "\nx\n") || !strings.Contains(out, "  @@ -1 +1 @@") || !strings.Contains(out, "  +1 -1") {
		t.Fatalf("git diff output = %q", out)
	}
}

func TestDedupLogAndTruncation(t *testing.T) {
	out := DedupLog("a\na\na\n\nb\nb")
	if !strings.Contains(out, "  ... (2 duplicate lines)") || !strings.Contains(out, "  ... (1 duplicate lines)") {
		t.Fatalf("dedup output = %q", out)
	}
	lines := make([]string, 300)
	for i := range lines {
		lines[i] = "line"
	}
	truncated := SmartTruncate(strings.Join(lines, "\n"))
	if strings.Count(truncated, "\n")+1 >= 300 || !strings.Contains(truncated, "lines truncated") {
		t.Fatalf("smart truncate output lines = %d", strings.Count(truncated, "\n")+1)
	}
	numbered := make([]string, 300)
	for i := range numbered {
		numbered[i] = "  " + leadingNumber(i+1) + "|content"
	}
	out = ReadNumbered(strings.Join(numbered, "\n"))
	if !strings.Contains(out, "file continues") {
		t.Fatalf("read numbered output = %q", out)
	}
}

func leadingNumber(n int) string {
	s := ""
	if n < 10 {
		s = "  "
	} else if n < 100 {
		s = " "
	}
	return s + itoa(n)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func TestSearchListFilter(t *testing.T) {
	out := SearchList("Result of search in 'src' (total 3 files):\n- src/a.go\n- src/b.go\n- docs/readme.md")
	if !strings.Contains(out, "3 files in 2 dirs:") || !strings.Contains(out, "src/ (2):") || strings.HasSuffix(out, "\n") {
		t.Fatalf("search list output = %q", out)
	}
}

func TestBuildOutputFilter(t *testing.T) {
	out := BuildOutput("Compiling crate-a\nCompiling crate-b\nwarning: unused variable\nERROR: boom\nFINISHED")
	if !strings.Contains(out, "Compiled 2 packages") || !strings.Contains(out, "ERROR: boom") || strings.Contains(out, "Compiling crate-a") {
		t.Fatalf("build output = %q", out)
	}
}

func TestAutoDetectAndRegistry(t *testing.T) {
	cases := map[string]string{
		FilterGitDiff:     "diff --git a/x b/x\n@@ -1 +1 @@\n+long added line to cross the detection window\n",
		FilterGrep:        "a.go:1:first\nb.go:2:second\nc.go:3:third\nd.go:4:fourth\ne.go:5:fifth\n",
		FilterBuildOutput: "npm warn deprecated old@1.0\nadded 12 packages\n",
		FilterGitStatus:   "On branch main\nChanges not staged for commit:\nmodified: src/a.go\n",
		FilterTree:        "root\n├── a\n└── b\n",
		FilterSearchList:  "Result of search in 'src' (total 2 files):\n- src/a.go\n- src/b.go\n",
	}
	for expected, input := range cases {
		f := AutoDetectFilter(input)
		if f == nil || f.Name != expected {
			t.Fatalf("AutoDetectFilter(%q) = %v, want %s", expected, f, expected)
		}
	}
	if ResolveFilter("rg").Name != FilterGrep || ResolveFilter("fd").Name != FilterFind {
		t.Fatal("rg/fd aliases not resolved")
	}
	if ResolveFilter("unknown") != nil {
		t.Fatal("unknown filter resolved")
	}
	if SafeApply(nil, "raw") != "raw" || SafeApply(Registry[FilterGrep], "garbage") != "garbage" {
		t.Fatal("SafeApply passthrough failed")
	}
	panicking := &Filter{Name: "panic", Fn: func(string) string { panic("boom") }}
	if got := SafeApply(panicking, "raw"); got != "raw" {
		t.Fatalf("SafeApply after panic = %q", got)
	}
}

func TestCompressMessagesAndLog(t *testing.T) {
	diff := largeDiff()
	body := types.Payload{
		"messages": []any{
			map[string]any{"role": "user", "content": "hello"},
			map[string]any{"role": "tool", "content": diff},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "content": diff},
				map[string]any{"type": "tool_result", "content": diff, "is_error": true},
			}},
		},
	}
	stats := CompressMessages(body, true)
	if len(stats.Hits) != 2 {
		t.Fatalf("hits = %+v", stats.Hits)
	}
	if stats.Hits[0].Filter != FilterGitDiff || stats.Hits[0].Shape != "openai-tool" {
		t.Fatalf("hit = %+v", stats.Hits[0])
	}
	if stats.BytesAfter >= stats.BytesBefore {
		t.Fatalf("stats = %+v", stats)
	}
	if strings.Contains(asStringMap(body.Messages()[1])["content"].(string), "diff --git") {
		t.Fatal("tool content was not compressed in place")
	}
	blocks := asSliceAny(asStringMap(body.Messages()[2])["content"])
	if strings.Contains(asStringMap(blocks[0])["content"].(string), "diff --git") {
		t.Fatal("tool_result block was not compressed")
	}
	if asStringMap(blocks[1])["content"] != diff {
		t.Fatal("error tool_result was modified")
	}
	logLine := FormatRtkLog(stats)
	if !strings.Contains(logLine, "[RTK] saved ") || !strings.Contains(logLine, "git-diff") || !strings.Contains(logLine, "hits=2") {
		t.Fatalf("log = %q", logLine)
	}
	if FormatRtkLog(CompressionStats{}) != "" {
		t.Fatal("empty stats should produce empty log")
	}
}

func TestCompressMessagesDisabledAndOtherShapes(t *testing.T) {
	diff := largeDiff()
	disabled := types.Payload{"messages": []any{map[string]any{"role": "tool", "content": diff}}}
	if got := CompressMessages(disabled, false); got.BytesBefore != 0 || len(got.Hits) != 0 {
		t.Fatalf("disabled stats = %+v", got)
	}
	if asMapOf(disabled.Messages()[0])["content"] != diff {
		t.Fatal("disabled compression mutated the payload")
	}

	responses := types.Payload{"input": []any{map[string]any{
		"type": "function_call_output", "output": []any{map[string]any{"type": "input_text", "text": diff}},
	}}}
	stats := CompressMessages(responses, true)
	if len(stats.Hits) != 1 || stats.Hits[0].Shape != "openai-responses-array" {
		t.Fatalf("responses stats = %+v", stats.Hits)
	}

	kiro := types.Payload{"conversationState": map[string]any{
		"history": []any{map[string]any{"userInputMessage": map[string]any{
			"userInputMessageContext": map[string]any{"toolResults": []any{
				map[string]any{"status": "success", "content": []any{map[string]any{"text": diff}}},
				map[string]any{"status": "error", "content": []any{map[string]any{"text": diff}}},
			}},
		}}},
	}}
	stats = CompressMessages(kiro, true)
	if len(stats.Hits) != 1 || stats.Hits[0].Shape != "kiro-tool-result" {
		t.Fatalf("kiro stats = %+v", stats.Hits)
	}
}

func TestInjectCaveman(t *testing.T) {
	openAI := types.Payload{"messages": []any{
		map[string]any{"role": "system", "content": "Base"},
		map[string]any{"role": "user", "content": "hi"},
	}}
	InjectCaveman(openAI, "openai", CavemanLevelFull)
	if !strings.Contains(asMapOf(openAI.Messages()[0])["content"].(string), CavemanPrompts[CavemanLevelFull]) {
		t.Fatalf("openai system = %v", openAI.Messages()[0])
	}

	prepend := types.Payload{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	InjectCaveman(prepend, "openai", CavemanLevelLite)
	if asMapOf(prepend.Messages()[0])["role"] != "system" || asMapOf(prepend.Messages()[0])["content"] != CavemanPrompts[CavemanLevelLite] {
		t.Fatalf("prepended = %v", prepend.Messages()[0])
	}

	claude := types.Payload{"system": []any{
		map[string]any{"type": "text", "text": "one"},
		map[string]any{"type": "text", "text": "cached", "cache_control": map[string]any{"type": "ephemeral"}},
	}}
	InjectCaveman(claude, "anthropic", CavemanLevelUltra)
	blocks := asSliceAny(claude["system"])
	if len(blocks) != 3 || asMapOf(blocks[1])["text"] != CavemanPrompts[CavemanLevelUltra] || asMapOf(blocks[2])["cache_control"] == nil {
		t.Fatalf("claude system = %v", blocks)
	}

	gemini := types.Payload{"request": map[string]any{}}
	InjectCaveman(gemini, "antigravity", CavemanLevelLite)
	request := asMapOf(gemini["request"])
	parts := asSliceAny(asMapOf(request["systemInstruction"])["parts"])
	if len(parts) != 1 || asMapOf(parts[0])["text"] != CavemanPrompts[CavemanLevelLite] {
		t.Fatalf("gemini system = %v", request)
	}

	noOp := types.Payload{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	InjectCaveman(noOp, "openai", "unknown")
	if len(noOp.Messages()) != 1 {
		t.Fatal("unknown level mutated the payload")
	}
}

func asMapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asStringMap(v any) map[string]any { return asMapOf(v) }

func asSliceAny(v any) []any {
	a, _ := v.([]any)
	return a
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
