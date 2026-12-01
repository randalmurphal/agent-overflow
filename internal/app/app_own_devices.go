package app

import (
	"context"
	"database/sql"
	"errors"

	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/owndevices"
	"agent-overflow/internal/transport"
)

type OwnDeviceList = owndevices.List
type OwnDeviceMember = owndevices.Member

func OwnDeviceSnapshot(a *App) (OwnDeviceList, error) {
	out := OwnDeviceList{Members: []OwnDeviceMember{}}
	if a.backends == nil {
		return out, nil
	}
	key, e := a.backends.OwnIdentity()
	if errors.Is(e, deviceclient.ErrNoDeviceKey) {
		return out, nil
	}
	if e != nil {
		return out, e
	}
	out.SelfKeyThumbprint = key
	self, e := a.store.OwnDevice(key)
	if errors.Is(e, sql.ErrNoRows) {
		return out, nil
	}
	if e != nil {
		return out, e
	}
	out.Enabled = !self.Removed
	out.ConnectedBackendIDs, e = a.backends.ConnectedOwnDeviceIDs()
	if e != nil {
		return out, e
	}
	out.ExcludedBackendIDs, e = a.backends.ExcludedOwnDeviceIDs()
	if e != nil {
		return out, e
	}
	out.Members, e = a.store.OwnDevices()
	if e == nil {
		if current, err := a.ownSelf(); err == nil {
			for i, m := range out.Members {
				if m.KeyThumbprint == key && !m.Removed {
					current.Generation = m.Generation
					// The live listeners are the one source of this
					// computer's routes; the stored row carries none.
					current.Routes = ComputerRoutes(a)
					out.Members[i] = current
				}
			}
		}
	}
	return out, e
}

