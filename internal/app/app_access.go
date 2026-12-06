package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/network"
	"agent-overflow/internal/pairbootstrap"
	"agent-overflow/internal/slicesx"
	"agent-overflow/internal/store"
)

// The device-access surface (docs/specs/remote-access.md §4-§6): what the
// settings pane reads to show which devices hold credentials on this
// backend, and the calls that add one or take one away.
//
// Everything here is adaptation over internal/identity, on the same terms
// as app_identity.go: no policy decision lives in this file, because a
// decision made here is one the session core could not enforce for a
// caller that reached it another way. What this surface DOES own is the
// wire shape (app_access_types.go) and the two refusals that are facts
// about this process rather than about a row: the local page channel is
// not a device a person may revoke, and a device class this backend does
// not pair is not one a mint may name.
//
// All nine carry `//ao:scope access:admin` — one annotation, so the
// surface moves together or not at all. Minting additionally carries
// //ao:stepup: issuing a credential that enrolls ANOTHER device is the
// one call here that no standing grant may make, because a session that
// could mint could enroll its way around its own revocation. Everything
// else (revoke, restore, the audit read) is answerable to a device the
// owner already granted `access:admin`, which is what makes revoking a
// lost phone from the other phone possible at all.

// accessAuditLimit is how much credential history one overview carries.
// Fifty rows is a screenful of scrollback and covers the exchange a
// person is usually looking at (a mint, a redemption, a confirmation, the
// refusals around them) without putting the whole table on the wire; the
// full log is bounded separately at maxAuthAuditRows.
const accessAuditLimit = 50

// pairingFragmentPrefix is what the redeeming page looks for in the URL
// fragment. Named rather than spelled twice: the frontend reads the same
// prefix, and a mismatch is a link that silently does nothing.
const pairingFragmentPrefix = "#pair="

// GetAccessOverview returns the device, pairing, and audit lists in one
// read.
//
//ao:scope access:admin
//ao:route home
func (a *App) GetAccessOverview() (AccessOverview, error) {
	state, err := a.accessState()
	if err != nil {
		return AccessOverview{}, err
	}
	devices, err := a.store.ListDevicesForUser(state.owner.ID)
	if err != nil {
		return AccessOverview{}, fmt.Errorf("access: list devices: %w", err)
	}
	now := state.sessions.Now()

	out := AccessOverview{Devices: make([]AccessDevice, 0, len(devices))}
	for _, device := range devices {
		view := AccessDevice{
			ID:           device.ID,
			Label:        device.Label,
			Class:        device.Class,
			Platform:     device.Platform,
			Channel:      device.Channel,
			CreatedAtMs:  device.CreatedAt,
			LastSeenAtMs: device.LastSeenAt,
			RevokedAtMs:  device.RevokedAt,
		}
		sessions, err := a.store.ListSessionsForDevice(device.ID)
		if err != nil {
			return AccessOverview{}, fmt.Errorf("access: list sessions for %s: %w", device.ID, err)
		}
		for _, session := range sessions {
			if !presentableSession(session, now) {
				continue
			}
			view.Sessions = append(view.Sessions, AccessSession{
				ID:                   session.ID,
				Binding:              session.BindingClass,
				AwaitingConfirmation: session.AwaitingConfirmation(),
				CreatedAtMs:          session.CreatedAt,
				ActivatedAtMs:        session.ActivatedAt,
				LastUsedAtMs:         session.LastSeenAt,
				ExpiresAtMs:          session.ExpiresAt,
				Connections:          a.sessionConnCount(session.ID),
				Scopes:               slicesx.OrEmpty(session.Scopes),
				SurvivedRevocation:   survivedRevocation(session, now),
			})
		}
		out.Devices = append(out.Devices, view)
	}

	pending, err := a.pendingPairings(state, now)
	if err != nil {
		return AccessOverview{}, err
	}
	out.PendingPairings = pending

	audit, err := a.store.ListRecentAuthAudit(accessAuditLimit)
	if err != nil {
		return AccessOverview{}, fmt.Errorf("access: read the credential log: %w", err)
	}
	for _, entry := range audit {
		out.Audit = append(out.Audit, AccessAuditEntry{
			AtMs:      entry.At,
			Event:     entry.Event,
			Outcome:   entry.Outcome,
			DeviceID:  entry.DeviceID,
			SessionID: entry.SessionID,
			Detail:    entry.Detail,
			Peer:      entry.Peer,
		})
	}
	return out, nil
}

