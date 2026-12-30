package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/notify"
	"agent-overflow/internal/push"
	"agent-overflow/internal/serialqueue"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// Phone push delivery through the hosted AO push relay (`cmd/ao-push-relay`).
//
// Each paired phone registers a per-host revocable grant (`grantId`,
// `sendSecret`) and a per-grant 32-byte AES-256-GCM key (`encKey`) via
// `RegisterPushGrant`. This backend encrypts every notification envelope
// (including real thread titles, bodies, computer name, monotonic revision,
// expiry, and route target) before calling the relay, so neither the relay
// nor Google/Apple sees plaintext notification content.

type pushDispatch struct {
	queue serialqueue.Queue

	mu           sync.Mutex
	sender       push.Sender
	senderGen    uint64
	relayHost    string
	deviceErrors map[string]string
	lastError    string
	osIdleActive func() bool
	clock        pushClock
	deliveryCtx  context.Context
	deliveryStop context.CancelFunc

	// Queue-only state (touched solely inside push.queue jobs).
	loggedKinds map[notify.Kind]struct{}
	delivered   map[string]*deliveredTracker
	held        map[string]*heldPush
	heldOrder   []string
	heldGen     uint64
	idlePoll    pushTimer
	idlePollGen uint64
}

type deliveredTracker struct {
	ids        map[string]struct{}
	order      []string
	overflowed bool
}

const (
	pushDrainTimeout                  = 3 * time.Second
	maxTrackedPushDeliveriesPerDevice = 256
	maxPushFieldBytes                 = 256
)

// loadPushSender installs the hosted relay sender at boot when this process
// can reach the network. Isolated loopback instances and `-tags noremote`
// builds install no real sender (harness boots install their own recorder).
func (a *App) loadPushSender() {
	if a.netReach.LoopbackOnly() {
		return
	}
	relayURL := push.ResolveRelayURL()
	if relayURL == "" {
		return
	}
	sender, err := push.NewRelaySender(relayURL)
	if err != nil {
		if !errors.Is(err, buildvariant.ErrRemoteAccessUnavailable) {
			log.Printf("push: configure relay sender: %v", err)
		}
		return
	}
	host := ""
	if push.IsCustomRelayURL(relayURL) {
		host = sender.Host()
	}
	a.installPushSender(sender, host)
}

// installPushSender swaps the sender live and advances senderGen so late
// completions from a previous sender never pollute the new sender's status.
func (a *App) installPushSender(sender push.Sender, relayHost string) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	a.push.senderGen++
	a.push.sender = sender
	a.push.relayHost = relayHost
	a.push.deviceErrors = nil
	a.push.lastError = ""
}

// pushDeliveryCtx returns a context for outbound push delivery and shutdown
// flushes that survives a.cancelLifeCtx() and is cancelled only when drainPush
// completes or exhausts its bounded shutdown budget.
func (a *App) pushDeliveryCtx() context.Context {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	if a.push.deliveryCtx == nil {
		a.push.deliveryCtx, a.push.deliveryStop = context.WithCancel(context.WithoutCancel(a.lifeCtx()))
	}
	return a.push.deliveryCtx
}

func (a *App) cancelPushDelivery() {
	a.push.mu.Lock()
	stop := a.push.deliveryStop
	a.push.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (a *App) currentPushSender() push.Sender {
	sender, _ := a.currentPushSenderState()
	return sender
}

func (a *App) currentPushSenderState() (push.Sender, uint64) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	return a.push.sender, a.push.senderGen
}

func (a *App) pushNowMs() int64 {
	if state := a.identityState(); state != nil && state.sessions != nil {
		return state.sessions.Now()
	}
	return time.Now().UnixMilli()
}

// pushFanout enqueues encrypted mobile push delivery for one canonical
// notification fact.
func (a *App) pushFanout(send notify.Send) {
	if a.store == nil {
		return
	}
	if a.currentPushSender() == nil {
		return
	}
	backendID := a.notificationBackendID()
	name := a.backendDisplayName()
	a.push.queue.Go(func() { a.deliverPush(backendID, name, send) })
}

