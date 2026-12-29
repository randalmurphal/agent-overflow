package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/push"
	"agent-overflow/internal/serialqueue"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// The phone half of the notification path (docs/specs/remote-access.md §9,
// "Push"). `internal/notify` decides WHAT a moment says, `notifyOS` presents
// it on the machine this process runs on, and this file wakes the phones
// that were not looking.
//
// IT HANGS OFF queueNotification, NOT OFF A SECOND TAP. One mapping, two
// audiences: the desktop presenter and the fan-out see the exact same
// notify.Send, so a phone can never be told something the desktop was not,
// and a retraction reaches both or neither.
//
// ITS OWN QUEUE, THOUGH. The desktop's toast is local and fast; a send to
// Google is a TLS round trip to another continent that can hang for the
// full ten seconds of its timeout. Sharing the notification queue would
// mean one slow send delaying the next turn's toast on the machine the
// person is sitting at. So: two queues, each serial for the same reason —
// ORDER is the retraction contract, and a retract that overtook its own
// send would leave a notification on a lock screen forever.
//
// OWNER-ONLY, THIS WAVE (user ruling 2026-09-01). The owner's backend holds
// a credential and sends; a friend's backend holds none, so its Sender is
// nil and it records registrations without sending. That nil check is the
// whole of the difference, which is what lets the designed next step — the
// home backend as a wake relay for the backends attached to it — arrive as
// a different Sender and change no caller here.

// pushDispatch is the App's push coordination: the ordered queue sends run
// on, the sender they run through, and what the owner is shown about it.
//
// loggedKinds is touched ONLY from queue jobs, which run one at a time with
// a happens-before edge between them, so it needs no lock — the same
// arrangement notificationDispatch's ledger has. Everything under mu is
// read by RPCs on other goroutines and does.
type pushDispatch struct {
	queue serialqueue.Queue

	mu           sync.Mutex
	sender       push.Sender
	projectID    string
	clientEmail  string
	deviceErrors map[string]string
	lastError    string

	// Queue-only state (touched solely inside push.queue jobs).
	loggedKinds map[notify.Kind]struct{}
	// delivered tracks which notification IDs were actually pushed to each
	// device so retractions (e.g. MapThreadResumed on turn start or read
	// withdrawals) never wake phones that never received the alert.
	delivered map[string]map[string]struct{}
}

// pushDrainTimeout bounds shutdown's wait for the queue. Longer than the
// notification drain because the work is a network round trip rather than a
// D-Bus call, and short enough that an unreachable Google cannot hold a quit
// open: one in-flight send is worth finishing, a backlog is not.
const pushDrainTimeout = 3 * time.Second

// loadPushSender installs the sender this backend sends with, from the
// credential the owner pasted. Called once at boot, after the store opens.
//
// No credential is the RESTING STATE of every backend but the owner's own,
// so an absent row is not a failure and says nothing in the log. A row that
// will not parse IS worth a line: the owner pasted something, and the only
// other evidence would be phones that quietly stop buzzing.
func (a *App) loadPushSender() {
	if a.store == nil {
		return
	}
	cred, err := a.store.GetPushSender()
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("push: read the sender credential: %v", err)
		}
		return
	}
	parsed, err := push.ParseCredential([]byte(cred.CredentialJSON))
	if err != nil {
		log.Printf("push: the stored sender credential is unusable: %v", err)
		return
	}
	sender, err := a.newFCMSender(parsed)
	if err != nil {
		log.Printf("push: build the sender: %v", err)
		return
	}
	a.installPushSender(sender, parsed.ProjectID, parsed.ClientEmail)
}

// newFCMSender builds the sender for a stored or pasted credential. A
// loopback Reach builds none: every send would reach Google's token and
// messaging endpoints from an instance confined to this machine.
func (a *App) newFCMSender(cred push.Credential) (*push.FCMSender, error) {
	if a.netReach.LoopbackOnly() {
		return nil, errPushIsolated
	}
	return push.NewFCMSender(cred)
}