// MintDevicePairing issues a pairing link for a new device of the named
// class and access level, and returns the URL that device should open.
//
// The CLASS is decided here and the redeeming device never names its own
// (identity.PairingRequest says why). `backend-peer` is refused: enrolling
// another backend is §8's federation flow, with its own trust decisions,
// and admitting one through the device-pairing surface would grant it the
// posture of an owner's own device.
//
// The ACCESS level is `full` or `view-only` (identity.PairingAccess), and
// an EMPTY string is full — the parameter was appended to a call that
// already existed, so naming none asks for what the surface always did.
// An unrecognized level is refused rather than widened.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) MintDevicePairing(deviceClass, access string) (PairingInvite, error) {
	return a.mintDevicePairingPurpose(deviceClass, access, "", identity.PairingPurposeStandard, false)
}

// MintDevicePairingOnNetwork creates an invitation for the chosen enabled
// network without changing sharing settings. The original RPC keeps its
// automatic choice for older frontends and command-line clients.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) MintDevicePairingOnNetwork(deviceClass, access, networkChoice string) (PairingInvite, error) {
	if err := checkPairingNetwork(networkChoice); err != nil {
		return PairingInvite{}, err
	}
	return a.mintDevicePairingPurpose(deviceClass, access, networkChoice, identity.PairingPurposeStandard, false)
}

// mintDevicePairingPurpose mints one invitation for the page networkChoice
// resolves to now. bootstrap marks one a computer pairing window mints,
// whose comparison number is that window's.
func (a *App) mintDevicePairingPurpose(deviceClass, access, networkChoice string, purpose identity.PairingPurpose, bootstrap bool) (PairingInvite, error) {
	return a.mintDevicePairingOn(deviceClass, access, purpose, bootstrap, func() (string, string, string, error) {
		return a.pairingPageURL(networkChoice)
	})
}

// mintDevicePairingOn mints one invitation for the page that page answers
// (its URL, endpoint and certificate pin), read once the request is valid.
func (a *App) mintDevicePairingOn(deviceClass, access string, purpose identity.PairingPurpose, bootstrap bool, page func() (pageURL, endpoint, fingerprint string, err error)) (PairingInvite, error) {
	state, err := a.accessState()
	if err != nil {
		return PairingInvite{}, err
	}
	class := identity.DeviceClass(deviceClass)
	if !class.Valid() {
		return PairingInvite{}, fmt.Errorf("access: %q is not a declared device class", deviceClass)
	}
	if class == identity.DeviceBackendPeer {
		return PairingInvite{}, fmt.Errorf(
			"access: a peer backend is enrolled through the federation flow, not device pairing")
	}
	grants, err := identity.PairingAccess(access).Grants()
	if err != nil {
		return PairingInvite{}, err
	}

	pageURL, endpoint, fingerprint, err := page()
	if err != nil {
		return PairingInvite{}, err
	}
	backendID, _ := a.backendIdentity()
	if backendID == "" {
		// Every credential this link leads to is MAC'd over the backend
		// id, and a payload naming none would leave the device unable to
		// say which backend offered to pair. Refuse rather than mint a
		// link that resolves to an anonymous backend.
		return PairingInvite{}, errAccessStarting()
	}

	link, err := state.sessions.MintPairingLink(identity.PairingRequest{
		Purpose:     purpose,
		UserID:      state.owner.ID,
		DeviceClass: class,
		// Device-bound on every class this surface mints. The link's whole
		// point is a device that holds its own key; `loopback-only` is the
		// local channel's posture and is never handed to a paired device.
		BindingClass: identity.BindingDeviceBound,
		// What the caller chose: the full declared set, matching what the
		// local channel grants (identity.EnsureLocalChannelSession), or the
		// observe tier alone (§5, "narrowing is offered per-device — useful
		// for a browser on a shared machine — and never imposed by device
		// size"). The narrowing is real now that the per-RPC gate enforces
		// what each scope permits.
		Scopes: grants,
		// Only the main listener's self-signed path carries a pin.
		// Tailnet and canonical HTTPS certificates use WebPKI instead.
		CertFingerprint: fingerprint,
		Bootstrap:       bootstrap,
	})
	if err != nil {
		return PairingInvite{}, err
	}

	payload, err := identity.PairingPayload{
		Purpose:     purpose,
		Version:     identity.PairingPayloadVersion,
		BackendID:   backendID,
		BackendName: a.backendDisplayName(),
		Endpoint:    endpoint,
		Token:       link.Token,
		// Read back off the minted row rather than from the field above,
		// so the value the device is told to pin and the value the
		// redemption is recorded against cannot be two different strings.
		CertFingerprint: link.Link.CertFingerprint,
	}.Encode()
	if err != nil {
		return PairingInvite{}, err
	}
	return PairingInvite{
		LinkID:      link.Link.ID,
		URL:         pageURL + pairingFragmentPrefix + payload,
		ExpiresAtMs: link.Link.ExpiresAt,
	}, nil
}