func (a *App) deliverPush(backendID, backendName string, send notify.Send) {
	if err := a.waitForBootStepsCommitted(a.lifeCtx()); err != nil {
		return
	}
	if send.Retract {
		cancelledHeld := a.cancelHeldPush(send.ID)
		a.dispatchPushNow(a.pushDeliveryCtx(), backendID, backendName, send, cancelledHeld)
		return
	}
	if a.hasActivePersonalDesktop() {
		if grants, err := a.store.LivePushGrants(a.pushNowMs()); err == nil && len(grants) == 0 {
			return
		}
		a.holdPush(backendID, backendName, send)
		return
	}
	// Supersede any stale held entry for the same ID BEFORE dispatching the
	// newer immediate send so a pending idle flush can never overwrite newer
	// content with a higher revision.
	a.cancelHeldPush(send.ID)
	a.dispatchPushNow(a.pushDeliveryCtx(), backendID, backendName, send, false)
}

func (a *App) dispatchPushNow(ctx context.Context, backendID, backendName string, send notify.Send, cancelledHeld bool) {
	sender, gen := a.currentPushSenderState()
	if sender == nil {
		return
	}
	now := a.pushNowMs()
	grants, err := a.store.LivePushGrants(now)
	if err != nil {
		a.recordPushFailure(gen, "", send.Kind, fmt.Errorf("read push registrations: %w", err))
		return
	}
	a.prunePushErrors(gen, grants)
	if len(grants) == 0 {
		return
	}
	rev := send.Rev
	if rev == 0 {
		rev, err = a.store.NextPushRevision()
		if err != nil {
			a.recordPushFailure(gen, "", send.Kind, fmt.Errorf("allocate push revision: %w", err))
			return
		}
	}

	for i, grant := range grants {
		if ctx.Err() != nil {
			return
		}
		// Re-fetch current authorized row after revision write and after any
		// previous blocking send so revocations, sender swaps, or mid-flight
		// grant rotations use fresh authority and credentials.
		if i > 0 {
			curSender, curGen := a.currentPushSenderState()
			if curSender == nil || curGen != gen {
				return
			}
		}
		liveGrants, liveErr := a.store.LivePushGrants(a.pushNowMs())
		if liveErr != nil {
			a.recordPushFailure(gen, "", send.Kind, fmt.Errorf("read push registrations: %w", liveErr))
			return
		}
		fresh, ok := findPushGrant(liveGrants, grant.DeviceID)
		if !ok {
			continue
		}
		grant = fresh
		if send.Retract && !a.shouldSendPushRetract(grant.DeviceID, send.ID, cancelledHeld) {
			continue
		}
		if !a.pushAllowed(grant, send) {
			continue
		}
		message, err := push.MessageFor(
			send,
			grant.GrantID,
			grant.SendSecret,
			grant.EncKey,
			grant.Platform,
			backendID,
			backendName,
			rev,
			now,
		)
		if err != nil {
			a.recordPushFailure(gen, grant.DeviceID, send.Kind, err)
			continue
		}
		a.sendOnePush(ctx, sender, gen, grant, message, send)
	}
}

func findPushGrant(grants []store.PushGrant, deviceID string) (store.PushGrant, bool) {
	for _, g := range grants {
		if g.DeviceID == deviceID {
			return g, true
		}
	}
	return store.PushGrant{}, false
}

