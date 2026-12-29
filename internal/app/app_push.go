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
// configMu serializes SetPushSenderCredential and ClearPushSenderCredential
// across the store write and live sender swap (never held over network I/O).
// mu guards the installed sender, its monotonic generation, and status fields
// read by RPCs on other goroutines. Queue-only fields are touched solely
// inside push.queue jobs.
type pushDispatch struct {
	queue    serialqueue.Queue
	configMu sync.Mutex

	mu           sync.Mutex
	sender       push.Sender
	senderGen    uint64
	projectID    string
	clientEmail  string
	deviceErrors map[string]string
	lastError    string

	// Queue-only state (touched solely inside push.queue jobs).
	loggedKinds map[notify.Kind]struct{}
	// delivered tracks which notification IDs were pushed to each device so
	// frequent thread: retractions (turn start, read) do not wake phones that
	// never received the alert.
	delivered map[string]*deliveredTracker
}

type deliveredTracker struct {
	ids        map[string]struct{}
	order      []string
	overflowed bool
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
// monotonic senderGen ensures completions from an older sender never mutate
// the new sender's status.
func (a *App) installPushSender(sender push.Sender, projectID, clientEmail string) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	a.push.senderGen++
	a.push.sender = sender
	a.push.projectID = projectID
	a.push.clientEmail = clientEmail
	a.push.deviceErrors = nil
	a.push.lastError = ""
}

// currentPushSender answers the installed sender, nil when there is none.
func (a *App) currentPushSender() push.Sender {
	sender, _ := a.currentPushSenderState()
	return sender
}

func (a *App) currentPushSenderState() (push.Sender, uint64) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	return a.push.sender, a.push.senderGen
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
	sender, gen := a.currentPushSenderState()
	if sender == nil {
		return
	}
	tokens, err := a.store.LivePushTokens(time.Now().UnixMilli())
	if err != nil {
		a.recordPushFailure(gen, "", send.Kind, fmt.Errorf("read push registrations: %w", err))
		return
	}
	a.prunePushErrors(gen, tokens)
	for i, token := range tokens {
		if i > 0 {
			// Re-verify sender generation and live registration after a
			// previous blocking send so clearing the credential or revoking/
			// rotating device B while device A was in flight takes effect
			// before device B is contacted.
			curSender, curGen := a.currentPushSenderState()
			if curSender == nil || curGen != gen {
				return
			}
			liveTokens, liveErr := a.store.LivePushTokens(time.Now().UnixMilli())
			if liveErr != nil {
				a.recordPushFailure(gen, "", send.Kind, fmt.Errorf("read push registrations: %w", liveErr))
				return
			}
			if !pushTokenStillLive(liveTokens, token.DeviceID, token.Token) {
				continue
			}
		}
		if send.Retract && !a.shouldSendPushRetract(token.DeviceID, send.ID) {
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
			a.recordPushFailure(gen, "", send.Kind, err)
			return
		}
		a.sendOnePush(sender, gen, token, message, send)
	}
}

func pushTokenStillLive(tokens []store.PushToken, deviceID, tokenValue string) bool {
	for _, t := range tokens {
		if t.DeviceID == deviceID && t.Token == tokenValue {
			return true
		}
	}
	return false
}

// shouldSendPushRetract decides whether to send a retraction for sendID to
// deviceID. Frequent thread: retractions (turn start, read) are suppressed
// when no matching alert is tracked for the device (unless the tracker
// overflowed). Non-thread retractions (e.g. deferred migration, session-start
// recovery, attention, approvals) only fire when a real alert is clearing and
// may cross a process restart, so they always go through.
func (a *App) shouldSendPushRetract(deviceID, sendID string) bool {
	if !strings.HasPrefix(sendID, "thread:") {
		return true
	}
	if a.push.delivered == nil {
		return false
	}
	tracker := a.push.delivered[deviceID]
	if tracker == nil {
		return false
	}
	if tracker.overflowed {
		return true
	}
	_, ok := tracker.ids[sendID]
	return ok
}

func (a *App) markPushDelivered(deviceID, sendID string) {
	if a.push.delivered == nil {
		a.push.delivered = make(map[string]*deliveredTracker)
	}
	tracker := a.push.delivered[deviceID]
	if tracker == nil {
		tracker = &deliveredTracker{ids: make(map[string]struct{})}
		a.push.delivered[deviceID] = tracker
	}
	if _, exists := tracker.ids[sendID]; exists {
		return
	}
	for len(tracker.ids) >= maxTrackedPushDeliveriesPerDevice && len(tracker.order) > 0 {
		oldest := tracker.order[0]
		tracker.order = tracker.order[1:]
		delete(tracker.ids, oldest)
		tracker.overflowed = true
	}
	tracker.ids[sendID] = struct{}{}
	tracker.order = append(tracker.order, sendID)
}