// DevicePairingStatus reads one link, for the surface polling while it
// waits.
//
//ao:scope access:admin
//ao:route home
func (a *App) DevicePairingStatus(linkID string) (PairingStatusView, error) {
	var link store.PairingLink
	var access store.PairingAccess
	var standing pairbootstrap.Standing
	var sessions *identity.Sessions
	var now int64
	err := a.readPairingStanding(func(st pairbootstrap.Standing, s *identity.Sessions) error {
		standing, sessions, now = st, s, s.Now()
		var err error
		if link, err = s.PairingLink(linkID); err != nil {
			return err
		}
		access, err = a.store.PairingAccessOf(linkID, now)
		return err
	})
	if err != nil {
		return PairingStatusView{}, err
	}
	view := PairingStatusView{
		LinkID:                       link.ID,
		State:                        pairingState(link, access, now, standing),
		DeviceLabel:                  a.pairedDeviceLabel(link),
		ExpiresAtMs:                  pairingDeadline(link),
		AllowsDeviceStepUpEnrollment: identity.PairingLinkAllowsDeviceStepUpEnrollment(link),
	}
	// Digits are compared only while a redemption waits for the owner; a
	// settled pairing shows none, so no surface reads digits the requester
	// never saw.
	if view.State == pairingStateRedeemed {
		number, err := ownerPairingNumber(link, standing, sessions)
		if err != nil {
			return PairingStatusView{}, err
		}
		view.VerificationNumber = number
	}
	return view, nil
}

// ConfirmDevicePairing activates the session a redemption created, after
// the owner has matched the verification number.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) ConfirmDevicePairing(ctx context.Context, linkID string) error {
	state, err := a.accessState()
	if err != nil {
		return err
	}
	// A computer pairing window's invitation is refused once its window is
	// gone, until its cancellation is durable: the identity pairing gate
	// (computerPairingGate) admits the confirmation. The store's
	// settled-state guard decides everything else.
	//
	// Grant a post-pairing passkey enrollment permit ONLY when confirmed by
	// a true local host owner (never from a remote session or a proxied
	// device-bound browser).
	_, err = state.sessions.ConfirmPairingAsOwner(linkID, a.callerIsLocalOwner(ctx))
	switch {
	case err == nil:
		NotifyOwnDevices(a)
	case errors.Is(err, identity.ErrPairingAlreadyConfirmed):
		err = errorsx.Public("pairing_already_allowed", "this device is already allowed", err)
	case errors.Is(err, identity.ErrPairingAccessEnded):
		err = errorsx.Public("pairing_access_ended", "this device was allowed, and its access has since ended or expired; pair it again", err)
	case errors.Is(err, identity.ErrPairingDeviceRemoved):
		err = errorsx.Public("pairing_device_removed", "this device was allowed, and has since been removed in Devices; choose Restore or Forget on it there, then pair it again", err)
	case errors.Is(err, identity.ErrPairingRefused):
		err = errorsx.Public("pairing_closed", "this pairing is no longer open; start pairing again", err)
	case errors.Is(err, identity.ErrPairingNotCompleted):
		err = errorsx.Public("pairing_not_completed", "the device could not finish pairing; pair it again", err)
	}
	return err
}

