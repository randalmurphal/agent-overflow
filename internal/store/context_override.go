package store

import (
	"fmt"

	"agent-overflow/internal/provider/contextpolicy"
)

// UpdateContextOverride clears the old tier overrides in the same write.
// The numeric window remains the selection for older clients.
func (s *Store) UpdateContextOverride(t Thread, pref contextpolicy.Preference, window int) (Thread, bool, error) {
	if err := pref.Validate(t.Provider); err != nil {
		return Thread{}, false, err
	}
	if !validContextWindow(window) {
		return Thread{}, false, ErrInvalidContextWindow
	}
	return s.applyThreadRowWrite(rowWrite{
		ID: t.ID, Action: fmt.Sprintf("update context override for %s", t.ID),
		Set:        "context_override = ?, context_window = ?, auto_compact_standard_percent = 0, auto_compact_extended_percent = 0",
		SetArgs:    []any{pref, window},
		Change:     "(context_override IS NOT ? OR context_window IS NOT ? OR auto_compact_standard_percent <> 0 OR auto_compact_extended_percent <> 0)",
		ChangeArgs: []any{pref, window},
	})
}