func (a *App) clearPushDelivered(deviceID, sendID string) {
	if a.push.delivered == nil {
		return
	}
	tracker := a.push.delivered[deviceID]
	if tracker == nil {
		return
	}
	delete(tracker.ids, sendID)
	if len(tracker.ids) == 0 && !tracker.overflowed {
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
func (a *App) sendOnePush(sender push.Sender, gen uint64, token store.PushToken, message push.Message, send notify.Send) {
	// Mark non-retractions before the network call so an ambiguous timeout
	// (where FCM accepted the alert before the connection dropped) still
	// permits a subsequent retraction to clear it.
	if !send.Retract {
		a.markPushDelivered(token.DeviceID, send.ID)
	}
	// Detached from the app context: the shutdown drain lets a send in
	// flight finish after Step 1b cancels it, bounded by the sender's own
	// timeout.
	err := sender.Send(context.WithoutCancel(a.lifeCtx()), message)
	switch {
	case err == nil:
		a.notePushSuccess(gen, token.DeviceID)
		if send.Retract {
			a.clearPushDelivered(token.DeviceID, send.ID)
		}
	case errors.Is(err, push.ErrTokenGone):
		// Delete conditionally on the exact token that failed so a late
		// UNREGISTERED for an older token never deletes a newly rotated token
		// or wipes the new token's delivery tracker/error state.
		removed, delErr := a.store.DeletePushTokenIfMatch(token.DeviceID, token.Token)
		if delErr != nil {
			log.Printf("push: drop the dead registration for device %s: %v", token.DeviceID, delErr)
			return
		}
		if removed {
			delete(a.push.delivered, token.DeviceID)
			a.notePushSuccess(gen, token.DeviceID)
		}
	default:
		a.recordPushFailure(gen, token.DeviceID, send.Kind, err)
	}
}

// prunePushErrors clears a prior global store-read failure and drops error
// entries for devices that are no longer in the live registration set.
func (a *App) prunePushErrors(gen uint64, tokens []store.PushToken) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	if a.push.senderGen != gen || len(a.push.deviceErrors) == 0 {
		return
	}
	delete(a.push.deviceErrors, "")
	live := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		live[t.DeviceID] = struct{}{}
	}
	for deviceID := range a.push.deviceErrors {
		if _, ok := live[deviceID]; !ok {
			delete(a.push.deviceErrors, deviceID)
		}
	}
	a.recomputePushLastErrorLocked()
}

// notePushSuccess clears the standing fault for deviceID without hiding
// another device's standing failure.
func (a *App) notePushSuccess(gen uint64, deviceID string) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	if a.push.senderGen != gen {
		return
	}
	if deviceID != "" && a.push.deviceErrors != nil {
		delete(a.push.deviceErrors, deviceID)
	}
	a.recomputePushLastErrorLocked()
}

// recordPushFailure keeps the standing failure per device (or global when
// deviceID is empty) and logs ONCE per kind.
func (a *App) recordPushFailure(gen uint64, deviceID string, kind notify.Kind, err error) {
	if err == nil {
		return
	}
	a.push.mu.Lock()
	if a.push.senderGen == gen {
		if a.push.deviceErrors == nil {
			a.push.deviceErrors = make(map[string]string)
		}
		if _, exists := a.push.deviceErrors[deviceID]; !exists {
			a.push.deviceErrors[deviceID] = err.Error()
		}
		a.recomputePushLastErrorLocked()
	}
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
func (a *App) callerPushDevice(ctx context.Context) (string, store.Device, error) {
	sessionID := transport.SessionFromContext(ctx)
	if sessionID == "" {
		return "", store.Device{}, fmt.Errorf("push: registration is for a call made from a paired device's session")
	}
	state := a.identityState()
	if state == nil {
		return "", store.Device{}, fmt.Errorf("push: identity is not wired")
	}
	session, reason := state.sessions.Live(sessionID)
	if reason.Refused() {
		return "", store.Device{}, transport.AuthRefused(reason.Code())
	}
	device, err := a.store.GetDevice(session.DeviceID)
	if err != nil {
		return "", store.Device{}, fmt.Errorf("push: read the session's device: %w", err)
	}
	if device.Channel == identity.LocalChannel {
		return "", store.Device{}, fmt.Errorf("push: the local page channel is not one device, so it cannot register for push")
	}
	return sessionID, device, nil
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
	sessionID, device, err := a.callerPushDevice(ctx)
	if err != nil {
		return err
	}
	err = a.store.UpsertPushTokenForSession(sessionID, device.ID, platform, token, time.Now().UnixMilli())
	if errors.Is(err, store.ErrPushSessionUnauthorized) {
		return transport.AuthRefused(identity.ReasonRevokedSession.Code())
	}
	return err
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
	_, device, err := a.callerPushDevice(ctx)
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
	a.push.configMu.Lock()
	defer a.push.configMu.Unlock()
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
	a.push.configMu.Lock()
	defer a.push.configMu.Unlock()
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
