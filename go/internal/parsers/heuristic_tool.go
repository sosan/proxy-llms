package parsers

import (
	"regexp"
	"strings"
)

// ToolCall is a tool call detected in plain text by the heuristic parser.
type ToolCall struct {
	ID        string
	Name      string
	Arguments map[string]any
}

var (
	controlTokenRE  = regexp.MustCompile(`<\|[^|]{1,80}\|>`)
	functionStartRE = regexp.MustCompile(`●\s*<function=([^>]+)>`)
	parameterRE     = regexp.MustCompile(`(?s)<parameter=([^>]+)>(.*?)(</parameter>|$)`)
	partialParamRE  = regexp.MustCompile(`(?s)<parameter=([^>]+)>(.*)$`)
	webToolRE       = regexp.MustCompile(`(?i)(use\s+)?(WebFetch|WebSearch)\b(?s:.*?)(\{.*?\})`)
)

const (
	heuristicStateText int = iota
	heuristicStateMatchingFunction
	heuristicStateParsingParameters
)

// ParseHeuristicToolCalls detects tool calls in a complete text block and
// returns the remaining clean text plus the calls. It is the stateless
// equivalent of HeuristicToolParser.Feed(text) followed by Flush().
func ParseHeuristicToolCalls(content string) (clean string, calls []ToolCall) {
	p := NewHeuristicToolParser()
	clean, calls = p.Feed(content)
	return clean, append(calls, p.Flush()...)
}

// HeuristicToolParser is the stateful port of the TypeScript parser. Some
// models emit tool calls as text, either as "● <function=...><parameter=...>"
// or as a WebFetch/WebSearch name followed by a JSON object.
type HeuristicToolParser struct {
	state               int
	buffer              string
	currentToolID       string
	currentFunctionName string
	currentParameters   map[string]any
}

// NewHeuristicToolParser creates an empty parser in the TEXT state.
func NewHeuristicToolParser() *HeuristicToolParser {
	return &HeuristicToolParser{
		state:             heuristicStateText,
		currentParameters: map[string]any{},
	}
}

// Feed appends text, strips control tokens and returns safe text plus any
// complete tool calls found so far.
func (p *HeuristicToolParser) Feed(text string) (string, []ToolCall) {
	p.buffer += text
	p.buffer = stripControlTokens(p.buffer)

	detected := make([]ToolCall, 0)
	parts := make([]string, 0, 2)

	p.buffer = p.extractWebToolJSONCalls(p.buffer, &detected)

	for {
		switch p.state {
		case heuristicStateText:
			idx := strings.Index(p.buffer, "●")
			if idx >= 0 {
				parts = append(parts, p.buffer[:idx])
				p.buffer = p.buffer[idx:]
				p.state = heuristicStateMatchingFunction
				continue
			}
			if prefix := p.splitIncompleteControlTokenTail(); prefix != "" {
				parts = append(parts, prefix)
				break
			}
			parts = append(parts, p.buffer)
			p.buffer = ""
			break

		case heuristicStateMatchingFunction:
			match := functionStartRE.FindStringSubmatchIndex(p.buffer)
			if match != nil {
				p.currentFunctionName = strings.TrimSpace(p.buffer[match[2]:match[3]])
				p.currentToolID = heuristicToolID()
				p.currentParameters = map[string]any{}
				p.buffer = p.buffer[match[1]:]
				p.state = heuristicStateParsingParameters
				continue
			}
			if len(p.buffer) > 100 {
				parts = append(parts, p.buffer[:1])
				p.buffer = p.buffer[1:]
				p.state = heuristicStateText
				continue
			}
			break

		case heuristicStateParsingParameters:
			for {
				match := parameterRE.FindStringSubmatchIndex(p.buffer)
				if match == nil || !strings.Contains(p.buffer[match[0]:match[1]], "</parameter>") {
					break
				}
				if pre := p.buffer[:match[0]]; pre != "" {
					parts = append(parts, pre)
				}
				key := strings.TrimSpace(p.buffer[match[2]:match[3]])
				val := strings.TrimSpace(p.buffer[match[4]:match[5]])
				p.currentParameters[key] = val
				p.buffer = p.buffer[match[1]:]
			}

			finished := false
			if idx := strings.Index(p.buffer, "●"); idx >= 0 {
				if idx > 0 {
					parts = append(parts, p.buffer[:idx])
					p.buffer = p.buffer[idx:]
				}
				finished = true
			} else if len(p.buffer) > 0 && !strings.HasPrefix(strings.TrimSpace(p.buffer), "<") {
				if !strings.Contains(p.buffer, "<parameter=") {
					parts = append(parts, p.buffer)
					p.buffer = ""
					finished = true
				}
			} else if len(p.buffer) == 0 {
				finished = true
			}

			if finished {
				id := p.currentToolID
				if id == "" {
					id = heuristicToolID()
				}
				detected = append(detected, ToolCall{
					ID: id, Name: p.currentFunctionName, Arguments: cloneArguments(p.currentParameters),
				})
				p.state = heuristicStateText
			}
			break
		}
		break
	}
	return strings.Join(parts, ""), detected
}

// Flush emits any tool call still being parsed at end-of-stream.
func (p *HeuristicToolParser) Flush() []ToolCall {
	p.buffer = stripControlTokens(p.buffer)
	detected := make([]ToolCall, 0)
	if p.state != heuristicStateParsingParameters {
		return detected
	}
	for _, match := range partialParamRE.FindAllStringSubmatch(p.buffer, -1) {
		key := strings.TrimSpace(match[1])
		val := strings.TrimSpace(match[2])
		p.currentParameters[key] = val
	}
	id := p.currentToolID
	if id == "" {
		id = heuristicToolID()
	}
	name := p.currentFunctionName
	if name == "" {
		name = "unknown"
	}
	detected = append(detected, ToolCall{
		ID: id, Name: name, Arguments: cloneArguments(p.currentParameters),
	})
	p.state = heuristicStateText
	p.buffer = ""
	return detected
}

func stripControlTokens(text string) string {
	return controlTokenRE.ReplaceAllString(text, "")
}

// splitIncompleteControlTokenTail returns the safe text prefix preceding an
// unfinished <|...|> control token, keeping the token in the buffer.
func (p *HeuristicToolParser) splitIncompleteControlTokenTail() string {
	start := strings.LastIndex(p.buffer, "<|")
	if start == -1 {
		return ""
	}
	if strings.Index(p.buffer[start:], "|>") != -1 {
		return ""
	}
	prefix := p.buffer[:start]
	p.buffer = p.buffer[start:]
	return prefix
}

// extractWebToolJSONCalls removes JSON-style WebFetch/WebSearch calls from the
// buffer and records them as tool calls.
func (p *HeuristicToolParser) extractWebToolJSONCalls(text string, detected *[]ToolCall) string {
	remaining := text
	for _, match := range webToolRE.FindAllStringSubmatch(text, -1) {
		name, jsonStr := match[2], match[3]
		var input map[string]any
		if err := jsonUnmarshalObject(jsonStr, &input); err != nil || input == nil {
			continue
		}
		if name == "WebFetch" {
			if _, ok := input["url"]; !ok {
				continue
			}
		}
		if name == "WebSearch" {
			if _, ok := input["query"]; !ok {
				continue
			}
		}
		args := make(map[string]any, len(input))
		for key, value := range input {
			args[key] = jsString(value)
		}
		*detected = append(*detected, ToolCall{
			ID: heuristicToolID(), Name: name, Arguments: args,
		})
		remaining = strings.Replace(remaining, match[0], "", 1)
	}
	return strings.TrimSpace(remaining)
}

func cloneArguments(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
