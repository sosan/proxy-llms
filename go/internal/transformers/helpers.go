// Package transformers ports the TypeScript response/request and SSE
// transformers to Go. All functions work on types.Payload, the generic
// request/response body shared with the controllers.
package transformers

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"proxy-llms-go/internal/types"
)

// asMap converts a decoded JSON value to a generic map.
func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

// asSlice converts a decoded JSON value to a generic slice.
func asSlice(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

// asFloat accepts the numeric representations produced by encoding/json as
// well as plain Go integers used by hand-written payloads in tests.
func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	}
	return 0, false
}

// cloneMap makes a shallow copy of a generic map.
func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// clonePayload deep-clones the message containers of a payload while keeping
// opaque passthrough values untouched.
func clonePayload(p types.Payload) types.Payload {
	out := p.Clone()
	if msgs := asSlice(p["messages"]); msgs != nil {
		copyMsgs := make([]any, len(msgs))
		for i, m := range msgs {
			if mm := asMap(m); mm != nil {
				copyMsgs[i] = cloneMap(mm)
			} else {
				copyMsgs[i] = m
			}
		}
		out["messages"] = copyMsgs
	}
	return out
}

// randomID returns n random bytes encoded as 2n lowercase hex characters.
// It mirrors the `randomUUID().slice(0, 8)` used by the TypeScript code.
func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand only fails on catastrophic OS errors; fall back to a
		// deterministic value so that the proxy never panics while formatting.
		return strings.Repeat("0", 2*n)
	}
	return hex.EncodeToString(b)
}

// jsonCompact is JSON.stringify for generic values.
func jsonCompact(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// parseJSONObject unmarshals a JSON string into a map, returning false when
// the value is not a JSON object.
func parseJSONObject(raw string) (map[string]any, bool) {
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

// createdAt converts a UNIX timestamp (seconds) to an ISO-8601 string with
// millisecond precision, like JavaScript's Date.toISOString().
func createdAt(v any) (string, bool) {
	n, ok := asFloat(v)
	if !ok {
		return "", false
	}
	return time.Unix(int64(n), 0).UTC().Format("2006-01-02T15:04:05.000Z"), true
}

// messageID returns a fresh "msg_" prefixed identifier.
func messageID() string { return "msg_" + randomID(4) }

// toolID returns a fresh "tool_" prefixed identifier.
func toolID() string { return "tool_" + randomID(4) }

// callID returns a fresh "call_" prefixed identifier (used by SSE tool calls).
func callID() string { return "call_" + randomID(4) }

// heuristicToolID returns the id shape used by the TypeScript heuristic parser.
func heuristicToolID() string { return "toolu_heuristic_" + randomID(4) }

// stopSequences normalizes OpenAI's `stop` (string or string array) into the
// Anthropic `stop_sequences` shape. The original `stop` key is left intact on
// the payload so that passthrough consumers still see it.
func stopSequences(v any) []string {
	switch s := v.(type) {
	case string:
		if s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str := asString(item); str != "" {
				out = append(out, str)
			}
		}
		return out
	case []string:
		return append([]string(nil), s...)
	}
	return nil
}

// openAIArguments parses the JSON string carried by an OpenAI tool call.
// Invalid JSON is preserved under a "raw" key, exactly as in the TS transformer.
func openAIArguments(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if s, ok := v.(string); ok {
		if parsed, ok := parseJSONObject(s); ok {
			return parsed
		}
		return map[string]any{"raw": s}
	}
	return map[string]any{}
}

// asFloatString formats a numeric argument as JavaScript would (no exponent
// for the small numbers typical of requests).
func asFloatString(f float64) string { return fmt.Sprintf("%v", f) }
