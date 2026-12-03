package transformers

import (
	"encoding/json"
	"strings"

	"proxy-llms-go/internal/types"
)

// StreamConverter is a stateful OpenAI-SSE → Anthropic-SSE converter. It ports
// createOpenAIStreamToClaudeTransformStream: the controller is responsible for
// splitting the byte stream into complete lines; ProcessLine consumes one raw
// SSE line at a time.
type StreamConverter struct {
	messageStarted    bool
	blockOpen         bool
	currentBlockIndex int
	finished          bool
	toolCallBlocks    []streamToolCallBlock
	pendingUsage      any
}

type streamToolCallBlock struct {
	callIndex  int
	id         string
	name       string
	blockIndex int
}

// NewStreamConverter creates a converter with fresh (empty) stream state.
func NewStreamConverter() *StreamConverter { return &StreamConverter{} }

// eventData structures are declared as structs (instead of maps) so that the
// emitted JSON key order matches the TypeScript implementation.
type streamMessageStartData struct {
	Type    string            `json:"type"`
	Message streamMessageData `json:"message"`
}

type streamMessageData struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	Role         string `json:"role"`
	Model        string `json:"model"`
	Content      []any  `json:"content"`
	StopReason   any    `json:"stop_reason"`
	StopSequence any    `json:"stop_sequence"`
}

type streamBlockStartData struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock any    `json:"content_block"`
}

type streamTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type streamToolUseBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

type streamBlockDeltaData struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta any    `json:"delta"`
}

type streamTextDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type streamJSONDelta struct {
	Type        string `json:"type"`
	PartialJSON string `json:"partial_json"`
}

type streamBlockStopData struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

type streamDeltaData struct {
	Type  string `json:"type"`
	Delta any    `json:"delta"`
	Usage any    `json:"usage"`
}

type streamStopReasonDelta struct {
	StopReason string `json:"stop_reason,omitempty"`
}

type streamMessageStopData struct {
	Type string `json:"type"`
}

type streamPingData struct {
	Type string `json:"type"`
}

type streamErrorData struct {
	Type  string            `json:"type"`
	Error streamErrorDetail `json:"error"`
}

type streamErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// sse renders one complete SSE event, including the terminating blank line.
func sse(event string, data any) string {
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte("{}")
	}
	return "event: " + event + "\ndata: " + string(b) + "\n\n"
}

// ProcessLine consumes one raw SSE line (with or without the "data: " prefix)
// and returns zero or more complete Anthropic SSE events.
func (s *StreamConverter) ProcessLine(line string) []string {
	if s == nil || s.finished {
		return nil
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil
	}
	// SSE heartbeat comments and "event: ping" lines.
	if strings.HasPrefix(trimmed, ":") || strings.HasPrefix(trimmed, "event:") {
		if strings.Contains(strings.ToLower(trimmed), "ping") {
			return []string{sse("ping", streamPingData{Type: "ping"})}
		}
		return nil
	}

	data := trimmed
	if strings.HasPrefix(trimmed, "data:") {
		data = strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	}
	if data == "" {
		return nil
	}
	if data == "[DONE]" {
		return s.done()
	}

	var event map[string]any
	if err := json.Unmarshal([]byte(data), &event); err != nil || len(event) == 0 {
		// The TS transformer uses an empty object as the [DONE] marker.
		return s.done()
	}

	out := make([]string, 0, 4)
	if errValue, hasError := event["error"]; hasError && errValue != nil {
		message := ""
		if m := asMap(errValue); m != nil {
			message = asString(m["message"])
		} else if str, ok := errValue.(string); ok {
			message = str
		}
		if message == "" {
			message = "upstream streaming error"
		}
		out = append(out, sse("error", streamErrorData{
			Type: "error", Error: streamErrorDetail{Type: "error", Message: message},
		}))
		s.finished = true
		return out
	}

	if !s.messageStarted && (event["id"] != nil || event["model"] != nil || hasKey(event, "choices")) {
		id := asString(event["id"])
		if id == "" {
			id = messageID()
		}
		model := asString(event["model"])
		if model == "" {
			model = "unknown"
		}
		s.startMessage(&out, id, model)
	}
	if usage := asMap(event["usage"]); usage != nil {
		s.pendingUsage = usage
	}

	choices := asSlice(event["choices"])
	if len(choices) == 0 {
		// A usage-only chunk still produces a message_delta with real usage.
		if s.pendingUsage != nil {
			out = append(out, sse("message_delta", streamDeltaData{
				Type: "message_delta", Delta: streamStopReasonDelta{}, Usage: s.pendingUsage,
			}))
			s.pendingUsage = nil
		}
		return out
	}

	for _, rawChoice := range choices {
		choice := asMap(rawChoice)
		if choice == nil {
			continue
		}
		delta := asMap(choice["delta"])

		if delta != nil {
			if content := asString(delta["content"]); content != "" {
				if !s.blockOpen {
					out = append(out, sse("content_block_start", streamBlockStartData{
						Type: "content_block_start", Index: s.currentBlockIndex,
						ContentBlock: streamTextBlock{Type: "text", Text: ""},
					}))
					s.blockOpen = true
				}
				out = append(out, sse("content_block_delta", streamBlockDeltaData{
					Type: "content_block_delta", Index: s.currentBlockIndex,
					Delta: streamTextDelta{Type: "text_delta", Text: content},
				}))
			}

			for _, rawCall := range asSlice(delta["tool_calls"]) {
				call := asMap(rawCall)
				if call == nil {
					continue
				}
				if s.blockOpen {
					s.closeTextBlock(&out)
					s.currentBlockIndex++
				}
				callIndex := 0
				if n, ok := asFloat(call["index"]); ok {
					callIndex = int(n)
				}
				block := s.findToolBlock(callIndex)
				if block == nil {
					id := asString(call["id"])
					if id == "" {
						id = callID()
					}
					name := ""
					if fn := asMap(call["function"]); fn != nil {
						name = asString(fn["name"])
					}
					blockIndex := s.currentBlockIndex
					s.currentBlockIndex++
					s.toolCallBlocks = append(s.toolCallBlocks, streamToolCallBlock{
						callIndex: callIndex, id: id, name: name, blockIndex: blockIndex,
					})
					out = append(out, sse("content_block_start", streamBlockStartData{
						Type: "content_block_start", Index: blockIndex,
						ContentBlock: streamToolUseBlock{
							Type: "tool_use", ID: id, Name: name, Input: map[string]any{},
						},
					}))
					block = &s.toolCallBlocks[len(s.toolCallBlocks)-1]
				}
				if fn := asMap(call["function"]); fn != nil {
					if args := asString(fn["arguments"]); args != "" {
						out = append(out, sse("content_block_delta", streamBlockDeltaData{
							Type: "content_block_delta", Index: block.blockIndex,
							Delta: streamJSONDelta{Type: "input_json_delta", PartialJSON: args},
						}))
					}
				}
			}
		}

		if finish := asString(choice["finish_reason"]); finish != "" {
			if s.blockOpen {
				s.closeTextBlock(&out)
			}
			s.closeToolBlocks(&out)
			usage := s.pendingUsage
			if usage == nil {
				usage = map[string]any{}
			}
			s.pendingUsage = nil
			out = append(out, sse("message_delta", streamDeltaData{
				Type:  "message_delta",
				Delta: streamStopReasonDelta{StopReason: mapStreamFinishReason(finish)},
				Usage: usage,
			}))
			out = append(out, sse("message_stop", streamMessageStopData{Type: "message_stop"}))
			s.finished = true
			return out
		}
	}
	return out
}

