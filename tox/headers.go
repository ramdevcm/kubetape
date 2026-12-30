package main

import "encoding/json"

// jsonMarshal is a thin wrapper so other files can marshal without importing
// encoding/json directly.
func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// headersJSON serializes a header map to a compact JSON string for storage.
func headersJSON(h map[string]string) string {
	if len(h) == 0 {
		return "{}"
	}
	b, err := json.Marshal(h)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// parseHeaders is the inverse: JSON string -> header map (nil on empty/invalid).
func parseHeaders(s string) map[string]string {
	if s == "" || s == "{}" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil
	}
	return m
}
