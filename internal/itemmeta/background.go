package itemmeta

import (
	"encoding/json"
	"strings"
)

// wireOnlyKey marks a synthesized user_text row echoed from the provider wire
// without a matching local user send.
const wireOnlyKey = "wire_only"

// WireOnlyFields decodes the wire-only marker from an item's meta JSON.
type WireOnlyFields struct {
	WireOnly bool `json:"wire_only"`
}

// IsWireOnly reports whether raw carries wire_only: true. Empty, non-object,
// or malformed metadata returns false.
func IsWireOnly(raw string) bool {
	if !strings.Contains(raw, wireOnlyKey) {
		return false
	}
	var fields WireOnlyFields
	return json.Unmarshal([]byte(raw), &fields) == nil && fields.WireOnly
}

// BackgroundFields decodes the shared background-task and watch-task fields
// stored in items.meta without allocating large sibling keys such as tool
// inputs or highlight spans.
type BackgroundFields struct {
	WatchTask            bool   `json:"watch_task"`
	ToolUseID            string `json:"tool_use_id"`
	OutputFile           string `json:"output_file"`
	LiveBackgroundActive *bool  `json:"live_background_active"`
}

// IsLiveBackgroundActive reports whether live_background_active is explicitly
// set to true.
func (f BackgroundFields) IsLiveBackgroundActive() bool {
	return f.LiveBackgroundActive != nil && *f.LiveBackgroundActive
}

// DecodeBackground parses the shared background metadata fields from raw.
// Empty or whitespace-only metadata returns the zero value and a nil error.
func DecodeBackground(raw string) (BackgroundFields, error) {
	if strings.TrimSpace(raw) == "" {
		return BackgroundFields{}, nil
	}
	var fields BackgroundFields
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return BackgroundFields{}, err
	}
	return fields, nil
}
