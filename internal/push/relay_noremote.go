//go:build noremote

package push

import (
	"context"

	"agent-overflow/internal/buildvariant"
)

// ResolveRelayURL answers empty in builds without remote access.
func ResolveRelayURL() string { return "" }

// IsCustomRelayURL answers false in builds without remote access.
func IsCustomRelayURL(string) bool { return false }

// RelaySender is unavailable in builds without remote access.
type RelaySender struct{}

func NewRelaySender(string) (*RelaySender, error) {
	return nil, buildvariant.ErrRemoteAccessUnavailable
}

func (s *RelaySender) Host() string { return "" }

func (s *RelaySender) Send(context.Context, Message) error {
	return buildvariant.ErrRemoteAccessUnavailable
}

func (s *RelaySender) RelinquishGrant(context.Context, string, string) error {
	return buildvariant.ErrRemoteAccessUnavailable
}

var (
	_ Sender       = (*RelaySender)(nil)
	_ Relinquisher = (*RelaySender)(nil)
)
