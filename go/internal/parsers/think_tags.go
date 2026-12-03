// Package parsers ports the TypeScript streaming text parsers to Go:
// think-tag extraction and heuristic tool-call detection.
package parsers

import (
	"regexp"
	"strings"
)

// ContentType identifies a chunk produced by the think-tag parser.
type ContentType string

const (
	// ContentTypeText is ordinary user-visible text.
	ContentTypeText ContentType = "text"
	// ContentTypeThinking is text extracted from a reasoning tag.
	ContentTypeThinking ContentType = "thinking"
)

// ThinkChunk is one contiguous chunk emitted by ThinkTagParser.
type ThinkChunk struct {
	Type    ContentType
	Content string
}

// ThinkOpenTags lists the reasoning tag variants understood by the parser.
// The TypeScript parser only handles <think>; the other variants are used by
// several OpenAI-compatible models and are handled by the proxy as well.
var ThinkOpenTags = []string{"<think>", "<thinking>", "<reasoning>"}

var anyThinkTagRE = regexp.MustCompile(`</?(think|thinking|reasoning)>`)

// HasThinkTags reports whether content contains an opening or closing
// reasoning tag.
func HasThinkTags(content string) bool {
	return anyThinkTagRE.MatchString(content)
}

// ParseThinkTags splits content into clean user-visible text and the text
// found inside reasoning tags. Multiple reasoning blocks are concatenated with
// a newline; orphan closing tags are dropped, as in the TS parser.
func ParseThinkTags(content string) (clean string, thinking string) {
	p := NewThinkTagParser()
	chunks := p.Feed(content)
	if tail := p.Flush(); tail != nil {
		chunks = append(chunks, *tail)
	}
	var textParts, thinkParts []string
	for _, chunk := range chunks {
		if chunk.Type == ContentTypeThinking {
			thinkParts = append(thinkParts, chunk.Content)
		} else {
			textParts = append(textParts, chunk.Content)
		}
	}
	return strings.Join(textParts, ""), strings.Join(thinkParts, "\n")
}

// ThinkTagParser is the stateful, chunk-safe port of ThinkTagParser. Feed can
// be called with arbitrary slices of a stream (even mid-tag); Flush releases
// the final buffered chunk.
type ThinkTagParser struct {
	state       ContentType
	buffer      string
	currentOpen string
}

// NewThinkTagParser creates a parser in the TEXT state.
func NewThinkTagParser() *ThinkTagParser {
	return &ThinkTagParser{state: ContentTypeText}
}

// Feed appends text to the parser buffer and returns all chunks that could be
// safely emitted.
func (p *ThinkTagParser) Feed(text string) []ThinkChunk {
	if text == "" {
		return nil
	}
	p.buffer += text
	chunks := make([]ThinkChunk, 0, 2)

	for {
		if p.state == ContentTypeText {
			idx, tag, found := earliestOpen(p.buffer)
			if found {
				if idx > 0 {
					chunks = append(chunks, ThinkChunk{Type: ContentTypeText, Content: p.buffer[:idx]})
				}
				p.buffer = p.buffer[idx+len(tag):]
				p.currentOpen = tag
				p.state = ContentTypeThinking
				continue
			}
			// Orphan closing tags are skipped.
			if closeIdx, closeTag, ok := earliestClose(p.buffer); ok {
				if closeIdx > 0 {
					chunks = append(chunks, ThinkChunk{Type: ContentTypeText, Content: p.buffer[:closeIdx]})
				}
				p.buffer = p.buffer[closeIdx+len(closeTag):]
				continue
			}
			// No complete tag: emit safe text, keep a potential tag prefix.
			if lt := strings.IndexByte(p.buffer, '<'); lt >= 0 {
				if lt > 0 {
					chunks = append(chunks, ThinkChunk{Type: ContentTypeText, Content: p.buffer[:lt]})
				}
				p.buffer = p.buffer[lt:]
			} else {
				if p.buffer != "" {
					chunks = append(chunks, ThinkChunk{Type: ContentTypeText, Content: p.buffer})
				}
				p.buffer = ""
			}
			return chunks
		}

		closeTag := closeForOpen(p.currentOpen)
		if idx := strings.Index(p.buffer, closeTag); idx >= 0 {
			if idx > 0 {
				chunks = append(chunks, ThinkChunk{Type: ContentTypeThinking, Content: p.buffer[:idx]})
			}
			p.buffer = p.buffer[idx+len(closeTag):]
			p.state = ContentTypeText
			p.currentOpen = ""
			continue
		}
		// No complete close tag: emit safe thinking, keep a potential prefix.
		if lt := strings.IndexByte(p.buffer, '<'); lt >= 0 {
			if lt > 0 {
				chunks = append(chunks, ThinkChunk{Type: ContentTypeThinking, Content: p.buffer[:lt]})
			}
			p.buffer = p.buffer[lt:]
		} else {
			if p.buffer != "" {
				chunks = append(chunks, ThinkChunk{Type: ContentTypeThinking, Content: p.buffer})
			}
			p.buffer = ""
		}
		return chunks
	}
}

// Flush returns the final buffered chunk, if any, and resets the parser.
func (p *ThinkTagParser) Flush() *ThinkChunk {
	if p.buffer == "" {
		return nil
	}
	chunk := &ThinkChunk{Type: p.state, Content: p.buffer}
	p.buffer = ""
	p.state = ContentTypeText
	p.currentOpen = ""
	return chunk
}

func earliestOpen(s string) (int, string, bool) {
	best := -1
	var tag string
	for _, candidate := range ThinkOpenTags {
		if idx := strings.Index(s, candidate); idx >= 0 && (best < 0 || idx < best) {
			best, tag = idx, candidate
		}
	}
	return best, tag, best >= 0
}

func earliestClose(s string) (int, string, bool) {
	best := -1
	var tag string
	for _, open := range ThinkOpenTags {
		candidate := closeForOpen(open)
		if idx := strings.Index(s, candidate); idx >= 0 && (best < 0 || idx < best) {
			best, tag = idx, candidate
		}
	}
	return best, tag, best >= 0
}

func closeForOpen(open string) string {
	if open == "" {
		return "</think>"
	}
	return "</" + open[1:]
}
