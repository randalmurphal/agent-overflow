// Package attachedbackends is the desktop's set of OTHER machines: the
// backends this installation has paired with and now carries on its own
// listener, so one page can drive several computers without ever holding
// more than one credential (docs/specs/remote-access.md §10).
//
// It is the join between three packages that each know one third of the
// job and none of the others:
//
//   - internal/deviceclient owns the pairing, the device key, the pinned
//     certificate and the rotating session. One file per backend under a
//     profile directory this package is handed.
//   - internal/backendproxy owns the hop: bytes in, bytes out, the
//     session's credential swapped in on the way out.
//   - internal/transport owns the routes and who may reach them.
//
// What this package adds is the set: which profiles exist, what to call
// them, one live carrier per profile, and reachability ownership for those
// carriers. When a carrier observes a transport-level failure, it marks the
// computer unreachable, parks background session renewal (no open socket needs
// keeping alive while offline), runs a single credential-free /healthz prober
// with backoff (woken by OS sleep/wake, network changes, or explicit Retry),
// answers passive manifest polls immediately, and emits SetReachable once the
// computer responds again. Discovery probes candidates a person is about to
// pair with; a carried manifest fetch is still the one place the far side's
// verdict on a session is read and acted on.
package attachedbackends

import (
	"agent-overflow/internal/pairbootstrap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sync/singleflight"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/authlimit"
	"agent-overflow/internal/backendproxy"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/keyedlock"
	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workgroup"
)

// Manager is one installation's attached backends.
//
// The set itself is NOT cached: every listing reads the profile directory,
// which is what makes an attach, a rename and a removal take effect with
// no invalidation to get wrong. What is cached is the live carrier per
// profile, because a carrier owns a rotating session and building a second
// one for the same backend would mean two processes rotating one refresh
// secret against each other.
type Manager struct {
	own       ownDeviceReconciler
	dir       string
	dial      deviceclient.DialContextFunc
	selfID    func() string
	discovery singleflight.Group
	// lanDiscoveryOff answers every LAN scan with nearby.ErrIsolated instead
	// of sending multicast (DisableLANDiscovery).
	lanDiscoveryOff bool

	// changed is the one observer of set mutations (SetChanged).
	changed     func(SetChange)
	invalidated atomic.Pointer[func(string, error)]
	// labelGetter reads this installation's current name; label is the static
	// fallback for embedders. Platform describes this process, not a pairing.
	labelGetter func() (string, error)
	label       string
	platform    string
	// activationProbe is how often a pending pairing asks whether it was
	// confirmed (SetActivationProbe). Zero keeps deviceclient's interval.
	activationProbe time.Duration
	// pairingBound is what each pairing step asks for its bound when it
	// starts (SetPairingBound). Nil keeps each step's product bound.
	pairingBound func() (time.Duration, error)

	// The profile lock serializes replacement. Release mu before waiting on a
	// carrier fence. A fenced observation consumes already-resolved manager data.
	//
	// Every holder of a profile lock is bounded: it reads and writes local
	// files and nothing else. Nothing under it waits on a context or the
	// network; redemptions, route probes, rotations and activation waits run
	// with it released. That is why Remove, retireOwnProfile and
	// SetAgentAccess may wait for it without a context.
	// TestNothingUnderAProfileLockWaitsOnAContext enforces it.
	mu       sync.Mutex
	carriers map[string]*carrier
	// enrollments is the one pairing link being spent per computer
	// (enrollment). Remove cancels the one for the computer it forgets; an
	// introduction, Rename and RepairAddress wait for it (awaitEnrollment).
	enrollments map[string]*enrollment
	// verdicts holds, per computer whose last pairing it ended with its
	// verdict (endSession), the name that pairing gave it, until a pairing
	// replaces it or the end of its work takes it (TakeVerdict).
	verdicts map[string]string
	profiles *keyedlock.Registry
	// sharedFiles is this process's lock on each shared pairing file, keyed
	// by the file's lock name (computer_state.go).
	sharedFiles *keyedlock.Registry
	// buildCarrier builds a carrier over a client (newCarrier); a test
	// makes it fail.
	buildCarrier func(*deviceclient.Client, string) (*carrier, error)
	// releaseFault is joined to every transaction's error (transact); a test
	// sets it to stand for locks that fail to release after the transition
	// ran, which deviceclient's own tests inject at the release itself.
	releaseFault error
	// closed refuses new carriers once Close has begun, and renewals joins
	// the renewal, reachability-probe, device-name, and clock-watch
	// goroutines.
	closed               bool
	localProtocolVersion int
	renewals             workgroup.Group
	netWatchMu           sync.Mutex
	netWatchStop         func()
	// life ends when shutdown begins (BeginClose), with errShuttingDown as
	// its cause. Network waits the manager owns end with it: rotations
	// (deviceclient.WithLifetime), a redemption not yet sent, and the
	// lookups and syncs that run on it.
	life    context.Context
	endLife context.CancelCauseFunc
}