// shouldSendPushRetract suppresses retractions when no matching alert was ever
// sent to this device:
//   - Any alert cancelled while still held (never dispatched to phones) only
//     needs a retraction if an earlier alert under the same ID was delivered.
//   - Frequent `thread:` retractions (turn start, read) require a tracked
//     delivery (or tracker overflow).
//   - Other non-held retractions (e.g. deferred migration, session-start,
//     attention, approvals after restart) always go through so pre-restart
//     alerts clear.
func (a *App) shouldSendPushRetract(deviceID, sendID string, cancelledHeld bool) bool {
	if !cancelledHeld && !notify.IsThreadNotificationID(sendID) {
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
	tracker.order = slices.DeleteFunc(tracker.order, func(id string) bool { return id == sendID })
	if len(tracker.ids) == 0 && !tracker.overflowed {
		delete(a.push.delivered, deviceID)
	}
}

// pushAllowed checks that phone's own device-tier preferences. Retractions are
// never preference-gated so flipping a toggle mid-flight cannot strand alerts.
func (a *App) pushAllowed(grant store.PushGrant, send notify.Send) bool {
	if send.Retract {
		return true
	}
	current := settings.DefaultSettings
	if a.settings != nil {
		current = a.settings.For("device:" + grant.DeviceID).Get()
	}
	return notificationPreferenceRefusalIn(current, send) == nil
}

func (a *App) sendOnePush(ctx context.Context, sender push.Sender, gen uint64, grant store.PushGrant, message push.Message, send notify.Send) {
	if !send.Retract {
		a.markPushDelivered(grant.DeviceID, send.ID)
	}
	err := sender.Send(ctx, message)
	switch {
	case err == nil:
		a.notePushSuccess(gen, grant.DeviceID)
		if send.Retract {
			a.clearPushDelivered(grant.DeviceID, send.ID)
		}
	case errors.Is(err, push.ErrGrantGone):
		// Conditional delete on (deviceID, grantID) so a late 410 for an older
		// grant never deletes a replacement grant the phone registered meanwhile.
		removed, delErr := a.store.DeletePushGrantIfMatch(grant.DeviceID, grant.GrantID)
		if delErr != nil {
			log.Printf("push: drop revoked grant for device %s: %v", grant.DeviceID, delErr)
			return
		}
		if removed {
			delete(a.push.delivered, grant.DeviceID)
			a.notePushSuccess(gen, grant.DeviceID)
		}
	case errors.Is(err, push.ErrAddressSuspended):
		// Keep the grant row intact (the phone will re-confirm its address at
		// the relay), but surface a visible warning so Settings never reports
		// silent failure as healthy.
		a.recordPushFailure(gen, grant.DeviceID, send.Kind, errors.New("phone push address needs refresh; open Agent Overflow on that phone"))
	default:
		a.recordPushFailure(gen, grant.DeviceID, send.Kind, err)
	}
}

func (a *App) prunePushErrors(gen uint64, grants []store.PushGrant) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	if a.push.senderGen != gen || len(a.push.deviceErrors) == 0 {
		return
	}
	delete(a.push.deviceErrors, "")
	live := make(map[string]struct{}, len(grants))
	for _, g := range grants {
		live[g.DeviceID] = struct{}{}
	}
	for deviceID := range a.push.deviceErrors {
		if _, ok := live[deviceID]; !ok {
			delete(a.push.deviceErrors, deviceID)
		}
	}
	a.recomputePushLastErrorLocked()
}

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
	var firstKey string
	for k := range a.push.deviceErrors {
		if firstKey == "" || k < firstKey {
			firstKey = k
		}
	}
	a.push.lastError = a.push.deviceErrors[firstKey]
}

func (a *App) drainPush(ctx context.Context, timeout time.Duration) error {
	// Flush any held alerts within the bounded shutdown budget so quitting the
	// desktop app while OS-active or closing the last subscriber delivers
	// pending phone alerts instead of stranding them, while never exceeding
	// the drain timeout.
	flushCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer a.cancelPushDelivery()
	a.push.queue.Go(func() { a.flushAllHeldPushes(flushCtx) })
	return drainSerialQueue(ctx, &a.push.queue, timeout)
}

// PushSenderStatus is what Settings shows about phone push on this computer.
type PushSenderStatus struct {
	Enabled           bool   `json:"enabled"`
	RelayHost         string `json:"relayHost"`
	LastError         string `json:"lastError"`
	RegisteredDevices int    `json:"registeredDevices"`
}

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

