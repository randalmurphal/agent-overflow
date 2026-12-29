package app

import (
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
	if row.ProcessBound() {
		result.PersonalDesktop = true
	} else {
		result.Deadline = time.UnixMilli(row.ExpiresAt)
		if s.app.store != nil {
			if dev, err := s.app.store.GetDevice(row.DeviceID); err == nil &&
				(dev.Class == string(identity.DeviceDesktop) || dev.Class == string(identity.DeviceBrowser)) {
				if user, err := s.app.store.GetUser(row.UserID); err == nil && user.Role == store.UserRoleOwner {
					result.PersonalDesktop = true
				}
			}
		}
	}
	return result
}