// errPushIsolated refuses a real push sender in an instance confined to
// this machine. The harness recorder (InstallHarnessPushSender) is not one.
var errPushIsolated = errors.New("push: sending is off in an isolated instance")

// installPushSender swaps the sender live. The queue may be mid-send with
// the previous one, which is fine: a Sender is immutable once built, and the
// job holds its own reference.
func (a *App) installPushSender(sender push.Sender, projectID, clientEmail string) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	a.push.sender = sender
	a.push.projectID = projectID
	a.push.clientEmail = clientEmail
	a.push.deviceErrors = nil
	a.push.lastError = ""
}

// currentPushSender answers the installed sender, nil when there is none.
func (a *App) currentPushSender() push.Sender {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	return a.push.sender
}

// pushFanout wakes every live registration for one mapped moment.
//
// Called from queueNotification's job, on the NOTIFICATION queue, so it must
// not do the work inline — it hands it to its own queue and returns.
//
// The two early returns are the cheap ones, and they are checked in this
// order on purpose: a backend with no credential is the common case (every
// friend's backend, and the owner's until they paste one), and it must cost
// nothing at all — not a queue job, not a SQLite read. THE COMMENT THAT
// MATTERS: when the home backend becomes a wake relay for the backends
// attached to it (§18 item 1), that backend gets a forwarding Sender here
// and this branch simply stops being taken. Nothing downstream changes.
func (a *App) pushFanout(send notify.Send) {
	if a.store == nil {
		return
	}
	if a.currentPushSender() == nil {
		return
	}
	// The identity is the SAME one every frame this backend pushes over a
	// socket is stamped with (`notificationBackendID`), which is what lets
	// the phone's presenters compose one tray tag for one moment.
	backendID := a.notificationBackendID()
	name := a.backendDisplayName()
	a.push.queue.Go(func() { a.deliverPush(backendID, name, send) })
}

// maxTrackedPushDeliveriesPerDevice bounds the in-memory delivered ledger
// per device so a long-running backend cannot grow without limit.
const maxTrackedPushDeliveriesPerDevice = 256

// deliverPush is the fan-out body, on the push queue. It waits for the
// boot's steps before clients, which on a trial follow the commit, because a
// push reaches the network and a rolled-back trial cannot take one back.
func (a *App) deliverPush(backendID, backendName string, send notify.Send) {
	if err := a.waitForBootSteps(a.lifeCtx()); err != nil {
		return
	}
	// Re-read the current sender inside the queue job so ClearPushSenderCredential
	// or a sender swap takes effect immediately for queued deliveries.
	sender := a.currentPushSender()
	if sender == nil {
		return
	}
	tokens, err := a.store.LivePushTokens(time.Now().UnixMilli())
	if err != nil {
		a.recordPushFailure("", send.Kind, fmt.Errorf("read push registrations: %w", err))
		return
	}
	for _, token := range tokens {
		if send.Retract && !a.wasPushDelivered(token.DeviceID, send.ID) {
			continue
		}
		if !a.pushAllowed(token, send) {
			continue
		}
		message, err := push.MessageFor(send, token.Token, backendID, backendName)
		if err != nil {
			// The mapping produced something the contract refuses. It is
			// the same message for every device, so one report is the
			// whole story and the loop has nothing left to do.
			a.recordPushFailure("", send.Kind, err)
			return
		}
		a.sendOnePush(sender, token, message, send)
	}
}

func (a *App) wasPushDelivered(deviceID, sendID string) bool {
	if a.push.delivered == nil {
		return false
	}
	_, ok := a.push.delivered[deviceID][sendID]
	return ok
}

func (a *App) markPushDelivered(deviceID, sendID string) {
	if a.push.delivered == nil {
		a.push.delivered = make(map[string]map[string]struct{})
	}
	byID := a.push.delivered[deviceID]
	if byID == nil {
		byID = make(map[string]struct{})
		a.push.delivered[deviceID] = byID
	}
	if len(byID) >= maxTrackedPushDeliveriesPerDevice {
		clear(byID)
	}
	byID[sendID] = struct{}{}
}