// CancelDevicePairing refuses a link and revokes whatever a redemption
// already created — the number did not match, or the link was minted by
// mistake. Every owner cancellation goes through the computer pairing book
// (Book.CancelLink), whose one cancellation (cancelComputerPairingLink)
// answers it: a link a window minted retires that window, with its LAN
// responders, and any other is canceled directly.
//
//ao:scope access:admin
//ao:route home
func (a *App) CancelDevicePairing(linkID string) error {
	if _, err := a.accessState(); err != nil {
		return err
	}
	windowID, err := a.computerPairingBook().CancelLink(linkID)
	if windowID != "" {
		a.endComputerPairingAdvertisement(windowID)
	}
	switch {
	case errors.Is(err, identity.ErrPairingRefused):
		err = errorsx.Public("pairing_settled", "this invitation was already used, canceled or expired, so there is nothing to cancel", err)
	case err != nil && !errors.Is(err, pairbootstrap.ErrStopped):
		err = errorsx.Public("pairing_cancel_failed", "this computer could not save the cancellation; try Cancel again", err)
	}
	return err
}

// RevokeAccessDevice ends a device and every session it holds, then drops
// its persisted UI state (§6: revoking a device drops its state).
//
// The local page channel is refused. That row is not a device somebody
// paired: it is this backend's own page channel, which the embedded
// webview, the WSL relay and the `--connect` stub all present. Revoking
// it would sign the host's own window out, and identity refuses to
// re-mint around a revoked channel device by design — so the refusal
// belongs in front of the call, where it can say what happened.
//
// It reports what it did rather than only that it succeeded. A revoke
// that swept nothing is a real and different answer from one that ended
// two sessions, and a surface that renders both the same way is how a
// device kept access unnoticed (spec §2). Re-revoking an already-revoked
// device is deliberately still allowed: it re-sweeps, and a session that
// outlived a first revocation is exactly the one worth reaching.
//
//ao:scope access:admin
//ao:route home
func (a *App) RevokeAccessDevice(deviceID string) (DeviceRevocationResult, error) {
	state, err := a.accessState()
	if err != nil {
		return DeviceRevocationResult{}, err
	}
	device, err := a.store.GetDevice(deviceID)
	if err != nil {
		return DeviceRevocationResult{}, fmt.Errorf("access: read device %s: %w", deviceID, err)
	}
	if device.Channel == identity.LocalChannel {
		return DeviceRevocationResult{}, fmt.Errorf(
			"access: %q is this app's own page channel, not a paired device; revoking it would sign this window out",
			device.Label)
	}
	revoked, err := state.sessions.RevokeDeviceAndRetireOwn(deviceID)
	if err != nil {
		return DeviceRevocationResult{}, err
	}
	if revoked.OwnRetired {
		NotifyOwnDevices(a)
	}
	a.ownerActivity.dropDevice(deviceID)
	// After the revocation, never before: the state belongs to a device
	// that still holds credentials until RevokeDevice returns, and
	// dropping it first would clear a working device's preferences if the
	// revocation then failed.
	if _, err := a.store.DeleteUIStateScope("device:" + deviceID); err != nil {
		// The device is revoked, which is the part that had to happen.
		// Reporting an error now would invite a retry that finds nothing
		// left to revoke, so say it in the log and answer success.
		log.Printf("access: drop ui state for revoked device %s: %v", deviceID, err)
	}
	return DeviceRevocationResult{
		DeviceMoved:       revoked.DeviceMoved,
		SessionsEnded:     revoked.SessionsEnded,
		ConnectionsClosed: revoked.ConnectionsClosed,
	}, nil
}

// RestoreAccessDevice re-admits a revoked device's key to pairing — the
// remedy RedeemPairing's revoked-key refusal names. No credential moves:
// the device still redeems a fresh link and passes the number check.
//
//ao:scope access:admin
//ao:route home
//ao:remote
func (a *App) RestoreAccessDevice(deviceID string) error {
	state, err := a.accessState()
	if err != nil {
		return err
	}
	if _, err := state.sessions.RestoreDevice(deviceID); err != nil {
		return err
	}
	return nil
}