// ErrClosed answers a carrier asked for after Close.
var ErrClosed = errors.New("attachedbackends: manager is closed")

// Why a carrier left the manager: the verdict every connection it opened
// is closed with (carrier.leave), and what a call on one reads instead of
// a lost connection (pairingRefusal).
var (
	errPairingForgotten = fmt.Errorf("attachedbackends: the pairing was forgotten: %w", deviceclient.ErrNoSession)
	errPairingEnded     = fmt.Errorf("attachedbackends: the paired computer ended the pairing: %w", deviceclient.ErrSessionEnded)
	// ErrPairingReplaced answers a wait or call on a pairing that a later
	// pairing with the same computer replaced.
	ErrPairingReplaced = errors.New("attachedbackends: the pairing was replaced")
)

// New builds a manager over one device profile directory. The directory
// need not exist yet — it is created by the first pairing.
func New(dir, label, platform string) (*Manager, error) {
	if dir == "" {
		return nil, errors.New("attachedbackends: a device profile directory is required")
	}
	life, endLife := context.WithCancelCause(context.Background())
	return &Manager{dir: dir, label: label, platform: platform, carriers: map[string]*carrier{}, enrollments: map[string]*enrollment{},
		verdicts: map[string]string{}, profiles: keyedlock.New(), sharedFiles: keyedlock.New(), buildCarrier: newCarrier,
		life: life, endLife: endLife}, nil
}

// Attached implements transport.AttachedBackends.
//
// A profile whose file cannot be read is skipped by ListSessions rather
// than failing the listing, so one damaged profile never makes the other
// machines unreachable.
func (m *Manager) Attached() []transport.AttachedProfile {
	sessions, err := deviceclient.ListSessions(m.dir)
	if err != nil || len(sessions) == 0 {
		return nil
	}
	profiles := make([]transport.AttachedProfile, 0, len(sessions))
	for _, session := range sessions {
		profiles = append(profiles, transport.AttachedProfile{
			ID:        session.BackendID,
			BackendID: session.BackendID,
			Name:      session.DisplayName(),
			Nickname:  session.Nickname,
		})
	}
	return profiles
}

// Carrier implements transport.AttachedBackends. Nil is an ordinary
// answer: a page whose manifest is a moment stale asks for a backend that
// has just been removed, or a request that ended while the profile was
// being changed.
func (m *Manager) Carrier(ctx context.Context, id string) transport.BackendCarrier {
	held, err := m.carrier(ctx, id)
	if err != nil {
		return nil
	}
	// A typed nil returned through an interface is not nil, so the miss
	// has to be reported as an untyped one here.
	return held
}