func (a *App) clearPushDelivered(deviceID, sendID string) {
	if a.push.delivered == nil {
		return
	}
	byID := a.push.delivered[deviceID]
	if byID == nil {
		return
	}
	delete(byID, sendID)
	if len(byID) == 0 {
		delete(a.push.delivered, deviceID)
	}
}

// pushAllowed is the per-device preference gate: the same question
// notifyOS asks about the machine this process runs on, asked about a
// phone, through that phone's own device-tier bucket.
//
// A RETRACTION IS NEVER GATED, for the reason notifyOS states: withdrawing
// something already on a lock screen is the opposite of an interruption,
// and gating it would let a toggle strand the very alerts it was flipped to
// stop.
func (a *App) pushAllowed(token store.PushToken, send notify.Send) bool {
	if send.Retract {
		return true
	}
	current := settings.DefaultSettings
	if a.settings != nil {
		current = a.settings.For("device:"+token.DeviceID, settingsDeviceClass(token.DeviceClass)).Get()
	}
	return notificationPreferenceRefusalIn(current, send) == nil
}

// sendOnePush delivers to one device and reacts to the one failure that has
// a reaction.
func (a *App) sendOnePush(sender push.Sender, token store.PushToken, message push.Message, send notify.Send) {
	// Detached from the app context: the shutdown drain lets a send in
	// flight finish after Step 1b cancels it, bounded by the sender's own
	// timeout.
	err := sender.Send(context.WithoutCancel(a.lifeCtx()), message)
	switch {
	case err == nil:
		a.notePushSuccess(token.DeviceID)
		if send.Retract {
			a.clearPushDelivered(token.DeviceID, send.ID)
		} else {
			a.markPushDelivered(token.DeviceID, send.ID)
		}
	case errors.Is(err, push.ErrTokenGone):
		// Delete conditionally on the exact token that failed so a late
		// UNREGISTERED for an older token never deletes a newly rotated token.
		delete(a.push.delivered, token.DeviceID)
		a.notePushSuccess(token.DeviceID)
		if _, delErr := a.store.DeletePushTokenIfMatch(token.DeviceID, token.Token); delErr != nil {
			log.Printf("push: drop the dead registration for device %s: %v", token.DeviceID, delErr)
		}
	default:
		a.recordPushFailure(token.DeviceID, send.Kind, err)
	}
}

// notePushSuccess clears the standing fault for deviceID without hiding
// another device's standing failure.
func (a *App) notePushSuccess(deviceID string) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	if deviceID != "" && a.push.deviceErrors != nil {
		delete(a.push.deviceErrors, deviceID)
	}
	a.recomputePushLastErrorLocked()
}

// recordPushFailure keeps the standing failure per device (or global when
// deviceID is empty) and logs ONCE per kind.
func (a *App) recordPushFailure(deviceID string, kind notify.Kind, err error) {
	if err == nil {
		return
	}
	a.push.mu.Lock()
	if a.push.deviceErrors == nil {
		a.push.deviceErrors = make(map[string]string)
	}
	if _, exists := a.push.deviceErrors[deviceID]; !exists {
		a.push.deviceErrors[deviceID] = err.Error()
	}
	a.recomputePushLastErrorLocked()
	a.push.mu.Unlock()

	if a.push.loggedKinds == nil {
		a.push.loggedKinds = make(map[notify.Kind]struct{}, 6)
	}
	if _, logged := a.push.loggedKinds[kind]; logged {
		return
	}
	a.push.loggedKinds[kind] = struct{}{}
	log.Printf("push: %v (further %s failures are not logged)", err, kind)
}

func (a *App) recomputePushLastErrorLocked() {
	if len(a.push.deviceErrors) == 0 {
		a.push.lastError = ""
		return
	}
	if global, ok := a.push.deviceErrors[""]; ok {
		a.push.lastError = global
		return
	}
	// Pick deterministically by device ID so status output is stable.
	var firstKey string
	for k := range a.push.deviceErrors {
		if firstKey == "" || k < firstKey {
			firstKey = k
		}
	}
	a.push.lastError = a.push.deviceErrors[firstKey]
}

