package app

import (
	"errors"
	"log"
	"net/http"
	"time"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// SessionAuthority binds all session admission operations to the same owner.
func SessionAuthority(a *App) transport.SessionAuthority { return sessionAuthority{app: a} }

type sessionAuthority struct{ app *App }

func (s sessionAuthority) Resolve(r *http.Request) transport.SessionAuthResult {
	return SessionForRequest(s.app, r)
}

func (s sessionAuthority) Check(id string) transport.SessionStatus {
	state := s.app.identityState()
	if state == nil {
		return transport.SessionStatus{Refusal: "temporarily_unavailable"}
	}
	row, reason := state.sessions.Live(id)
	if reason.Refused() {
		return transport.SessionStatus{Refusal: reason.Code()}
	}
	result := transport.SessionStatus{
		Scopes:       row.Scopes,
		LocalChannel: row.ProcessBound(),
		LoopbackOnly: identity.BindingClass(row.BindingClass) == identity.BindingLoopbackOnly,
	}
	if !row.ProcessBound() {
		result.Deadline = time.UnixMilli(row.ExpiresAt)
	}
	return result
}

// IsPersonalDesktop implements transport.PersonalDesktopAuthority. Called once
// at WebSocket upgrade and on periodic session watch ticks (never per RPC).
// Only the local process-bound channel or an active non-removed own-device
// member whose device class is desktop or browser qualifies; shared/guest
// invitations (which also use the owner user ID) and phones return false.
func (s sessionAuthority) IsPersonalDesktop(id string) bool {
	if id == "" || s.app.store == nil {
		return false
	}
	state := s.app.identityState()
	if state == nil {
		return false
	}
	row, reason := state.sessions.Live(id)
	if reason.Refused() {
		return false
	}
	if row.ProcessBound() {
		return true
	}
	member, err := s.app.store.OwnDeviceForSession(id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("notifications: resolve own-device membership for session %s: %v", id, err)
		}
		return false
	}
	if member.Removed {
		return false
	}
	return member.DeviceClass == string(identity.DeviceDesktop) || member.DeviceClass == string(identity.DeviceBrowser)
}