// RegisterPushGrant records the calling paired phone's relay grant and
// per-grant 32-byte AES-256-GCM encryption key (base64url or standard base64).
//
// Requires `threads:read`, matching `notification:send`, and binds the grant
// atomically to the calling session.
//
//ao:scope threads:read
//ao:route home
//ao:remote
func (a *App) RegisterPushGrant(ctx context.Context, platform, grantID, sendSecret, encKeyBase64 string) error {
	platform = strings.TrimSpace(platform)
	grantID = strings.TrimSpace(grantID)
	sendSecret = strings.TrimSpace(sendSecret)
	encKeyBase64 = strings.TrimSpace(encKeyBase64)

	if platform != "android" && platform != "ios" {
		return fmt.Errorf("push: unsupported platform %q", platform)
	}
	if grantID == "" || len(grantID) > maxPushFieldBytes {
		return fmt.Errorf("push: invalid grant id")
	}
	if sendSecret == "" || len(sendSecret) > maxPushFieldBytes {
		return fmt.Errorf("push: invalid send secret")
	}
	encKey, err := decodePushEncKey(encKeyBase64)
	if err != nil {
		return err
	}
	sessionID, device, err := a.callerPushDevice(ctx)
	if err != nil {
		return err
	}
	err = a.store.UpsertPushGrantForSession(sessionID, device.ID, platform, grantID, sendSecret, encKey, a.pushNowMs())
	if errors.Is(err, store.ErrPushSessionUnauthorized) {
		return transport.AuthRefused(identity.ReasonRevokedSession.Code())
	}
	return err
}

func decodePushEncKey(encoded string) ([]byte, error) {
	if encoded == "" {
		return nil, fmt.Errorf("push: encryption key is required")
	}
	// Accept raw base64url (preferred) or standard padded base64.
	if raw, err := base64.RawURLEncoding.DecodeString(encoded); err == nil && len(raw) == push.EncKeyBytes {
		return raw, nil
	}
	if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(raw) == push.EncKeyBytes {
		return raw, nil
	}
	return nil, fmt.Errorf("push: encryption key must decode to %d bytes", push.EncKeyBytes)
}

// UnregisterPushGrant forgets the calling device's relay grant and
// best-effort relinquishes it at the push relay.
//
//ao:scope session
//ao:route home
func (a *App) UnregisterPushGrant(ctx context.Context) error {
	sessionID, device, err := a.callerPushDevice(ctx)
	if err != nil {
		return err
	}
	removedGrant, removed, err := a.store.DeletePushGrantForSession(sessionID, device.ID)
	if err != nil {
		return err
	}
	if removed {
		a.relinquishGrantAsync(removedGrant.GrantID, removedGrant.SendSecret)
	}
	return nil
}

func (a *App) relinquishGrantAsync(grantID, sendSecret string) {
	sender := a.currentPushSender()
	rel, ok := sender.(push.Relinquisher)
	if !ok || grantID == "" || sendSecret == "" {
		return
	}
	a.push.queue.Go(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(a.lifeCtx()), 5*time.Second)
		defer cancel()
		if err := rel.RelinquishGrant(ctx, grantID, sendSecret); err != nil {
			log.Printf("push: relinquish grant: %v", err)
		}
	})
}

// GetPushSenderStatus reports hosted push availability and registered device count.
//
//ao:scope access:admin
//ao:route home
func (a *App) GetPushSenderStatus() (PushSenderStatus, error) {
	if a.store == nil {
		return PushSenderStatus{}, fmt.Errorf("push: the store is unavailable")
	}
	grants, err := a.store.LivePushGrants(a.pushNowMs())
	if err != nil {
		return PushSenderStatus{}, err
	}
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	return PushSenderStatus{
		Enabled:           a.push.sender != nil,
		RelayHost:         a.push.relayHost,
		LastError:         a.push.lastError,
		RegisteredDevices: len(grants),
	}, nil
}