// ownSelf is this computer's own catalog row as it is PERSISTED: identity
// and display metadata, and deliberately no routes. Routes are observed
// from the live listeners (ComputerRoutes) and filled in by
// OwnDeviceSnapshot on every read, so a stored copy could only ever be a
// stale second source. Peers receive the filled snapshot and store what
// they were told, which is the trust they later pin introductions to.
func (a *App) ownSelf() (OwnDeviceMember, error) {
	if a.backends == nil {
		return OwnDeviceMember{}, errNoBackendProfiles
	}
	key, e := a.backends.OwnIdentity()
	if e != nil {
		return OwnDeviceMember{}, e
	}
	id, _ := a.backendIdentity()
	return OwnDeviceMember{DeviceClass: "desktop", KeyThumbprint: key, BackendID: id, Name: a.backendDisplayName(), Generation: 1}, nil
}
func (a *App) enableOwnDevices() error {
	if a.backends == nil {
		return errNoBackendProfiles
	}
	if _, e := a.backends.EnrollOwnIdentity(); e != nil {
		return e
	}
	self, e := a.ownSelf()
	if e != nil {
		return e
	}
	if old, e := a.store.OwnDevice(self.KeyThumbprint); e == nil {
		self.Generation = old.Generation
		if old.Removed {
			self.Generation++
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	_, e = MergeOwnDevices(a, []OwnDeviceMember{self})
	if e != nil {
		return e
	}
	return a.store.RegisterOwnDevice(self)
}
func MergeOwnDevices(a *App, members []OwnDeviceMember) (bool, error) {
	state, e := a.accessState()
	if e != nil {
		return false, e
	}
	changed, e := state.sessions.MergeOwnDevices(members)
	if changed {
		NotifyOwnDevices(a)
	}
	return changed, e
}

// MergeOwnDeviceSource is for an already authenticated direct carrier. The
// caller verifies source.SelfKeyThumbprint belongs to its pinned backend before
// refreshing that source's own metadata; forwarded metadata never replaces trust.
func MergeOwnDeviceSource(a *App, source OwnDeviceList) (bool, error) {
	if !source.Enabled {
		return false, nil
	}
	self, e := a.ownSelf()
	if e != nil {
		return false, e
	}
	members := append([]OwnDeviceMember(nil), source.Members...)
	found := false
	for _, m := range members {
		if m.KeyThumbprint == self.KeyThumbprint {
			found = true
		}
	}
	if !found {
		return false, errors.New("source did not admit this device")
	}
	if _, existing := a.store.OwnDevice(self.KeyThumbprint); errors.Is(existing, sql.ErrNoRows) {
		if e := a.ensureOwnDeviceHosting(); e != nil {
			return false, e
		}
	} else if existing != nil {
		return false, existing
	}
	changed, e := MergeOwnDevices(a, members)
	if e != nil {
		return false, e
	}
	for _, m := range members {
		if m.KeyThumbprint == source.SelfKeyThumbprint && !m.Removed {
			if e = a.store.RegisterOwnDevice(m); e != nil {
				return changed, e
			}
		}
	}
	if own, e := a.store.OwnDevice(self.KeyThumbprint); e == nil && !own.Removed {
		self.Generation = own.Generation
		e = a.store.RegisterOwnDevice(self)
		if e != nil {
			return changed, e
		}
	}
	return changed, nil
}
func NotifyOwnDevices(a *App) {
	a.emit(eventchan.OwnDevicesChangedSignal.Event())
	if a.backends != nil {
		a.backends.WakeOwnDevices()
	}
}
func (a *App) ownCaller(ctx context.Context) (OwnDeviceMember, error) {
	local, session, err := a.ownCallerSession(ctx)
	if err != nil {
		return OwnDeviceMember{}, err
	}
	if local {
		self, err := a.ownSelf()
		if err != nil {
			return OwnDeviceMember{}, err
		}
		return a.store.OwnDevice(self.KeyThumbprint)
	}
	return a.ownMemberSession(session)
}

// ownCallerSession is how a call is this computer's own (ownCaller,
// ownScreen): local for a call over no session (the host's own window,
// an in-process caller) or from a local-channel client, and otherwise the
// call's live session, whose own-device membership decides.
func (a *App) ownCallerSession(ctx context.Context) (local bool, session string, err error) {
	id := transport.SessionFromContext(ctx)
	if id == "" {
		return true, "", nil
	}
	state, err := a.accessState()
	if err != nil {
		return false, "", err
	}
	live, reason := state.sessions.Live(id)
	if reason.Refused() {
		return false, "", errors.New("session is no longer active")
	}
	device, err := a.store.GetDevice(live.DeviceID)
	if err != nil {
		return false, "", err
	}
	return device.Channel == identity.LocalChannel, id, nil
}

// ownMemberSession is the own device session id belongs to, refused once
// the device is no longer a member.
func (a *App) ownMemberSession(id string) (OwnDeviceMember, error) {
	m, err := a.store.OwnDeviceForSession(id)
	if err != nil {
		return OwnDeviceMember{}, err
	}
	if m.Removed {
		return OwnDeviceMember{}, errNotOwnMember
	}
	return m, nil
}

// errNotOwnMember refuses a session of a device removed from the own
// devices.
var errNotOwnMember = errors.New("device is no longer a member")

// ownScreen reports whether the call came from a screen of this
// computer's person: the host's own window, a local-channel client, or an
// own device that is a member. Unlike ownCaller it needs no own-device
// record for this computer, which a computer that never turned own
// devices on has none of.
func (a *App) ownScreen(ctx context.Context) (bool, error) {
	local, session, err := a.ownCallerSession(ctx)
	if err != nil || local {
		return local, err
	}
	switch _, err := a.ownMemberSession(session); {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, errNotOwnMember):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

//ao:scope session
//ao:route home
func (a *App) ListOwnDevices(ctx context.Context) (OwnDeviceList, error) {
	// The verdict rides every answer, including the empty ones: the host's
	// own window may enroll before this computer holds any membership at
	// all, and that is exactly when the modal needs to offer it.
	canEnroll := a.ownPairingAdmin(ctx) == nil
	caller, e := a.ownCaller(ctx)
	if errors.Is(e, sql.ErrNoRows) || errors.Is(e, deviceclient.ErrNoDeviceKey) || e == errNoBackendProfiles {
		return OwnDeviceList{Members: []OwnDeviceMember{}, CanEnroll: canEnroll}, nil
	}
	if e != nil {
		return OwnDeviceList{}, e
	}
	if caller.Removed {
		return OwnDeviceList{Members: []OwnDeviceMember{}, CanEnroll: canEnroll}, nil
	}
	out, e := OwnDeviceSnapshot(a)
	out.CanEnroll = canEnroll
	return out, e
}

//ao:scope session
//ao:route home
//ao:remote
func (a *App) RegisterOwnDevice(ctx context.Context, member OwnDeviceMember) (OwnDeviceList, error) {
	caller, e := a.ownCaller(ctx)
	if e != nil {
		return OwnDeviceList{}, e
	}
	if member.KeyThumbprint != caller.KeyThumbprint {
		return OwnDeviceList{}, errors.New("a device may register only its own identity")
	}
	state, e := a.accessState()
	if e != nil {
		return OwnDeviceList{}, e
	}
	changed, e := state.sessions.RegisterOwnDeviceAs(caller, member)
	if e != nil {
		return OwnDeviceList{}, e
	}
	if changed {
		NotifyOwnDevices(a)
	}
	return OwnDeviceSnapshot(a)
}

//ao:scope session
//ao:route home
//ao:remote
func (a *App) SyncOwnDevices(ctx context.Context, members []OwnDeviceMember) (OwnDeviceList, error) {
	caller, e := a.ownCaller(ctx)
	if e != nil {
		return OwnDeviceList{}, e
	}
	if caller.Removed {
		return OwnDeviceList{}, errors.New("device was removed")
	}
	if _, e = a.mergeOwnDevicesAs(caller, members); e != nil {
		return OwnDeviceList{}, e
	}
	return OwnDeviceSnapshot(a)
}

//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) MintOwnDevicePairingOnNetwork(ctx context.Context, deviceClass, networkChoice string) (PairingInvite, error) {
	if err := a.ownPairingAdmin(ctx); err != nil {
		return PairingInvite{}, err
	}
	if err := checkPairingNetwork(networkChoice); err != nil {
		return PairingInvite{}, err
	}
	if e := a.enableOwnDevices(); e != nil {
		return PairingInvite{}, e
	}
	return a.mintDevicePairingPurpose(deviceClass, "full", networkChoice, "own-device", false)
}

//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) OpenOwnComputerPairing(ctx context.Context, networkChoice string) (ComputerPairingWindow, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ComputerPairingWindow{}, err
	}
	if err := a.ownPairingAdmin(ctx); err != nil {
		return ComputerPairingWindow{}, err
	}
	// Own devices are enabled, which persists, only once the window's
	// arguments are valid and its caller admitted (openComputerPairing).
	return a.openComputerPairing(conn, networkChoice, "full", "own-device", a.enableOwnDevices)
}

