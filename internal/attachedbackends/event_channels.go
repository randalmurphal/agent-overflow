package attachedbackends

import "agent-overflow/internal/eventchan"

// AttachOutcome is the frame the backend:attach channel carries: how one
// pairing ended, minutes after the RPC that started it returned.
type AttachOutcome struct {
	ID string `json:"id"`
	// Attached is true when the owner of the far machine confirmed the
	// number. False means it ended some other way, and Error says how.
	Attached bool `json:"attached"`
	// Error is the reason, empty on success. Carried as text because
	// there is nothing for a client to branch on: every failure here ends
	// with the same remedy, which is to pair again.
	Error string `json:"error,omitempty"`
}

const (
	// AttachChannel publishes one AttachOutcome frame per completed pairing attempt.
	AttachChannel = eventchan.Typed[AttachOutcome](eventchan.BackendAttach)
	// SetChangedChannel publishes one SetChange frame per attached-computer mutation.
	SetChangedChannel = eventchan.Typed[SetChange](eventchan.BackendSetChanged)
)
