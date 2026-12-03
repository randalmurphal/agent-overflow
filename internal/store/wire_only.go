package store

import "agent-overflow/internal/itemmeta"

// IsWireOnlyUserItem reports whether item is a wire-only user_text echo
// (synthesized from a Codex userMessage or Claude replay-user-messages
// envelope after the user withdrew the live composer draft). Fork and
// edit-and-resend paths skip these rows because they have no local send
// anchor to slice at.
//
// Decode failure returns false so unreadable metadata falls through as a
// normal user_text row and lets downstream guards catch any real mismatch.
func IsWireOnlyUserItem(item Item) bool {
	return itemmeta.IsWireOnly(item.Meta)
}
