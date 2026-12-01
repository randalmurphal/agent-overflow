package provider

import "agent-overflow/internal/eventchan"

const (
	// ApprovalChannel publishes provider approval requests and resolutions.
	ApprovalChannel = eventchan.Typed[ApprovalEvent](eventchan.ProviderApproval)
	// UserInputChannel publishes provider user-input requests and resolutions.
	UserInputChannel = eventchan.Typed[UserInputEvent](eventchan.ProviderUserInput)
	// UsageChannel publishes session token usage, progress, and rate-limit snapshots.
	UsageChannel = eventchan.Typed[UsageEvent](eventchan.ProviderUsage)
)
