package transport

import (
	"net/http"
	"time"
)

// SessionAuthOutcome distinguishes the four outcomes of resolving a request's
// durable session credential.
type SessionAuthOutcome uint8

const (
	// SessionAuthAnonymous means no session credential was presented (or a
	// presented credential's binding class does not admit this peer).
	SessionAuthAnonymous SessionAuthOutcome = iota
	// SessionAuthAdmitted means a live session was verified and admitted.
	SessionAuthAdmitted
	// SessionAuthRefused means a presented credential was definitively refused.
	SessionAuthRefused
	// SessionAuthUnavailable means verification failed due to a transient
	// backend/store error; routes answer 503 rather than 404 so clients keep
	// healthy credentials.
	SessionAuthUnavailable
)

// SessionAuthResult is the typed outcome of SessionAuthority.Resolve.
type SessionAuthResult struct {
	SessionID    string
	Outcome      SessionAuthOutcome
	LocalChannel bool
	LoopbackOnly bool
}

// SessionAuthority is the complete session admission boundary. A nil authority
// serves launch-credential loopback clients only and cannot mint session tickets.
type SessionAuthority interface {
	Resolve(*http.Request) SessionAuthResult
	Check(sessionID string) SessionStatus
}

// PersonalDesktopAuthority is an optional extension of SessionAuthority
// queried once at WebSocket upgrade and on periodic session rechecks (never
// on every RPC) to determine whether a session belongs to the owner's own
// personal desktop or browser membership.
type PersonalDesktopAuthority interface {
	IsPersonalDesktop(sessionID string) bool
}

// SessionStatus is a current admission decision, never a connection's cached
// authorization. A zero Deadline denotes a process-bound local session.
// LocalChannel is true only for the host's own loopback-only local page
// channel, never for a paired device session (even when proxied over loopback).
// LoopbackOnly is true when the session's binding class restricts presentation
// to loopback peers, so ticketed upgrades enforce peer locality from the same
// Check read without a second lookup.
type SessionStatus struct {
	Scopes       []string
	Deadline     time.Time
	LocalChannel bool
	LoopbackOnly bool
	Refusal      string
}

func (s *Server) resolveSession(r *http.Request) SessionAuthResult {
	if s.cfg.Sessions == nil {
		if len(SessionCredentials(r)) == 0 {
			return SessionAuthResult{Outcome: SessionAuthAnonymous}
		}
		return SessionAuthResult{Outcome: SessionAuthRefused}
	}
	return s.cfg.Sessions.Resolve(r)
}

func (s *Server) checkSession(id string) SessionStatus {
	if id == "" || s.cfg.Sessions == nil {
		return SessionStatus{Refusal: "unknown_session"}
	}
	return s.cfg.Sessions.Check(id)
}