//ao:scope session
//ao:route home
//ao:remote
func (a *App) MintOwnDeviceIntroduction(ctx context.Context, keyThumbprint string) (PairingInvite, error) {
	caller, e := a.ownCaller(ctx)
	if e != nil {
		return PairingInvite{}, e
	}
	return a.mintOwnIntroduction(caller, keyThumbprint)
}
func (a *App) mintOwnIntroduction(caller OwnDeviceMember, key string) (PairingInvite, error) {
	target, e := a.store.OwnDevice(key)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return PairingInvite{}, identity.OwnDevicesUnread(e)
	}
	if e != nil || target.Removed {
		return PairingInvite{}, errors.New("target is not an active own device")
	}
	state, e := a.accessState()
	if e != nil {
		return PairingInvite{}, e
	}
	routes := ComputerRoutes(a)
	if len(routes) == 0 {
		return PairingInvite{}, errors.New("enable LAN access or finish connecting this computer to Tailscale before connecting its other devices")
	}
	endpoint, pin := routes[0].Endpoint, routes[0].CertFingerprint
	page := endpoint
	grants, e := identity.PairingAccess("full").Grants()
	if e != nil {
		return PairingInvite{}, e
	}
	link, e := state.sessions.MintOwnIntroduction(identity.PairingRequest{Purpose: "own-introduction", ExpectedKey: key, MemberGeneration: target.Generation, SponsorKey: caller.KeyThumbprint, SponsorGeneration: caller.Generation, UserID: state.owner.ID, DeviceClass: ownMemberClass(target), BindingClass: identity.BindingDeviceBound, Scopes: grants, CertFingerprint: pin})
	if e != nil {
		return PairingInvite{}, e
	}
	id, _ := a.backendIdentity()
	payload, e := identity.PairingPayload{Version: identity.PairingPayloadVersion, Purpose: "own-introduction", BackendID: id, BackendName: a.backendDisplayName(), Endpoint: endpoint, Token: link.Token, CertFingerprint: pin}.Encode()
	if e != nil {
		return PairingInvite{}, e
	}
	return PairingInvite{LinkID: link.Link.ID, URL: page + pairingFragmentPrefix + payload, ExpiresAtMs: link.Link.ExpiresAt}, nil
}

