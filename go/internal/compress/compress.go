package compress

import (
	"strings"
)

// Options controls message-level compression.
type Options struct {
	Query         string    // last user message, used as BM25 query
	Store         *CcrStore // CCR backend; nil disables stashing
	CompressUser  bool      // also compress user messages (default: only tool/assistant)
	MinContentLen int       // skip contents shorter than this (default 800)
}

// Stats reports the effect of a CompressMessages run.
type Stats struct {
	TokensBefore int
	TokensAfter  int
	Messages     int
	Compressed   int
}

func (s Stats) Ratio() float64 {
	if s.TokensBefore == 0 {
		return 0
	}
	return 1 - float64(s.TokensAfter)/float64(s.TokensBefore)
}

func estimateTokensStr(s string) int { return len(s) / 4 }

// CompressMessages walks an OpenAI-style messages array and compresses the
// content of tool/assistant messages (and user messages when
// Options.CompressUser is set). Content is routed by DetectContentType:
// JSON → SmartCrusher, code → CodeCompressor, everything else → TextCrusher.
func CompressMessages(messages []any, opts Options) ([]any, Stats) {
	minLen := opts.MinContentLen
	if minLen <= 0 {
		minLen = 800
	}
	stats := Stats{Messages: len(messages)}
	out := make([]any, len(messages))
	for i, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			out[i] = m
			continue
		}
		role, _ := msg["role"].(string)
		// User messages are skipped for plain text, but Anthropic-format
		// payloads carry tool_result blocks inside user messages — those are
		// always eligible (handled per-block below).
		compressRole := role == "tool" || role == "assistant" || (role == "user" && opts.CompressUser)
		stats.Messages++
		clone := map[string]any{}
		for k, v := range msg {
			clone[k] = v
		}
		if c, ok := msg["content"]; ok {
			switch cv := c.(type) {
			case string:
				if compressRole && len(cv) >= minLen {
					stats.TokensBefore += estimateTokensStr(cv)
					compressed := crushByType(cv, opts)
					if compressed != cv {
						stats.Compressed++
					}
					stats.TokensAfter += estimateTokensStr(compressed)
					clone["content"] = compressed
				}
			case []any:
				newParts, before, after, changed := compressContentBlocks(cv, compressRole, opts, minLen)
				stats.TokensBefore += before
				stats.TokensAfter += after
				if changed {
					stats.Compressed++
					clone["content"] = newParts
				}
			}
		}
		out[i] = clone
	}
	return out, stats
}

// compressContentBlocks walks Anthropic/OpenAI content blocks. tool_result
// blocks are compressed regardless of role (they sit in user messages in the
// Anthropic API); text blocks only when the role itself is eligible.
func compressContentBlocks(parts []any, compressRole bool, opts Options, minLen int) ([]any, int, int, bool) {
	out := make([]any, len(parts))
	before, after := 0, 0
	changed := false
	for i, p := range parts {
		part, ok := p.(map[string]any)
		if !ok {
			out[i] = p
			continue
		}
		clone := map[string]any{}
		for k, v := range part {
			clone[k] = v
		}
		ptype, _ := part["type"].(string)
		switch ptype {
		case "tool_result":
			switch c := part["content"].(type) {
			case string:
				if len(c) >= minLen {
					before += estimateTokensStr(c)
					crushed := crushByType(c, opts)
					after += estimateTokensStr(crushed)
					if crushed != c {
						changed = true
						clone["content"] = crushed
					}
				}
			case []any:
				nb, b, a, ch := compressContentBlocks(c, true, opts, minLen)
				before += b
				after += a
				if ch {
					changed = true
					clone["content"] = nb
				}
			}
		default:
			if compressRole {
				if t, ok := part["text"].(string); ok && len(t) >= minLen {
					before += estimateTokensStr(t)
					crushed := crushByType(t, opts)
					after += estimateTokensStr(crushed)
					if crushed != t {
						changed = true
						clone["text"] = crushed
					}
				} else if t, ok := part["text"].(string); ok {
					before += estimateTokensStr(t)
					after += estimateTokensStr(t)
				}
			}
		}
		out[i] = clone
	}
	return out, before, after, changed
}

func crushByType(content string, opts Options) string {
	switch DetectContentType(content) {
	case TypeJSON:
		r := CrushJSON(content, opts.Query, opts.Store, DefaultCrusherConfig())
		return r.Compressed
	case TypeCode:
		out, _ := CompressCode(content, opts.Store)
		return out
	default:
		out, _ := CrushText(content, opts.Query, opts.Store)
		return out
	}
}

// ExtractQuery returns the text of the last user message, used as the BM25
// query for relevance scoring.
func ExtractQuery(messages []any) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role != "user" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if strings.TrimSpace(c) != "" {
				return c
			}
		case []any:
			var sb strings.Builder
			for _, p := range c {
				if part, ok := p.(map[string]any); ok {
					if t, ok := part["text"].(string); ok {
						sb.WriteString(t)
						sb.WriteString("\n")
					}
				}
			}
			if s := sb.String(); strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}
