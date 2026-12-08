package triage

import "encoding/json"

// jsonStringAt returns the string at path inside raw, or "" when raw is
// empty or invalid, a step along path is missing or not an object, or the
// leaf is not a string. An empty path reads raw itself as a string. Only the
// traversed object levels are decoded.
func jsonStringAt(raw json.RawMessage, path ...string) string {
	for _, key := range path {
		if len(raw) == 0 {
			return ""
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return ""
		}
		raw = obj[key]
	}
	if len(raw) == 0 {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}
