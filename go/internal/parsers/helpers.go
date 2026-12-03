package parsers

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

func jsonUnmarshalObject(raw string, out *map[string]any) error {
	return json.Unmarshal([]byte(raw), out)
}

// jsString mirrors JavaScript's String(value) for the scalar values commonly
// found in heuristic tool JSON payloads.
func jsString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// heuristicToolID mirrors `toolu_heuristic_${randomUUID().slice(0, 8)}`.
func heuristicToolID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "toolu_heuristic_00000000"
	}
	return "toolu_heuristic_" + hex.EncodeToString(b)
}