// drainPush lets in-flight sends finish before the process goes away, beside
// the notification drain and for the same reason: the notification about a
// turn that completed during teardown is exactly the one somebody walked
// away from.
func (a *App) drainPush(ctx context.Context, timeout time.Duration) error {
	return drainSerialQueue(ctx, &a.push.queue, timeout)
}

// PushSenderStatus is what the owner is shown about this backend's ability
// to wake a phone.
//
// The credential itself is NOT here and cannot be: it is backend-local
// secret material of the same class as `signing_keys.secret`, and this shape
// is read by an admin device that is not at the machine. The project and the
// service account are what identify it; `LastError` is what says whether it
// still works.
type PushSenderStatus struct {
	Configured        bool   `json:"configured"`
	ProjectID         string `json:"projectId"`
	ClientEmail       string `json:"clientEmail"`
	LastError         string `json:"lastError"`
	RegisteredDevices int    `json:"registeredDevices"`
}

// callerPushDevice resolves the device a push registration belongs to: the
// one behind the CALLING session, never a parameter.
//
// A device id that came in as an argument would let any session register a
// token against any device, which is a way to have somebody else's phone
// woken by this backend. There is no reason for such a parameter to exist,
// so it does not.
//
// A connection on the local page channel is refused. That channel names the
// BACKEND's own channel rather than one screen — the embedded webview, the
// WSL relay and a `--connect` stub all present the single session this
// backend minted for itself — so there is no one device to attribute a
// registration to. A phone is a paired device or it is not registering.
func (a *App) callerPushDevice(ctx context.Context) (store.Device, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return store.Device{}, fmt.Errorf("push: registration is for a call made from a paired device's session")
	}
	state := a.identityState()
	if state == nil {
		return store.Device{}, fmt.Errorf("push: identity is not wired")
	}
	session, reason := state.sessions.Live(sessionID)
	if reason.Refused() {
		return store.Device{}, transport.AuthRefused(reason.Code())
	}
	device, err := a.store.GetDevice(session.DeviceID)
	if err != nil {
		return store.Device{}, fmt.Errorf("push: read the session's device: %w", err)
	}
	if device.Channel == identity.LocalChannel {
		return store.Device{}, fmt.Errorf("push: the local page channel is not one device, so it cannot register for push")
	}
	return device, nil
}

// RegisterPushToken records the platform registration token of the calling
// device, so this backend can wake it.
//
// Requires `threads:read`, matching the `notification:send` channel: a
// session without thread-read authority must not enroll for push alerts
// carrying thread routes, kinds, and backend names.
//
//ao:scope threads:read
//ao:route home
//ao:remote
func (a *App) RegisterPushToken(ctx context.Context, platform, token string) error {
	token = strings.TrimSpace(token)
	if err := validPushToken(token); err != nil {
		return err
	}
	device, err := a.callerPushDevice(ctx)
	if err != nil {
		return err
	}
	return a.store.UpsertPushToken(device.ID, platform, token, time.Now().UnixMilli())
}

// maxPushTokenBytes bounds a registration token. An FCM registration token is
// a couple of hundred bytes and every platform's is of that order, so the
// ceiling is far above any real one and far below a row worth storing by
// accident. It is a ceiling rather than an exact shape on purpose: the token
// is the PLATFORM's format and it has changed before, so this refuses what
// cannot be a token rather than describing what one is.
const maxPushTokenBytes = 4096

// validPushToken refuses what could not wake a phone.
//
// It runs before the calling device is resolved, so a registration that could
// never be delivered costs no store read. An empty or whitespace-only token
// is the one an unregistered shell sends when it means "I have nothing yet",
// and storing it would put this backend in the state where it believes it can
// wake a device and every send fails.
func validPushToken(token string) error {
	if token == "" {
		return fmt.Errorf("push: a registration is a platform token, and this one is empty")
	}
	if len(token) > maxPushTokenBytes {
		return fmt.Errorf("push: a registration token of %d bytes is past the %d-byte ceiling, "+
			"so it is not one this backend can send to", len(token), maxPushTokenBytes)
	}
	return nil
}