// ForgetAccessDevice deletes a REVOKED device row entirely, along with
// everything the schema cascades from it — its sessions, and their
// refresh secrets. The credential log is deliberately not among them:
// its rows name the device by string and have no foreign key, so what
// this backend admitted and withdrew survives the row it happened to.
//
// It refuses an un-revoked device, and says so. Revoking is what ENDS
// access — it is the call that closes live sockets and drops the
// device's persisted UI state — and deleting the row first would take
// away the only handle the person has on a device that still holds
// credentials. Revoke, then forget.
//
// The local page channel is refused ahead of that, on the same grounds
// as RevokeAccessDevice: it is never revoked, so the ordering refusal
// would tell the owner to do something this surface will not let them
// do.
//
// Forgetting frees the device's key thumbprint, so the same key may
// enroll again through a fresh pairing link. That is intended and is the
// whole difference from RestoreAccessDevice, which says "that is still
// my device": either way the owner mints the link and confirms the
// verification number, so nothing re-enrolls unwatched.
//
// Carries no //ao:stepup, matching every call on this surface but the
// mint: it issues no credential, and a device the owner already granted
// `access:admin` must be able to finish tidying up a phone it revoked.
//
//ao:scope access:admin
//ao:route home
func (a *App) ForgetAccessDevice(deviceID string) error {
	state, err := a.accessState()
	if err != nil {
		return err
	}
	device, err := a.store.GetDevice(deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		// Already gone. The overview a person clicked from is a snapshot,
		// so a second click — or one from another screen — must answer
		// what it asked for rather than a lookup failure.
		return nil
	}
	if err != nil {
		return fmt.Errorf("access: read device %s: %w", deviceID, err)
	}
	if device.Channel == identity.LocalChannel {
		return fmt.Errorf(
			"access: %q is this app's own page channel, not a paired device; it cannot be removed",
			device.Label)
	}
	if _, err := state.sessions.ForgetDevice(deviceID); err != nil {
		if errors.Is(err, identity.ErrDeviceNotRevoked) {
			return fmt.Errorf(
				"access: %q still has access; revoke it before removing it", device.Label)
		}
		return err
	}
	// The revocation already dropped this scope (§6), and a revoked
	// device can write nothing more. Repeated here because that delete
	// answers a failure with a log line rather than an error, and this is
	// the last moment anything knows the bucket's name.
	if _, err := a.store.DeleteUIStateScope("device:" + deviceID); err != nil {
		log.Printf("access: drop ui state for forgotten device %s: %v", deviceID, err)
	}
	return nil
}

// RevokeAccessSession ends one session, leaving its device paired.
//
// Refused for the local page channel on the same grounds as
// RevokeAccessDevice, resolved through the session's device row: the
// local channel provides the host's access and has no pairing recovery flow.
//
//ao:scope access:admin
//ao:route home
func (a *App) RevokeAccessSession(sessionID string) error {
	state, err := a.accessState()
	if err != nil {
		return err
	}
	session, err := a.store.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("access: read session %s: %w", sessionID, err)
	}
	device, err := a.store.GetDevice(session.DeviceID)
	if err != nil {
		return fmt.Errorf("access: read the session's device: %w", err)
	}
	if device.Channel == identity.LocalChannel {
		return fmt.Errorf(
			"access: that session belongs to this app's own page channel; revoking it would sign this window out")
	}
	_, err = state.sessions.RevokeSession(sessionID)
	return err
}

// errAccessStarting is what a person is told when device access is asked
// for before this computer has its store, session core, identity and
// listener: every one is in place before the backend reports itself ready,
// so the answer is to wait.
func errAccessStarting() error {
	return errorsx.Public("access_starting", "this computer is still starting; try again in a moment", nil)
}

// accessState resolves the session core and the owner account, with one
// error every method in this file reports the same way. Identity not
// being wired is a state, not a fault (app_identity.go), but it is one
// this surface cannot answer anything from.
func (a *App) accessState() (*identityState, error) {
	if a.store == nil {
		return nil, errAccessStarting()
	}
	state := a.identityState()
	if state == nil {
		return nil, errAccessStarting()
	}
	return state, nil
}

// hasEnrolledDevice is the predicate behind bootstrap.HasEnrolledDevice,
// which carries the argument for both exclusions. It stops at the first
// match rather than counting: the caller asks a yes/no question, and a
// host with one device deserves the same work as a host with twenty.
func (a *App) hasEnrolledDevice() (bool, error) {
	state, err := a.accessState()
	if err != nil {
		return false, err
	}
	devices, err := a.store.ListDevicesForUser(state.owner.ID)
	if err != nil {
		return false, fmt.Errorf("access: list devices: %w", err)
	}
	for _, device := range devices {
		if device.Channel == identity.LocalChannel || device.RevokedAt != 0 {
			continue
		}
		return true, nil
	}
	return false, nil
}

