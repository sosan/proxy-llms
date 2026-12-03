package parsers

import (
	"strings"
	"testing"
)

func TestParseThinkTags(t *testing.T) {
	clean, thinking := ParseThinkTags("Hello <think>reasoning</think> world")
	if clean != "Hello  world" || thinking != "reasoning" {
		t.Fatalf("clean=%q thinking=%q", clean, thinking)
	}
	clean, thinking = ParseThinkTags("A <thinking>one</thinking> B <reasoning>two</reasoning> C")
	if clean != "A  B  C" || thinking != "one\ntwo" {
		t.Fatalf("clean=%q thinking=%q", clean, thinking)
	}
	clean, thinking = ParseThinkTags("Hello </think> world")
	if clean != "Hello  world" || thinking != "" {
		t.Fatalf("orphan close: clean=%q thinking=%q", clean, thinking)
	}
	clean, thinking = ParseThinkTags("日本語 <think>思考中 🤔</think> 結果")
	if !strings.Contains(clean, "日本語") || !strings.Contains(clean, "結果") || thinking != "思考中 🤔" {
		t.Fatalf("unicode: clean=%q thinking=%q", clean, thinking)
	}
	clean, thinking = ParseThinkTags("prefix <think>unclosed")
	if clean != "prefix " || thinking != "unclosed" {
		t.Fatalf("unclosed: clean=%q thinking=%q", clean, thinking)
	}
}

func TestHasThinkTags(t *testing.T) {
	for _, text := range []string{"<think>x</think>", "<thinking>x</thinking>", "<reasoning>x", "</think>"} {
		if !HasThinkTags(text) {
			t.Fatalf("HasThinkTags(%q) = false", text)
		}
	}
	if HasThinkTags("plain text") {
		t.Fatal("HasThinkTags matched plain text")
	}
}

func TestThinkTagParserStreaming(t *testing.T) {
	p := NewThinkTagParser()
	if got := p.Feed("Hello <thi"); len(got) != 1 || got[0] != (ThinkChunk{Type: ContentTypeText, Content: "Hello "}) {
		t.Fatalf("chunk1 = %v", got)
	}
	if got := p.Feed("nk>reasoning </th"); len(got) != 1 || got[0] != (ThinkChunk{Type: ContentTypeThinking, Content: "reasoning "}) {
		t.Fatalf("chunk2 = %v", got)
	}
	if got := p.Feed("ink> world"); len(got) != 1 || got[0] != (ThinkChunk{Type: ContentTypeText, Content: " world"}) {
		t.Fatalf("chunk3 = %v", got)
	}
	if tail := p.Flush(); tail != nil {
		t.Fatalf("unexpected tail = %v", tail)
	}

	q := NewThinkTagParser()
	q.Feed("Hello <think>partial </thi")
	tail := q.Flush()
	if tail == nil || tail.Type != ContentTypeThinking || !strings.Contains(tail.Content, "</thi") {
		t.Fatalf("flush tail = %v", tail)
	}
}

func TestParseHeuristicToolCallsFunctionFormat(t *testing.T) {
	clean, calls := ParseHeuristicToolCalls("Let us call a tool. ● <function=Grep><parameter=pattern>hello</parameter><parameter=path>.</parameter>")
	if !strings.Contains(clean, "Let us call a tool.") || len(calls) != 1 {
		t.Fatalf("clean=%q calls=%v", clean, calls)
	}
	call := calls[0]
	if call.Name != "Grep" || call.Arguments["pattern"] != "hello" || call.Arguments["path"] != "." {
		t.Fatalf("call = %+v", call)
	}
	if !strings.HasPrefix(call.ID, "toolu_heuristic_") {
		t.Fatalf("id = %q", call.ID)
	}
}

func TestParseHeuristicToolCallsWebToolsAndControlTokens(t *testing.T) {
	_, calls := ParseHeuristicToolCalls("Use WebFetch {\"url\": \"https://example.com\", \"prompt\": \"Summarize\"}")
	if len(calls) != 1 || calls[0].Name != "WebFetch" || calls[0].Arguments["url"] != "https://example.com" {
		t.Fatalf("WebFetch calls = %+v", calls)
	}
	_, calls = ParseHeuristicToolCalls("Use WebSearch {\"query\": \"DeepSeek V4\"}")
	if len(calls) != 1 || calls[0].Name != "WebSearch" || calls[0].Arguments["query"] != "DeepSeek V4" {
		t.Fatalf("WebSearch calls = %+v", calls)
	}
	clean, calls := ParseHeuristicToolCalls("Hello <|control|> world")
	if clean != "Hello  world" || len(calls) != 0 {
		t.Fatalf("control tokens: clean=%q calls=%v", clean, calls)
	}
	clean, calls = ParseHeuristicToolCalls("plain text")
	if clean != "plain text" || len(calls) != 0 {
		t.Fatalf("plain: clean=%q calls=%v", clean, calls)
	}
}

func TestHeuristicToolParserStreaming(t *testing.T) {
	p := NewHeuristicToolParser()
	_, first := p.Feed("● <function=Write>")
	if len(first) != 1 || first[0].Name != "Write" || len(first[0].Arguments) != 0 {
		t.Fatalf("first = %+v", first)
	}
	filtered, second := p.Feed("<parameter=path>test.txt</parameter>")
	if len(second) != 0 || filtered != "<parameter=path>test.txt</parameter>" {
		t.Fatalf("second: filtered=%q calls=%+v", filtered, second)
	}
	_, tail := p.Feed("● <function=Bash><parameter=command>ls -la")
	flushed := p.Flush()
	if len(flushed) != 1 || flushed[0].Name != "Bash" || flushed[0].Arguments["command"] != "ls -la" {
		t.Fatalf("flushed = %+v", flushed)
	}
	_ = tail
}