// UnregisterPushToken forgets the calling device's registration.
//
// The shell calls this before it closes the socket to a backend it is
// detaching, which is the only moment it still can: the registration lives
// on the backend, and a device that has already dropped the connection has
// no way to say "stop waking me".
//
//ao:scope session
//ao:route home
func (a *App) UnregisterPushToken(ctx context.Context) error {
	device, err := a.callerPushDevice(ctx)
	if err != nil {
		return err
	}
	_, err = a.store.DeletePushToken(device.ID)
	return err
}

// SetPushSenderCredential installs the service-account key this backend
// sends with.
//
// `access:admin` plus //ao:stepup, the posture of every other
// credential-shaped write on the admin surface (minting a pairing link,
// beginning a passkey registration, the network exposure writes). NOT
// `host`: host presence is granted to no session, so a host annotation would
// make the paste reachable from nowhere but the machine's own window — and
// the machine this credential most needs installing on is the serve host
// nobody sits at. The step-up is the proof §4 asks of a write that changes
// what every registered phone is woken by.
//
// VALIDATION IS SHAPE ONLY. Minting a token against the key would be the
// stronger check and it is deliberately not done: it would put a network
// call inside an RPC that must be testable, and this repo's tests reach no
// network. The first real send reports the rest, through
// GetPushSenderStatus's lastError, which is the surface the owner is already
// watching.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
//ao:remote
func (a *App) SetPushSenderCredential(credentialJSON string) error {
	if a.store == nil {
		return fmt.Errorf("push: the store is unavailable")
	}
	parsed, err := push.ParseCredential([]byte(credentialJSON))
	if err != nil {
		return err
	}
	sender, err := a.newFCMSender(parsed)
	if err != nil {
		return err
	}
	if err := a.store.SetPushSender(store.PushSenderCredential{
		ProjectID:      parsed.ProjectID,
		ClientEmail:    parsed.ClientEmail,
		CredentialJSON: string(parsed.Raw()),
		UpdatedAt:      time.Now().UnixMilli(),
	}); err != nil {
		return err
	}
	a.installPushSender(sender, parsed.ProjectID, parsed.ClientEmail)
	return nil
}

// ClearPushSenderCredential stops this backend sending.
//
// The REGISTRATIONS are deliberately left alone. A credential can be
// replaced in a minute, and dropping every phone's token with it would cost
// each of them a launch to come back — while the phones themselves have not
// changed their minds about being woken.
//
// Same scope and proof as installing one: withdrawing the credential is the
// same decision from the other side, and the owner who can no longer reach
// the machine is the one who most needs to be able to make it.
//
//ao:scope access:admin
//ao:route home
//ao:stepup
func (a *App) ClearPushSenderCredential() error {
	if a.store == nil {
		return fmt.Errorf("push: the store is unavailable")
	}
	if _, err := a.store.ClearPushSender(); err != nil {
		return err
	}
	a.installPushSender(nil, "", "")
	return nil
}

// GetPushSenderStatus answers whether this backend can wake a phone, and
// how many are registered.
//
// `access:admin`, like the credential writes, and without their step-up:
// reading whether this works changes nothing. "My phone stopped buzzing" is
// answered by this shape, and answering it should not require walking to
// the machine.
//
//ao:scope access:admin
//ao:route home
func (a *App) GetPushSenderStatus() (PushSenderStatus, error) {
	if a.store == nil {
		return PushSenderStatus{}, fmt.Errorf("push: the store is unavailable")
	}
	tokens, err := a.store.LivePushTokens(time.Now().UnixMilli())
	if err != nil {
		return PushSenderStatus{}, err
	}
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	return PushSenderStatus{
		Configured:        a.push.sender != nil,
		ProjectID:         a.push.projectID,
		ClientEmail:       a.push.clientEmail,
		LastError:         a.push.lastError,
		RegisteredDevices: len(tokens),
	}, nil
}