// sessionConnCount asks the transport how many sockets carry a session.
// Zero before the transport exists, which is the honest answer for an App
// that is not serving.
func (a *App) sessionConnCount(sessionID string) int {
	srv := a.transportServer.Load()
	if srv == nil {
		return 0
	}
	return srv.SessionConns().CountForSession(sessionID)
}

// presentableSession decides which of a device's sessions the overview
// carries: the ones a person can act on, plus the ones that should not
// exist. A live session is the first; a session awaiting confirmation is
// the second, because it is the one the owner is being asked about.
// Expired and ordinarily revoked rows are history, and the audit log
// already holds them.
//
// The third is survivedRevocation, which is not history at all: nothing
// should be able to produce it, and the one thing worse than that state
// is a surface that cannot show it.
func presentableSession(session store.Session, now int64) bool {
	if session.Live(now) {
		return true
	}
	if session.AwaitingConfirmation() && !session.Expired(now) {
		return true
	}
	return survivedRevocation(session, now)
}

// survivedRevocation reports the invariant break: the DEVICE row is
// revoked and this credential was not withdrawn with it. store.RevokeDevice
// moves both in one transaction, so this can only be true if something
// wrote around it.
//
// An expired row is excluded. It stopped admitting anything by itself,
// so it is untidy rather than reachable, and calling it an anomaly would
// train the owner to ignore the one that is.
func survivedRevocation(session store.Session, now int64) bool {
	return session.DeviceRevokedAt > 0 && session.RevokedAt == 0 && !session.Expired(now)
}