//ao:scope session
//ao:route home
//ao:remote
func (a *App) IntroduceOwnDevice(ctx context.Context, targetBackendID string) (PairingInvite, error) {
	caller, e := a.ownCaller(ctx)
	if e != nil {
		return PairingInvite{}, e
	}
	if a.backends == nil {
		return PairingInvite{}, errNoBackendProfiles
	}
	rows, e := a.store.OwnDevices()
	if e != nil {
		return PairingInvite{}, e
	}
	found := false
	for _, m := range rows {
		if m.BackendID == targetBackendID && !m.Removed {
			found = true
		}
	}
	if !found {
		return PairingInvite{}, errors.New("computer is not an active own device")
	}
	snapshot, e := OwnDeviceSnapshot(a)
	if e != nil {
		return PairingInvite{}, e
	}
	var synced OwnDeviceList
	if e = a.backends.CallOwnDevice(ctx, targetBackendID, "SyncOwnDevices", &synced, snapshot.Members); e != nil {
		return PairingInvite{}, e
	}
	var invite PairingInvite
	e = a.backends.CallOwnDevice(ctx, targetBackendID, "MintOwnDeviceIntroduction", &invite, caller.KeyThumbprint)
	return invite, e
}

//ao:scope session
//ao:route home
//ao:remote
//ao:callerbound
func (a *App) AcceptOwnDeviceIntroduction(ctx context.Context, link string) error {
	_, e := a.ownCaller(ctx)
	if e != nil {
		return e
	}
	if a.backends == nil {
		return errNoBackendProfiles
	}
	payload, e := deviceclient.DecodeLink(link)
	if e != nil {
		return e
	}
	if payload.Purpose != "own-introduction" {
		return errors.New("invitation is not an own-device introduction")
	}
	members, e := a.store.OwnDevices()
	if e != nil {
		return e
	}
	var routes []computerroute.Route
	for _, member := range members {
		if !member.Removed && member.BackendID == payload.BackendID {
			routes = member.Routes
			break
		}
	}
	if len(routes) == 0 {
		return errors.New("introduction does not name an active own computer with reachable addresses")
	}
	// The session and key remain owned by the local manager. The target enforces
	// the exact recipient key before spending the invitation.
	// The manager publishes the new profile on backend:set-changed itself,
	// before reconciliation sees it as present. A profile saved whose
	// acknowledging rotation failed is still a new connection here, and the
	// caller still hears the failure.
	added, e := a.backends.AcceptOwnDeviceIntroduction(ctx, link, routes)
	if added {
		NotifyOwnDevices(a)
	}
	return e
}

func MintLocalOwnDeviceIntroduction(a *App, key string) (PairingInvite, error) {
	return a.MintOwnDeviceIntroduction(context.Background(), key)
}
func ownMemberClass(m OwnDeviceMember) identity.DeviceClass {
	if m.DeviceClass != "" {
		return identity.DeviceClass(m.DeviceClass)
	}
	return identity.DeviceDesktop
}
func (a *App) ownPairingAdmin(ctx context.Context) error {
	if id := transport.SessionFromContext(ctx); id == "" {
		return nil
	} else {
		state, e := a.accessState()
		if e != nil {
			return e
		}
		session, reason := state.sessions.Live(id)
		if reason.Refused() {
			return errors.New("session is no longer active")
		}
		device, e := a.store.GetDevice(session.DeviceID)
		if e != nil {
			return e
		}
		if device.Channel == identity.LocalChannel {
			return nil
		}
	}
	_, err := a.ownCaller(ctx)
	return err
}

// Personal enrollment authorizes the joining computer to host reciprocal
// connections. Use the same listener/native relay lifecycle as the settings UI.
// The read and the apply sit under one hold of networkApply, so a save from
// the settings screen cannot land between them and be overwritten.
func (a *App) ensureOwnDeviceHosting() error {
	a.networkApply.Lock()
	defer a.networkApply.Unlock()
	settings := a.persistedNetworkSettings()
	if settings.BindAll {
		return nil
	}
	settings.BindAll = true
	_, err := a.applyNetworkSettings(context.Background(), settings)
	return err
}

// MintOwnDevicePairing is the network-automatic counterpart for local console
// and headless setup. Ordinary/limited invitations keep their existing method.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) MintOwnDevicePairing(ctx context.Context, deviceClass string) (PairingInvite, error) {
	if e := a.ownPairingAdmin(ctx); e != nil {
		return PairingInvite{}, e
	}
	if e := a.enableOwnDevices(); e != nil {
		return PairingInvite{}, e
	}
	return a.mintDevicePairingPurpose(deviceClass, "full", "", "own-device", false)
}

func (a *App) mergeOwnDevicesAs(caller OwnDeviceMember, members []OwnDeviceMember) (bool, error) {
	state, e := a.accessState()
	if e != nil {
		return false, e
	}
	changed, e := state.sessions.MergeOwnDevicesAs(caller, members)
	if changed {
		NotifyOwnDevices(a)
	}
	return changed, e
}