// carrier resolves the live hop for one profile, building it on first use.
// It waits for a change to the profile in progress (an enrollment's save,
// a removal) only as long as ctx lasts.
func (m *Manager) carrier(ctx context.Context, id string) (*carrier, error) {
	unlock, err := m.profiles.LockCtx(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	m.mu.Lock()
	closed, held := m.closed, m.carriers[id]
	m.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	// The client is asked outside the manager mutex, which is a leaf
	// (computer_state.go). Every writer of id's cache entry holds the
	// profile lock held here, except Close, which empties the cache.
	if held != nil && !held.client.Retired() {
		return held, nil
	}
	if held != nil {
		m.mu.Lock()
		delete(m.carriers, id)
		m.mu.Unlock()
		held.leave(ErrPairingReplaced)
	}
	session, err := deviceclient.LoadSession(m.dir, id)
	if err != nil {
		return nil, err
	}
	client, err := deviceclient.Open(m.dir, session, m.clientOptions()...)
	if err != nil {
		return nil, err
	}
	built, err := m.buildCarrier(client, id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	m.wire(built, id)
	m.carriers[id] = built
	// A profile saved again since a verdict is a pairing that replaced the
	// one it ended.
	delete(m.verdicts, id)
	return built, nil
}

// wire attaches this manager's hooks to a freshly built carrier and starts
// its session renewal, which reports through those hooks. Caller holds m.mu
// and has checked m.closed, so Close cannot miss the renewal.
func (m *Manager) wire(built *carrier, id string) {
	built.peers.invalidated = func(err error) {
		if notify := m.invalidated.Load(); notify != nil {
			(*notify)(id, err)
		}
	}
	built.id = id
	built.wg = &m.renewals
	built.localProto = m.localProtocolLocked()
	built.life = m.life
	built.labelGetter, built.platform = m.localLabel, m.platform
	built.nameSyncChanged = func() { m.notifyChanged(SetChange{Action: SetDeviceNameSync, ID: id}) }
	built.onReachable = func() {
		m.notifyChanged(SetChange{Action: SetReachable, ID: id})
		m.WakeOwnDevices()
	}
	built.onEnded = func() { m.endSession(id, built) }
	built.startRenewal()
}

// BeginClose is the start of shutdown: it ends the network waits the
// manager owns, so a caller still running returns promptly, and leaves
// carriers and their cached connections to Close. It ends every rotation in
// flight except a legacy exchange already sent, cancels every
// introduction's enrollment, ends the steps of a pairing or introduction
// before its redemption, and keeps any redemption not yet sent from being
// sent. A person's pairing whose redemption has been sent finishes and is
// saved, bounded by the HTTP timeout (pairingByPerson). BeginClose is
// idempotent; Close calls it.
func (m *Manager) BeginClose() {
	m.endLife(errShuttingDown)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.enrollments {
		if e.purpose == introductionByPeer {
			m.cancelEnrollmentLocked(e, errShuttingDown)
		}
	}
}

// Close stops every carrier's session renewal and waits for it to end,
// after BeginClose. Later carrier requests fail with ErrClosed. Carriers
// already handed out keep their sessions; only the renewal stops. Close is
// idempotent.
func (m *Manager) Close() {
	m.BeginClose()
	m.netWatchMu.Lock()
	stopWatch := m.netWatchStop
	m.netWatchStop = nil
	m.mu.Lock()
	m.closed = true
	held := make([]*carrier, 0, len(m.carriers))
	for id, c := range m.carriers {
		held = append(held, c)
		delete(m.carriers, id)
	}
	m.mu.Unlock()
	if stopWatch != nil {
		stopWatch()
	}
	m.netWatchMu.Unlock()
	for _, c := range held {
		c.leave(ErrClosed)
	}
	m.renewals.Close()
	for _, c := range held {
		c.client.WaitRenewal()
	}
}

// TakeVerdict reports whether the last pairing this installation held with
// computer id ended by that computer's verdict and no pairing has been
// saved since. It reports that once per verdict, with the name that pairing
// gave the computer.
func (m *Manager) TakeVerdict(id string) (name string, ended bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name, ended = m.verdicts[id]
	delete(m.verdicts, id)
	return name, ended
}

// Attached is one attached machine as the desktop's own admin surface
// sees it. Richer than the manifest row, which a page needs only to open
// sockets with.
type Attached struct {
	// ID is this installation's name for the profile, and the id in every
	// carried route. Today it is the backend id — deviceclient files one
	// session per backend id — but the two are kept apart because one is
	// an address on this listener and the other is a machine's identity.
	ID string `json:"id"`
	// BackendID is what that machine called itself when this device
	// paired with it, and what a client keys its replica by.
	BackendID string `json:"backendId"`
	// Name is what to show: the owner's nickname, else the machine's own
	// name, else its address.
	Name string `json:"name"`
	// Nickname is what the owner typed, empty when they have not.
	Nickname string `json:"nickname,omitempty"`
	// Endpoint is the address this device pinned, in the spelling the
	// pairing link used.
	Endpoint string `json:"endpoint"`
	// LastReachedMs is when this machine last answered this process, Unix
	// milliseconds, zero for "not since this launch".
	//
	// Last-known and nothing more. Nothing here probes: waking every
	// attached laptop to answer one page load would make a boot as slow
	// as the slowest of them, and a page's own socket is the only current
	// answer anyway.
	LastReachedMs       int64  `json:"lastReachedMs,omitempty"`
	DeviceNameSyncError string `json:"deviceNameSyncError,omitempty"`
	OwnDeviceSyncError  string `json:"ownDeviceSyncError,omitempty"`
	// Routes is every address this device knows for the machine, the one
	// in use marked, each with its last check by this process. Last-known
	// like LastReachedMs: listing never checks; CheckRoutes does.
	Routes []deviceclient.RouteStatus `json:"routes"`
}

// List reads every attached machine.
func (m *Manager) List() ([]Attached, error) {
	sessions, err := deviceclient.ListSessions(m.dir)
	if err != nil {
		return nil, err
	}
	out := make([]Attached, 0, len(sessions))
	for _, session := range sessions {
		out = append(out, m.attached(session))
	}
	return out, nil
}

// Lookup reads one attached machine by id. The second result is false when
// nothing is paired under that id, an id no profile could be filed under
// included; a profile that exists but cannot be read is an error.
func (m *Manager) Lookup(id string) (Attached, bool, error) {
	session, err := deviceclient.LoadSession(m.dir, id)
	if err != nil {
		if errors.Is(err, deviceclient.ErrNoSession) || errors.Is(err, deviceclient.ErrInvalidBackendID) {
			return Attached{}, false, nil
		}
		return Attached{}, false, err
	}
	return m.attached(session), true, nil
}

// attached is one session as the app reads it, with the live hop's
// reachability when one has been built.
func (m *Manager) attached(session deviceclient.Session) Attached {
	row := Attached{
		ID:        session.BackendID,
		BackendID: session.BackendID,
		Name:      session.DisplayName(),
		Nickname:  session.Nickname,
		Endpoint:  session.Endpoint,
	}
	m.mu.Lock()
	held, ok := m.carriers[session.BackendID]
	if ok {
		row.LastReachedMs = held.lastReachedMs.Load()
		row.DeviceNameSyncError = held.nameError()
		row.OwnDeviceSyncError = held.ownError()
	}
	m.mu.Unlock()
	// The client is asked outside the manager mutex, a leaf
	// (computer_state.go). A retired one is a replaced pairing whose
	// routes are not this session's.
	if ok && !held.client.Retired() {
		row.Routes = held.client.RouteStatuses()
	} else {
		row.Routes = deviceclient.SessionRouteStatuses(session)
	}
	return row
}

// Attachment is what an attach attempt answers immediately: the pairing
// is real and the credential is stored, and it admits NOTHING until the
// owner of that machine matches VerificationNumber on their own screen.
type Attachment struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Endpoint           string `json:"endpoint"`
	VerificationNumber string `json:"verificationNumber"`
	// SessionID names the session this attempt stored. Await and Abandon
	// act on it alone, never on a later pairing with the same computer.
	// It stays in the process.
	SessionID string `json:"-"`
}

// Add spends a pairing link and returns as soon as the far side has
// issued a credential — which is BEFORE that credential admits anything.
//
// It deliberately does not wait for the confirmation. Waiting is
// `deviceclient.Client.AwaitActivation`, whose window is ten minutes,
// and an RPC that blocked for it would exceed every timeout on the wire
// between here and the page. So the two halves are split: this call
// answers the number a person has to compare, and Await runs the wait on
// its own and reports the outcome as an event.
//
// The redemption is an enrollment (enroll): it runs detached from ctx,
// Forget cancels it, and a second pairing with the same computer is refused
// while it is in flight. The steps before it spend nothing and also end
// when shutdown begins.
func (m *Manager) Add(ctx context.Context, pairingLink string) (Attachment, error) {
	return m.add(ctx, pairingLink, false)
}

// AddUnpaired is Add for a computer this one holds no pairing with yet. A
// stored pairing, working or pending, is never replaced: the call answers
// ErrAlreadyConnected before the link is spent. A setup that pairs whatever
// computer an invitation names (SSH setup) uses it, so a redundant setup
// cannot put a pending pairing in place of a working one.
func (m *Manager) AddUnpaired(ctx context.Context, pairingLink string) (Attachment, error) {
	return m.add(ctx, pairingLink, true)
}

func (m *Manager) add(ctx context.Context, pairingLink string, unpairedOnly bool) (Attachment, error) {
	ctx, stop := m.untilShutdown(ctx)
	defer stop()
	link, err := deviceclient.DecodeLink(pairingLink)
	comparison := ""
	addressPairing := err != nil && !strings.Contains(pairingLink, "#")
	if addressPairing {
		label, nameErr := m.localLabel()
		if nameErr != nil {
			return Attachment{}, nameErr
		}
		hc, clientErr := m.nearbyClient()
		if clientErr != nil {
			return Attachment{}, clientErr
		}
		defer hc.CloseIdleConnections()
		// Public metadata may refuse redundant setup, never authorize it.
		// Check before occupying the other computer's pairing window, and
		// check again after the sealed exchange (admitEnrollment).
		if info, inspectErr := inspectComputer(ctx, hc, pairingLink); inspectErr == nil {
			if m.selfID != nil && info.BackendID == m.selfID() {
				return Attachment{}, errors.New("this is the computer you are already using")
			}
			if _, savedErr := deviceclient.LoadSession(m.dir, info.BackendID); savedErr == nil {
				return Attachment{}, ErrAlreadyConnected
			}
		}
		invite, number, exchangeErr := pairbootstrap.Exchange(ctx, hc, pairingLink, label, m.platform)
		if exchangeErr != nil {
			return Attachment{}, waitForAddressConnect(exchangeErr)
		}
		link, err = deviceclient.DecodeLink(invite.URL)
		comparison = number
	}
	if err != nil {
		return Attachment{}, err
	}
	if m.selfID != nil && link.BackendID == m.selfID() {
		return Attachment{}, errors.New("this is the computer you are already using")
	}
	// The exchange's invitation is not kept, and the window that sealed it
	// admits no other requester, so a redemption of it that the computer
	// gave no verdict on pairs again only through a new window.
	retry := ""
	if addressPairing {
		retry = pairbootstrap.RestartHint
	}
	attachment, _, err := m.enroll(ctx, link, pairingByPerson, addressPairing || unpairedOnly, retry)
	if err != nil && attachment.ID == "" {
		if addressPairing {
			err = waitForAddressConnect(err)
		}
		return Attachment{}, err
	}
	if err != nil {
		// Saved, so the attachment finishes the operation; a lock really stuck fails this computer's next transition at its lock wait.
		log.Printf("attachedbackends: the pairing with %s is saved and its locks did not release: %v", attachment.ID, err)
	}
	if comparison != "" {
		attachment.VerificationNumber = comparison
	}
	return attachment, nil
}

// addressConnectRequests is how many requests one connect by address (Add)
// makes on the other computer's per-peer auth budget, which every /auth
// route spends from one table (transport authRateLimit): the preflight
// Info, Begin, Reveal, and the redemption.
//
// A limited answer's Retry-After is that budget's time to refill one
// request (transport rateLimiter.retryAfter), and a refused request spends
// nothing. So after addressConnectRequests times that wait, the budget holds
// a whole connect: at authRateLimit's 1 request per second, Retry-After is
// 1 second and the wait is 4 seconds, for Info, Begin, Reveal, and the
// redemption. The activation check after it (deviceclient.AwaitActivation)
// asks again on its own every 3 seconds.
const addressConnectRequests = 4

// waitForAddressConnect makes the wait of a connect by address that a
// computer limited long enough for the next connect, which makes every
// request of the sequence again.
func waitForAddressConnect(err error) error {
	var limited *authlimit.RateLimited
	if errors.As(err, &limited) {
		limited.RetryAfter *= addressConnectRequests
	}
	return err
}

// untilShutdown is ctx, ended also when shutdown begins (BeginClose), for
// a caller's network work that spends nothing.
func (m *Manager) untilShutdown(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(m.life, func() { cancel(errShuttingDown) })
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

// Await blocks until the owner of the far machine confirms the number,
// refuses it, or lets the window close. Its caller is a goroutine, not an
// RPC. It waits for the pairing that stored sessionID: one another pairing
// with the same computer replaced answers ErrPairingReplaced.
func (m *Manager) Await(ctx context.Context, id, sessionID string) error {
	held, err := m.carrier(ctx, id)
	if err != nil {
		return err
	}
	if held.client.Session().SessionID != sessionID {
		return ErrPairingReplaced
	}
	if err := held.client.AwaitActivation(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	current := m.carriers[id] == held
	m.mu.Unlock()
	if !current {
		return deviceclient.ErrSessionEnded
	}
	held.reached()
	return nil
}

// Rename sets the owner's own label for one machine, or clears it when
// the nickname is empty.
//
// Written through the live client rather than straight to the file,
// because a rotation is replacing that same file whenever the credential
// comes due — and a rename that raced one would either lose the nickname
// or roll the credential back. A rename during a pairing or introduction
// with the computer waits for it (awaitEnrollment) and applies to the
// pairing it leaves, since a person's re-pairing clears the stored nickname
// (commitEnrollment). That wait ends when shutdown begins.
func (m *Manager) Rename(id, nickname string) error {
	if _, err := m.awaitEnrollment(m.life, id); err != nil {
		return err
	}
	held, err := m.carrier(m.life, id)
	if err != nil {
		return err
	}
	if err := held.client.SetNickname(context.WithoutCancel(m.life), nickname); err != nil {
		return err
	}
	m.notifyChanged(SetChange{Action: SetRenamed, ID: id, Nickname: nickname})
	return nil
}

// RepairAddress adds a verified replacement address to an
// existing pairing. The live client owns the profile write and route change.
// A repair during a pairing or introduction with the computer waits for it,
// as Rename does; that wait also ends with ctx.
func (m *Manager) RepairAddress(ctx context.Context, id, endpoint string) (string, error) {
	wait, stop := m.untilShutdown(ctx)
	_, err := m.awaitEnrollment(wait, id)
	stop()
	if err != nil {
		return "", err
	}
	held, err := m.carrier(ctx, id)
	if err != nil {
		return "", err
	}
	route, err := held.client.RepairAddress(ctx, endpoint)
	if err == nil {
		held.invalidateProtocolVerdict()
		held.markReachable()
	}
	return route.Endpoint, err
}

// OpenViewerPreview uses the carrier for this computer only. A replacement
// pairing cannot inherit a preview opened through its predecessor.
func (m *Manager) OpenViewerPreview(ctx context.Context, id string, target *url.URL) (*url.URL, func(), error) {
	held, err := m.carrier(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	route, err := held.client.PreviewTransport(target)
	if err != nil {
		return nil, nil, err
	}
	return transport.OpenViewerPreview(ctx, target, route, func() bool { return m.life.Err() == nil && !held.client.Retired() })
}

// CheckRoutes verifies every known address of one machine without a
// credential and answers each one's outcome. It changes no pairing, saved
// address or address in use. A machine offline with an address that
// answered is probed at once, so it reconnects without waiting out the
// prober's backoff.
func (m *Manager) CheckRoutes(ctx context.Context, id string) ([]deviceclient.RouteStatus, error) {
	ctx, stop := m.untilShutdown(ctx)
	defer stop()
	held, err := m.carrier(ctx, id)
	if err != nil {
		return nil, err
	}
	routes, err := held.client.CheckRoutes(ctx)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(routes, func(route deviceclient.RouteStatus) bool { return route.Outcome == deviceclient.RouteReachable }) {
		held.signalProbe(probeSignalWakeNetwork)
	}
	return routes, nil
}

// carrier is one attached machine's live hop.
type carrier struct {
	id              string
	wg              *workgroup.Group
	life            context.Context
	labelGetter     func() (string, error)
	platform        string
	nameSync        atomic.Bool
	nameSyncChanged func()
	// onEnded is the manager's verdict path (endSession), fired once per
	// carrier by ended below.
	onReachable   func()
	onEnded       func()
	nameErrorMu   sync.Mutex
	nameSyncError string
	ownSyncError  string
	client        *deviceclient.Client
	proxy         *backendproxy.Carrier

	// reachMu guards reachability state, protocol compatibility verdict,
	// the renewal goroutine, and the single per-carrier reachability prober
	// so transitions and Close never race.
	reachMu          sync.Mutex
	localProto       int
	peerProtoVerdict transport.ProtocolCompatibility
	peerProtoVersion int
	peerProtoRelease string
	protoProbeAt     time.Time
	protoProbeDelay  time.Duration
	left             bool
	unreachable      bool
	unreachableErr   error
	reachableAt      time.Time
	lastProbeAt      time.Time
	probeDelay       time.Duration
	probeWindowUntil time.Time
	renewalRunning   bool
	stopRenewal      context.CancelFunc
	probing          bool
	probeGen         uint64
	stopProbe        context.CancelFunc
	probeCh          chan struct{}
	pendingSignal    probeSignal

	// peers is every connection this carrier opened that is still open
	// (openRPC), so none outlives the pairing it was opened under.
	peers peerConns

	// leaveCh closes once when this carrier leaves (pairing removed, revoked,
	// or replaced), letting long-lived peer streams tear down immediately.
	leaveOnce sync.Once
	leaveCh   chan struct{}

	// lastReachedMs is when this machine last answered, Unix
	// milliseconds. One atomic, written where an answer arrives and read
	// by the admin listing. Not a read model: nothing is derived from it
	// and nothing waits on it.
	lastReachedMs atomic.Int64
}

func newCarrier(client *deviceclient.Client, name string) (*carrier, error) {
	wsURL, err := client.WebSocketURL()
	if err != nil {
		return nil, err
	}
	built := &carrier{
		id:          name,
		client:      client,
		stopRenewal: func() {},
		stopProbe:   func() {},
		probeCh:     make(chan struct{}, 1),
		leaveCh:     make(chan struct{}),
	}
	proxy, err := backendproxy.New(backendproxy.Config{
		WSURL:  wsURL,
		Paired: client,
		// The page reaches this machine's attachment bytes under a
		// per-backend subtree of this listener. That prefix is local
		// addressing and is stripped before the request crosses.
		TransferPrefix: transport.AttachedTransferPrefix + name,
		Name:           name,
		OnUpgrade:      built.reached,
	})
	if err != nil {
		return nil, err
	}
	built.proxy = proxy
	return built, nil
}

func (c *carrier) startRenewal() {
	c.reachMu.Lock()
	c.startRenewalLocked()
	c.reachMu.Unlock()
}

// startRenewalLocked launches keepRenewed while the carrier is live and
// reachable. Caller holds c.reachMu.
func (c *carrier) startRenewalLocked() {
	if c.renewalRunning || c.unreachable || c.left || c.wg == nil {
		return
	}
	ctx, cancel := context.WithCancel(c.life)
	if !c.wg.Go(func() {
		defer cancel()
		c.keepRenewed(ctx, c.id)
	}) {
		cancel()
		return
	}
	c.renewalRunning = true
	c.stopRenewal = cancel
}

// keepRenewed rotates the session before each access window closes for
// as long as this carrier is held and reachable. The page's sockets ride one
// session for hours, and the far side judges every call on that session's
// current window; a rotation only at dial time left them refused for age
// between the window closing and the next dial. A transport-level failure
// marks the carrier unreachable and parks renewal until reachability returns;
// a verdict from the far side takes the same path a refused manifest does.
func (c *carrier) keepRenewed(ctx context.Context, id string) {
	err := c.client.KeepRenewed(ctx, func(err error) {
		if c.life != nil && c.life.Err() != nil {
			return
		}
		if deviceclient.IsUnreachable(err) {
			c.markUnreachable(err)
			return
		}
		log.Printf("attachedbackends: renew the session with %s: %v", id, err)
	})
	if ctx.Err() != nil || (c.life != nil && c.life.Err() != nil) || c.ended(err) {
		return
	}
	log.Printf("attachedbackends: session renewal with %s stopped: %v", id, err)
}

// leave stops what a carrier runs on its own once the manager drops it:
// its session renewal, reachability prober, and every connection it opened,
// idle or in use. A call on one fails with verdict, the reason the carrier
// left.
func (c *carrier) leave(verdict error) {
	c.reachMu.Lock()
	c.left = true
	stopRenewal := c.stopRenewal
	stopProbe := c.stopProbe
	c.stopRenewal = func() {}
	c.stopProbe = func() {}
	c.renewalRunning = false
	c.probing = false
	c.probeGen++
	c.reachMu.Unlock()
	if stopRenewal != nil {
		stopRenewal()
	}
	if stopProbe != nil {
		stopProbe()
	}
	c.leaveOnce.Do(func() {
		if c.leaveCh != nil {
			close(c.leaveCh)
		}
	})
	c.peers.close(verdict)
}

func (c *carrier) reached() {
	c.lastReachedMs.Store(time.Now().UnixMilli())
	c.markReachable()
}

// SetPeerInvalidationObserver receives carrier and launch changes outside the connection lock.
func (m *Manager) SetPeerInvalidationObserver(f func(string, error)) {
	if f == nil {
		m.invalidated.Store(nil)
		return
	}
	m.invalidated.Store(&f)
}

// ended reports a typed verdict that this pairing is finished and hands it
// to the manager. deviceclient retires the owner on every such verdict; an
// ErrSessionEnded from a session that merely cannot rotate leaves the owner
// live, and stays the transient answer it always was.
func (c *carrier) ended(err error) bool {
	if !errors.Is(err, deviceclient.ErrSessionEnded) && !errors.Is(err, deviceclient.ErrNoSession) || !c.client.Retired() {
		return false
	}
	if c.onEnded != nil {
		c.onEnded()
	}
	return true
}

// credentialRefused is the set the SPA and the --connect stub treat as a
// verdict on a credential rather than an outage
// (frontend/src/lib/transport/bootstrap.ts CREDENTIAL_REFUSED_STATUSES).
func credentialRefused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
}

// Manifest asks the far machine what it says about itself.
//
// The far side's answer is decoded here and narrowed to the closed list
// transport.AttachedManifest declares, so a field that machine adds later
// cannot start answering for this page by arriving in a JSON body.
func (c *carrier) Manifest(ctx context.Context) (transport.AttachedManifest, error) {
	if !transport.ForceProbe(ctx) {
		if cause, down := c.unreachableError(); down {
			c.nudgeProbeFromPassiveDemand()
			return transport.AttachedManifest{}, errCachedUnreachable(c.client.Session(), cause)
		}
	}
	status, body, err := c.proxy.FetchBootstrap(ctx)
	if err == nil && credentialRefused(status) {
		// The browser's rule (bootstrap.ts): one renewal, one retry. A
		// refused manifest alone is ambiguous — an aged credential and a
		// revoked session answer the same 404 — and the rotation is what
		// tells them apart: a live session rotates and the retry serves,
		// a dead one refuses the rotation, which is the verdict.
		if err = c.client.Renew(ctx); err == nil {
			status, body, err = c.proxy.FetchBootstrap(ctx)
		}
	}
	if err != nil {
		if c.ended(err) {
			return transport.AttachedManifest{}, fmt.Errorf("%w: %w", transport.ErrAttachedSessionEnded, err)
		}
		if ctx.Err() == nil && (errors.Is(err, backendproxy.ErrUpstreamUnreachable) || deviceclient.IsUnreachable(err)) {
			c.markUnreachable(err)
			if transport.ForceProbe(ctx) {
				c.resetProber()
			}
		}
		return transport.AttachedManifest{}, err
	}
	if progress, ok := startupprogress.Parse(status, body); ok {
		c.reached()
		return transport.AttachedManifest{}, &transport.BackendStartingError{Progress: progress}
	}
	if status != http.StatusOK {
		// Every other non-200 is one answer here: not reachable right
		// now. A pairing still awaiting confirmation lands here too — its
		// rotation is read-only and answers no verdict yet.
		return transport.AttachedManifest{}, fmt.Errorf(
			"attachedbackends: %s answered its manifest with %d", c.proxy.BootstrapURL(), status)
	}
	var manifest struct {
		BackendID         string `json:"backendId"`
		ReplicaGeneration string `json:"replicaGeneration"`
		BackendName       string `json:"backendName"`
		LaunchID          string `json:"launchId"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return transport.AttachedManifest{}, fmt.Errorf("attachedbackends: decode the manifest: %w", err)
	}
	c.reached()
	return transport.AttachedManifest{
		SessionScopes:     c.client.Session().Scopes,
		BackendID:         manifest.BackendID,
		ReplicaGeneration: manifest.ReplicaGeneration,
		BackendName:       manifest.BackendName,
		LaunchID:          manifest.LaunchID,
	}, nil
}

func (c *carrier) CarryUpgrade(w http.ResponseWriter, r *http.Request) {
	c.invalidateProtocolVerdict()
	c.syncDeviceName()
	c.proxy.CarryUpgrade(w, r)
}

func (c *carrier) CarryTransfer(w http.ResponseWriter, r *http.Request) {
	if err := c.checkProtocolBeforeDial(r.Context()); err != nil {
		if mismatch, ok := transport.AsProtocolMismatch(err); ok {
			writeProtocolMismatchHTTP(w, mismatch)
			return
		}
	}
	c.proxy.CarryTransfer(w, r)
}

// SetLabelGetter wires the installation identity before serving requests.
func (m *Manager) SetLabelGetter(get func() (string, error)) { m.labelGetter = get }

// SetActivationProbe sets the pending-pairing confirmation poll before
// serving requests. Only an isolated test boot calls it
// (deviceclient.WithProbeInterval).
func (m *Manager) SetActivationProbe(interval time.Duration) { m.activationProbe = interval }

// SetPairingBound sets, before serving requests, what each pairing step
// this manager takes with another computer asks for its bound when it
// starts: spending an invitation (deviceclient.WithRedemptionBound), a
// nearby-pairing exchange (pairbootstrap.NewHTTPClient) and one peer's
// part of an own-device pass, which pairs its introductions
// (ownPeerTimeout). An error or a non-positive answer fails that step with
// it. Nil keeps each product bound, and nothing after a pairing (renewal,
// socket tickets) is affected. Only a test calls it, with the time its run
// has left (testutil.StepBudget): the computers it pairs with run in its
// process, where a crowded machine can hold a step past its product bound.
func (m *Manager) SetPairingBound(bound func() (time.Duration, error)) { m.pairingBound = bound }

// stepBound is the bound of a pairing step that starts now: product, or
// what SetPairingBound's function answers.
func (m *Manager) stepBound(product time.Duration) (time.Duration, error) {
	if m.pairingBound == nil {
		return product, nil
	}
	bound, err := m.pairingBound()
	if err != nil {
		return 0, fmt.Errorf("attachedbackends: this pairing step has no bound: %w", err)
	}
	if bound <= 0 {
		return 0, fmt.Errorf("attachedbackends: this pairing step's bound %v is not positive", bound)
	}
	return bound, nil
}

// nearbyClient is the client of a nearby-pairing exchange that starts now.
func (m *Manager) nearbyClient() (*http.Client, error) {
	bound, err := m.stepBound(0) // Zero is pairbootstrap's own bound.
	if err != nil {
		return nil, err
	}
	return pairbootstrap.NewHTTPClient(m.dial, bound)
}

func (m *Manager) clientOptions() []deviceclient.Option {
	return []deviceclient.Option{deviceclient.WithDialContext(m.dial), deviceclient.WithProbeInterval(m.activationProbe), deviceclient.WithLifetime(m.life)}
}
func (m *Manager) localLabel() (string, error) {
	if m.labelGetter != nil {
		return m.labelGetter()
	}
	return m.label, nil
}