// Finish emits the events still pending when the upstream stream closes
// without a finish_reason/[DONE] marker (the TS TransformStream flush hook).
func (s *StreamConverter) Finish() []string {
	if s == nil || s.finished {
		return nil
	}
	out := make([]string, 0, 4)
	if s.blockOpen {
		s.closeTextBlock(&out)
	}
	s.closeToolBlocks(&out)
	if !s.messageStarted {
		s.startMessage(&out, messageID(), "unknown")
	}
	usage := s.pendingUsage
	if usage == nil {
		usage = map[string]any{}
	}
	s.pendingUsage = nil
	out = append(out, sse("message_delta", streamDeltaData{
		Type:  "message_delta",
		Delta: streamStopReasonDelta{StopReason: "tool_use"},
		Usage: usage,
	}))
	out = append(out, sse("message_stop", streamMessageStopData{Type: "message_stop"}))
	s.finished = true
	return out
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

func (s *StreamConverter) startMessage(out *[]string, id, model string) {
	s.messageStarted = true
	*out = append(*out, sse("message_start", streamMessageStartData{
		Type: "message_start",
		Message: streamMessageData{
			ID: id, Type: "message", Role: "assistant", Model: model,
			Content: []any{}, StopReason: nil, StopSequence: nil,
		},
	}))
}

func (s *StreamConverter) closeTextBlock(out *[]string) {
	*out = append(*out, sse("content_block_stop", streamBlockStopData{
		Type: "content_block_stop", Index: s.currentBlockIndex,
	}))
	s.blockOpen = false
}

func (s *StreamConverter) closeToolBlocks(out *[]string) {
	for _, block := range s.toolCallBlocks {
		*out = append(*out, sse("content_block_stop", streamBlockStopData{
			Type: "content_block_stop", Index: block.blockIndex,
		}))
	}
	s.toolCallBlocks = nil
}

func (s *StreamConverter) findToolBlock(callIndex int) *streamToolCallBlock {
	for i := range s.toolCallBlocks {
		if s.toolCallBlocks[i].callIndex == callIndex {
			return &s.toolCallBlocks[i]
		}
	}
	return nil
}

// done handles the [DONE] sentinel.
func (s *StreamConverter) done() []string {
	if s.finished {
		return nil
	}
	out := make([]string, 0, 4)
	if !s.messageStarted {
		s.startMessage(&out, messageID(), "unknown")
	}
	if s.blockOpen {
		s.closeTextBlock(&out)
	}
	// The TS flush path closes tool blocks; closing them here too avoids
	// leaving the client with unterminated tool_use blocks.
	s.closeToolBlocks(&out)
	s.pendingUsage = nil
	out = append(out, sse("message_delta", streamDeltaData{
		Type:  "message_delta",
		Delta: streamStopReasonDelta{StopReason: "end_turn"},
		Usage: map[string]any{},
	}))
	out = append(out, sse("message_stop", streamMessageStopData{Type: "message_stop"}))
	s.finished = true
	return out
}

// mapStreamFinishReason follows the TS streaming mapping exactly.
func mapStreamFinishReason(reason string) string {
	switch reason {
	case "tool_calls":
		return "tool_use"
	case "stop":
		return "end_turn"
	default:
		return reason
	}
}

// StreamChunkToClaude converts a standalone OpenAI streaming chunk into a
// Claude message-shaped object (the TS transformOpenAIStreamChunkToClaude).
func StreamChunkToClaude(payload types.Payload) types.Payload {
	return openAIStreamChunkToClaude(payload)
}