// pendingPairings lists the links the owner can still act on. The links are
// read once, with the book's standing, inside one book Read; numbers and
// labels are derived after it.
func (a *App) pendingPairings(state *identityState, now int64) ([]PendingPairing, error) {
	var links []store.PairingLink
	var standing pairbootstrap.Standing
	err := a.readPairingStanding(func(st pairbootstrap.Standing, _ *identity.Sessions) error {
		standing = st
		var err error
		links, err = a.store.ListPairingLinksForUser(state.owner.ID, accessAuditLimit)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("access: list pairing links: %w", err)
	}
	var out []PendingPairing
	for _, link := range links {
		// Only an unconfirmed link is pending, and access decides nothing
		// about one, so none is read.
		if s := pairingState(link, store.PairingNotConfirmed, now, standing); s != pairingStatePending && s != pairingStateRedeemed {
			continue
		}
		view := PendingPairing{
			LinkID:                       link.ID,
			CreatedAtMs:                  link.CreatedAt,
			ExpiresAtMs:                  pairingDeadline(link),
			Redeemed:                     link.Ready(),
			AllowsDeviceStepUpEnrollment: identity.PairingLinkAllowsDeviceStepUpEnrollment(link),
		}
		if link.Ready() {
			number, err := ownerPairingNumber(link, standing, state.sessions)
			if err != nil {
				return nil, fmt.Errorf("access: derive verification number for %s: %w", link.ID, err)
			}
			view.VerificationNumber = number
			view.DeviceLabel = a.pairedDeviceLabel(link)
		}
		out = append(out, view)
	}
	return out, nil
}

// pairedDeviceLabel names the device that redeemed a link, or "" when
// nothing has. A read failure is not an error: the label is presentation,
// and losing it must not fail a status poll the owner is waiting on.
func (a *App) pairedDeviceLabel(link store.PairingLink) string {
	if link.DeviceID == "" {
		return ""
	}
	device, err := a.store.GetDevice(link.DeviceID)
	if err != nil {
		log.Printf("access: read the redeeming device for %s: %v", link.ID, err)
		return ""
	}
	return device.Label
}

// pairingState names where a link stands for the owner.
//
// A computer pairing window's invitation the book refuses is canceled
// whatever its row says: its window is gone and its cancellation is still
// unfinished, so nothing can approve it. standing must be read together
// with link (readPairingStanding).
//
// The order is the contract. Settled first, because confirmed and
// canceled are terminal and outlive every window; a confirmed link is
// confirmed only while access (store.PairingAccessOf, read at now) says its
// device can use its access, and accessEnded after. Ready BEFORE expired,
// because a redeemed link deliberately outlives its own five-minute
// window: redemption mints the session with the confirmation window
// (identity.PairingConfirmWindow), and reporting "expired" while the owner
// still has minutes to match the number would take away the step the
// exchange is waiting on. A link spent but not yet naming its session is
// still pending: there is nothing to approve yet.
func pairingState(link store.PairingLink, access store.PairingAccess, now int64, standing pairbootstrap.Standing) string {
	switch {
	case link.ConfirmedAt != 0:
		return confirmedPairingState(access)
	case link.CanceledAt != 0 || standing.Refuses(link.ID):
		return pairingStateCanceled
	case link.Ready():
		if pairingDeadline(link) <= now {
			return pairingStateExpired
		}
		return pairingStateRedeemed
	case link.ExpiresAt <= now:
		return pairingStateExpired
	default:
		return pairingStatePending
	}
}

// confirmedPairingState names a confirmed link by its device's access.
func confirmedPairingState(access store.PairingAccess) string {
	switch access {
	case store.PairingUsable:
		return pairingStateConfirmed
	case store.PairingDeviceRemoved:
		return pairingStateDeviceRemoved
	case store.PairingNotConfirmed, store.PairingAccessEnded:
	}
	return pairingStateAccessEnded
}

// pairingDeadline is when a link stops being actionable, which is not
// always the row's own expiry: once a device has redeemed, the deadline
// is the owner's confirmation window. One field with one meaning beats an
// `expiresAt` that reads as long past while the exchange is still live.
func pairingDeadline(link store.PairingLink) int64 {
	if link.Redeemed() {
		return link.RedeemedAt + identity.PairingConfirmWindow.Milliseconds()
	}
	return link.ExpiresAt
}

// pairingPageURL assembles the page URL a pairing link points at, and the
// bare origin the payload names as its redemption endpoint.
//
// An explicit network choice never falls back. Legacy callers prefer the live
// tailnet, then the canonical domain with a loaded certificate,
// LAN, and loopback. network.PairingURL keeps the address and certificate
// trust root together; a tailnet certificate must never carry the main
// listener's self-signed pin.
//
// No `cid` parameter, deliberately: that is the local install's durable
// UI-state identity, and stamping it on a link for somebody else's phone
// would point that phone at this machine's bucket.
func (a *App) pairingPageURL(networkChoice string) (pageURL, endpoint, fingerprint string, err error) {
	srv := a.transportServer.Load()
	if srv == nil {
		return "", "", "", errAccessStarting()
	}
	if networkChoice == "" {
		pageURL, fingerprint = network.PairingURL(srv, a.persistedNetworkSettings(), a.netReach)
	} else {
		pageURL, fingerprint, err = network.PairingURLOnNetwork(srv, a.persistedNetworkSettings(), a.netReach, networkChoice)
		if err != nil {
			return "", "", "", err
		}
	}
	if pageURL == "" {
		return "", "", "", errAccessStarting()
	}
	parsed, err := url.Parse(pageURL)
	if err != nil {
		return "", "", "", fmt.Errorf("access: parse the page URL: %w", err)
	}
	return pageURL, parsed.Scheme + "://" + parsed.Host, fingerprint, nil
}

// pairingPageAt is pairingPageURL for a page already resolved, as the
// address publication holds it.
func (a *App) pairingPageAt(page network.PairingPage) (pageURL, endpoint, fingerprint string, err error) {
	if a.transportServer.Load() == nil {
		return "", "", "", errAccessStarting()
	}
	pageURL = page.URL()
	if pageURL == "" {
		return "", "", "", errorsx.Public("pairing_link_unavailable", "this computer could not create a pairing link; try again", nil)
	}
	return pageURL, page.Scheme + "://" + page.Authority, page.Fingerprint, nil
}

// backendDisplayName is display metadata shared by pairing, hello and push.
func (a *App) backendDisplayName() string {
	name, err := a.GetDeviceName()
	if err != nil {
		log.Printf("device name: %v", err)
	}
	return name
}
