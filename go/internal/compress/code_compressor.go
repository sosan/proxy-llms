package compress

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
)

// CodeCompressor — Go port of headroom's code_compressor.py. For Go source
// it uses the stdlib AST to keep declarations and doc comments while eliding
// function bodies; other languages get the lexical fallback (strip comments,
// collapse blank runs and repeated lines). tree-sitter would need cgo and is
// deliberately avoided.

// CompressCode compresses source code. Returns the compressed text and
// whether it changed.
func CompressCode(content string, store *CcrStore) (string, bool) {
	if len(content) < 400 {
		return content, false
	}
	if isGoSource(content) {
		if out, ok := compressGoAST(content, store); ok {
			return out, true
		}
	}
	return compressLexical(content, store), true
}

func isGoSource(s string) bool {
	head := s
	if len(head) > 200 {
		head = head[:200]
	}
	return strings.Contains(head, "package ") && (strings.Contains(head, "func ") || strings.Contains(head, "import "))
}

// compressGoAST keeps package/imports/type/const/var declarations and func
// signatures with doc comments; bodies longer than maxBodyLines are elided.
func compressGoAST(src string, store *CcrStore) (string, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "src.go", src, parser.ParseComments)
	if err != nil {
		return "", false
	}
	lines := strings.Split(src, "\n")
	const maxBodyLines = 3
	type span struct{ start, end int } // 1-based line range to replace
	var elisions []span
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start := fset.Position(fn.Body.Pos()).Line
		end := fset.Position(fn.Body.End()).Line
		if end-start+1 > maxBodyLines {
			elisions = append(elisions, span{start, end})
		}
	}
	if len(elisions) == 0 {
		return "", false
	}
	out := make([]string, 0, len(lines))
	skip := 0
	for i, ln := range lines {
		lineNo := i + 1
		if skip < len(elisions) && lineNo > elisions[skip].end {
			skip++
		}
		if skip < len(elisions) && lineNo > elisions[skip].start && lineNo <= elisions[skip].end {
			if lineNo == elisions[skip].start+1 {
				out = append(out, "\t\t// … body elided ("+strconv.Itoa(elisions[skip].end-elisions[skip].start)+" lines, recoverable via CCR) …")
			}
			continue
		}
		out = append(out, ln)
	}
	result := strings.Join(out, "\n")
	if store != nil {
		result = "// original (" + strconv.Itoa(len(src)) + " bytes) stashed: " + store.Stash(src) + "\n" + result
	}
	return result, true
}

var commentPrefixes = []string{"//", "#", "/*", "*", "<!--", "--", ";", "'"}

// compressLexical is the fallback for non-Go languages: drop comment-only
// lines, collapse 3+ blank lines, collapse runs of identical lines.
func compressLexical(src string, store *CcrStore) string {
	lines := strings.Split(src, "\n")
	out := make([]string, 0, len(lines))
	blankRun := 0
	last := ""
	repeat := 0
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			blankRun++
			if blankRun <= 1 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		if isCommentLine(t) {
			continue
		}
		if t == last {
			repeat++
			continue
		}
		if repeat > 0 {
			out = append(out, "// … repeated "+strconv.Itoa(repeat)+" more …")
			repeat = 0
		}
		last = t
		out = append(out, ln)
	}
	if repeat > 0 {
		out = append(out, "// … repeated "+strconv.Itoa(repeat)+" more …")
	}
	result := strings.Join(out, "\n")
	if store != nil && len(result) < len(src) {
		result = "<!-- original stashed: " + store.Stash(src) + " -->\n" + result
	}
	return result
}

func isCommentLine(t string) bool {
	for _, p := range commentPrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}
