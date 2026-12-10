package sshsetup

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/secret"
	"agent-overflow/internal/workgroup"
)

// Setup states.
const (
	StateConnecting   = "connecting"
	StateVerification = "verification"
	StateConfirming   = "confirming"
	StateConnected    = "connected"
	StateError        = "error"
	StateCanceled     = "canceled"
)

// Steps a connecting setup reports.
const (
	StepChecking  = "checking"
	StepInstall   = "installing"
	StepLinger    = "linger"
	StepService   = "starting"
	StepTailnet   = "tailnet"
	StepSignIn    = "tailnet-sign-in"
	StepPairing   = "pairing"
	StepConfirmed = "activating"
)

// Status is one setup as the dialog polls it. It never carries the
// invitation; the verification number appears only while a person must
// compare it themselves.
type Status struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Target string `json:"target"`
	Step   string `json:"step,omitempty"`
	// VerificationNumber is set in the verification state, which a setup
	// enters only when the redemption endpoint is not authenticated.
	VerificationNumber string `json:"verificationNumber,omitempty"`
	// SignInURL is the remote tailnet node's sign-in link while setup waits
	// for the owner to approve it.
	SignInURL string `json:"signInUrl,omitempty"`
	// ComputerID names the attached computer once it is connected.
	ComputerID string `json:"computerId,omitempty"`
	// Binary is the remote executable this setup ran, in the form a later
	// Start over SSH names it: the installed ~/.local/bin/agent-overflow
	// after an install, else the request's.
	Binary  string   `json:"binary,omitempty"`
	Notices []string `json:"notices,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// Attachment is a redeemed invitation waiting for its confirmation.
// SessionID names this redemption's session, so waiting on and abandoning it
// never touch a later pairing with the same computer.
type Attachment struct {
	ID                 string
	Name               string
	VerificationNumber string
	SessionID          string
}

// Abandoned is what Attacher.Abandon did with an attachment.
type Abandoned int

const (
	// AbandonKept: the far computer confirmed it, still awaits its owner's
	// confirmation, or did not answer, so it stays.
	AbandonKept Abandoned = iota
	// AbandonRemoved: the far computer says it is gone; it was forgotten.
	AbandonRemoved
	// AbandonReplaced: a later pairing replaced it; nothing was touched.
	AbandonReplaced
)

// ErrAlreadyConnected is Attach's answer for a computer this one already
// holds a pairing with: setup never replaces it.
var ErrAlreadyConnected = errors.New("already connected")

// Attacher is this computer's pairing owner. Attach spends the invitation,
// refusing with ErrAlreadyConnected a computer already paired; Await returns
// once the far computer confirms that attachment and it is active; Abandon
// forgets that attachment only once the far computer says it is gone.
type Attacher interface {
	Attach(ctx context.Context, invitation string) (Attachment, error)
	Await(ctx context.Context, attachment Attachment) error
	Abandon(ctx context.Context, attachment Attachment) (Abandoned, error)
}

// Release fetches the verified headless Linux amd64 artifact on this
// computer, from this computer's release feed.
type Release interface {
	// Version names the release Fetch installs, or says why none can be.
	Version(ctx context.Context) (string, error)
	// Fetch writes the verified artifact and returns its sha256 in hex.
	Fetch(ctx context.Context, version string, dst io.Writer) (string, error)
}

// Deps are the capabilities a Manager drives.
type Deps struct {
	Runner   Runner
	Attacher Attacher
	// Release may be nil, in which case setup never installs a binary.
	Release Release
}

const (
	maxSessions    = 4
	setupLifetime  = 10 * time.Minute
	settledRetain  = 15 * time.Minute
	artifactLimit  = 512 << 20
	remoteStepTime = 2 * time.Minute
)

type session struct {
	status  Status
	cancel  context.CancelFunc
	input   *io.PipeWriter
	touched time.Time
	// number is the verified comparison number the remote is waiting for.
	number string
	// attached is the attachment this setup redeemed; dispatched is set once
	// the number is on its way to the remote, after which the attachment is
	// the far computer's to accept and is never forgotten here.
	attached   Attachment
	dispatched bool
}

// Manager runs SSH setups. Every goroutine it starts is a member of work,
// which Close joins.
type Manager struct {
	mu       sync.Mutex
	deps     Deps
	sessions map[string]*session
	life     context.Context
	stop     context.CancelFunc
	work     workgroup.Group
	// signInPoll is how often setup rereads a tailnet waiting for sign-in.
	signInPoll time.Duration
	// consoleGrace bounds how long a pairing console told to stop may take
	// to withdraw its invitation before its SSH process is stopped.
	consoleGrace time.Duration
}

// New returns a manager whose setups end with life or Close. A nil Runner or
// Attacher makes every setup refuse.
func New(life context.Context, deps Deps) *Manager {
	life, stop := context.WithCancel(life)
	return &Manager{deps: deps, sessions: make(map[string]*session), life: life, stop: stop, signInPoll: 3 * time.Second, consoleGrace: 5 * time.Second}
}

// Probe checks a host without changing it.
func (m *Manager) Probe(ctx context.Context, request Request) (Probe, error) {
	binary, err := validate(request)
	if err != nil {
		return Probe{}, err
	}
	leave, err := m.enter()
	if err != nil {
		return Probe{}, err
	}
	defer leave()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(m.life, cancel)
	defer stop()
	probe, err := runProbe(ctx, m.deps.Runner, request.Target, binary)
	if err != nil {
		return Probe{}, err
	}
	m.offerInstall(ctx, &probe)
	return probe, nil
}

func (m *Manager) offerInstall(ctx context.Context, probe *Probe) {
	if probe.Executable == ExecutableLoaderError && probe.OS == "linux" {
		// Usually the desktop build on a computer without its libraries.
		probe.Install.Manual = fmt.Sprintf("Install the headless build on %s by running this there, then check again: %s", probe.Target, InstallCommand)
		return
	}
	if probe.Executable == ExecutableUnsupportedCLI && probe.OS == "linux" && !probe.WSL {
		probe.Install.Manual = updateInstructions(probe.Target)
		return
	}
	if probe.Executable != ExecutableMissing {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, ReleaseCheckTimeout)
	defer cancel()
	if !probe.installable() || m.deps.Release == nil {
		probe.Install.Manual = manualInstall(*probe)
		return
	}
	version, err := m.deps.Release.Version(ctx)
	if err != nil {
		probe.Install.Manual = sentence(secret.ScrubText(err.Error())) + " " + manualInstall(*probe)
		return
	}
	probe.Install.Version = version
}

func (m *Manager) enter() (func(), error) {
	if m.deps.Runner == nil || m.deps.Attacher == nil {
		return nil, errors.New("SSH setup is unavailable")
	}
	leave, ok := m.work.Enter()
	if !ok {
		return nil, errors.New("SSH setup is closed")
	}
	return leave, nil
}

// Start wakes an already-installed service. It does not enroll a device or
// keep an SSH session open once the service manager accepts the request.
func (m *Manager) Start(ctx context.Context, request Request) error {
	binary, err := validate(request)
	if err != nil {
		return err
	}
	leave, err := m.enter()
	if err != nil {
		return err
	}
	defer leave()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.life, cancel)
	defer stop()
	diagnostic := procutil.NewTailBuffer(4096)
	if err := m.deps.Runner.Run(ctx, request.Target, cliCommand(binary, "service", "start"), nil, io.Discard, diagnostic); err != nil {
		return commandError("start the remote service", diagnostic, err)
	}
	return nil
}

// Begin starts setting up and connecting a host. The person's consent to
// connect with full own-device access is the call itself.
func (m *Manager) Begin(request Request) (Status, error) {
	binary, err := validate(request)
	if err != nil {
		return Status{}, err
	}
	leave, err := m.enter()
	if err != nil {
		return Status{}, err
	}
	defer leave()
	m.mu.Lock()
	defer m.mu.Unlock()
	var oldest string
	for id, held := range m.sessions {
		if !settled(held.status.State) {
			continue
		}
		if time.Since(held.touched) > settledRetain {
			delete(m.sessions, id)
		} else if oldest == "" || held.touched.Before(m.sessions[oldest].touched) {
			oldest = id
		}
	}
	if len(m.sessions) >= maxSessions && oldest != "" {
		delete(m.sessions, oldest)
	}
	if len(m.sessions) >= maxSessions {
		return Status{}, errors.New("finish an existing SSH setup first")
	}
	ctx, cancel := context.WithTimeout(m.life, setupLifetime)
	input, writer := io.Pipe()
	held := &session{
		status: Status{ID: rand.Text(), State: StateConnecting, Target: request.Target, Step: StepChecking, Binary: requestBinary(request)},
		cancel: cancel, input: writer, touched: time.Now(),
	}
	if !m.work.Go(func() { m.run(ctx, request, binary, held, input) }) {
		cancel()
		return Status{}, errors.New("SSH setup is closed")
	}
	m.sessions[held.status.ID] = held
	return held.status, nil
}

func settled(state string) bool {
	return state == StateConnected || state == StateError || state == StateCanceled
}

// Get reads one setup's status.
func (m *Manager) Get(id string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	held := m.sessions[id]
	if held == nil {
		return Status{}, errors.New("SSH setup no longer exists")
	}
	status := held.status
	status.Notices = append([]string(nil), held.status.Notices...)
	return status, nil
}

// Confirm sends the verification number this setup compared to the remote
// console, after the person compared it on both screens. It returns once the
// number is on its way; the setup is connected only when the remote reports
// the pairing confirmed and this computer's attachment is active.
func (m *Manager) Confirm(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	held := m.sessions[id]
	if held == nil || held.status.State != StateVerification || held.number == "" {
		return errors.New("SSH setup is not waiting for confirmation")
	}
	m.dispatchLocked(held)
	return nil
}

// dispatchLocked writes the verified number to the remote console. From here
// the pairing is the far computer's to accept, so nothing here retires it.
func (m *Manager) dispatchLocked(held *session) {
	held.dispatched = true
	held.status.State = StateConfirming
	held.status.Step = StepConfirmed
	held.status.VerificationNumber = ""
	held.touched = time.Now()
	input, number := held.input, held.number
	// A write the remote never reads ends when the setup closes its pipe.
	m.work.Go(func() { _, _ = io.WriteString(input, number+"\n") })
}

// Cancel ends a setup that has not sent its confirmation, and retires the
// attachment it redeemed. A setup whose confirmation was sent keeps running:
// the far computer may already hold the pairing, and the setup's own end
// reports how it went.
func (m *Manager) Cancel(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	held := m.sessions[id]
	if held == nil || held.dispatched || settled(held.status.State) {
		return
	}
	held.status = Status{ID: id, State: StateCanceled, Target: held.status.Target}
	m.stopLocked(held)
}

// stopLocked ends a setup. A pairing console holding a redeemed invitation
// is stopped by closing its stdin, which makes it withdraw the invitation
// on the far computer before it exits, so the abandon that follows finds
// the pairing gone there; its process is stopped only if it outlives
// consoleGrace. Anything else stops at once.
func (m *Manager) stopLocked(held *session) {
	_ = held.input.Close()
	if held.attached.ID == "" {
		held.cancel()
		return
	}
	time.AfterFunc(m.consoleGrace, held.cancel)
}

// Close ends every setup and joins their goroutines.
func (m *Manager) Close() {
	m.work.Stop()
	m.stop()
	m.mu.Lock()
	for _, held := range m.sessions {
		_ = held.input.Close()
	}
	m.mu.Unlock()
	m.work.Wait()
	m.mu.Lock()
	m.sessions = make(map[string]*session)
	m.mu.Unlock()
}

func (m *Manager) update(held *session, change func(*Status)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[held.status.ID] != held || settled(held.status.State) {
		return false
	}
	change(&held.status)
	held.touched = time.Now()
	return true
}

func (m *Manager) step(held *session, step string) {
	m.update(held, func(status *Status) { status.Step = step })
}

func (m *Manager) notice(held *session, text string) {
	m.update(held, func(status *Status) { status.Notices = append(status.Notices, text) })
}

func (m *Manager) run(ctx context.Context, request Request, binary remoteBinary, held *session, input *io.PipeReader) {
	defer held.cancel()
	defer closeConsoleInput(input, "reader")
	defer closeConsoleInput(held.input, "writer")
	err := m.setup(ctx, request, binary, held, input)
	m.mu.Lock()
	attached, dispatched := held.attached, held.dispatched
	m.mu.Unlock()
	if err == nil {
		return
	}
	m.update(held, func(status *Status) {
		status.State = StateError
		status.Step = ""
		status.VerificationNumber = ""
		status.SignInURL = ""
		status.Error = secret.ScrubText(err.Error())
	})
	if attached.ID == "" || dispatched {
		return
	}
	// On the manager's lifetime: this setup's own context has ended. The
	// console has exited by now, having withdrawn its invitation there when
	// it could; the owner forgets the pairing only once the far computer
	// says it is gone.
	outcome, abandonErr := m.deps.Attacher.Abandon(m.life, attached)
	var notice string
	switch {
	case abandonErr != nil:
		notice = "The unconfirmed pairing could not be removed: " + secret.ScrubText(abandonErr.Error())
	case outcome == AbandonKept:
		notice = fmt.Sprintf("%s may have confirmed the pairing already, so it was kept. If it appears under Connected computers, it finished there.", request.Target)
	}
	if notice != "" {
		m.mu.Lock()
		held.status.Notices = append(held.status.Notices, notice)
		m.mu.Unlock()
	}
}

// setup prepares the host and pairs it. Each step acts only on what the probe
// found, so a repeated setup of a ready host goes straight to pairing.
// closeConsoleInput closes one end of a console's stdin pipe. The goroutine
// that owns it has no caller to return to.
func closeConsoleInput(end io.Closer, which string) {
	if err := end.Close(); err != nil {
		log.Printf("sshsetup: close console input %s: %v", which, err)
	}
}

func (m *Manager) setup(ctx context.Context, request Request, binary remoteBinary, held *session, input *io.PipeReader) error {
	target := request.Target
	probe, err := runProbe(ctx, m.deps.Runner, target, binary)
	if err != nil {
		return err
	}
	if probe.Executable == ExecutableMissing && request.InstallBinary {
		if !probe.installable() || m.deps.Release == nil {
			return errors.New(manualInstall(probe))
		}
		m.step(held, StepInstall)
		if err := m.install(ctx, target); err != nil {
			return err
		}
		binary = installedRemoteBinary
		m.update(held, func(status *Status) { status.Binary = "~/" + installedBinary })
		if probe, err = runProbe(ctx, m.deps.Runner, target, binary); err != nil {
			return err
		}
	}
	if err := executableProblem(probe); err != nil {
		return err
	}
	if request.EnableLinger && probe.OS == "linux" && probe.Linger != LingerEnabled {
		m.step(held, StepLinger)
		if _, err := m.runStep(ctx, target, lingerCommand(), "enable-linger"); err != nil {
			m.notice(held, fmt.Sprintf("%s could not keep Agent Overflow running after you log out (%v). To allow it, run %s there as an administrator. Until then the service stops at logout.",
				target, err, LingerCommand))
		}
	}
	route, tailnet := probe.Route, probe.Tailnet
	if !probe.Backend {
		if err := m.startBackend(ctx, request, binary, probe, held); err != nil {
			return err
		}
		// What the started backend's saved settings expose, which the probe
		// of a stopped host could not know.
		status, err := m.networkCommand(ctx, target, binary, "network", "status", "--json", "--wait", "30s")
		if err != nil {
			return err
		}
		route, tailnet = status.Route, status.Tailnet
	}
	// The tailnet is joined, or waited for, when the person asked for it, and
	// when it is the one route the host has that is not up yet.
	if route != RouteTailnet && (request.Tailnet || (tailnet && route == RouteLocal && !request.LAN)) {
		if err := m.joinTailnet(ctx, target, binary, held); err != nil {
			return err
		}
		route = RouteTailnet
	}
	if route == RouteLocal && !request.LAN {
		return fmt.Errorf("%s accepts connections only from itself. Choose its tailnet or its local network, then try again", target)
	}
	// The invitation names the network the person chose, so a running
	// tailnet cannot take the place of a local network they picked.
	network := ""
	switch {
	case request.LAN:
		network = "lan"
	case route == RouteTailnet:
		network = "tailnet"
	}
	return m.pair(ctx, request, binary, network, held, input)
}

// runStep runs one bounded remote command and returns its bounded stdout.
func (m *Manager) runStep(ctx context.Context, target, command, what string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteStepTime)
	defer cancel()
	stdout := procutil.NewTailBuffer(8192)
	diagnostic := procutil.NewTailBuffer(2048)
	if err := m.deps.Runner.Run(ctx, target, command, nil, stdout, diagnostic); err != nil {
		return "", commandError(what, diagnostic, err)
	}
	return stdout.String(), nil
}

func executableProblem(probe Probe) error {
	switch probe.Executable {
	case ExecutableReady:
		return nil
	case ExecutableMissing:
		return fmt.Errorf("Agent Overflow is not installed on %s. %s", probe.Target, manualInstall(probe)) //nolint:staticcheck // ST1005: the user sees this sentence as written.
	case ExecutableLoaderError:
		return fmt.Errorf("Agent Overflow on %s is installed but cannot start (%s). It may be the desktop build on a computer without its libraries; install the headless build there with: %s", probe.Target, detailOr(probe.Detail, "the system could not load it"), InstallCommand) //nolint:staticcheck // ST1005: the user sees this sentence as written.
	case ExecutablePermissionDenied:
		return fmt.Errorf("%s does not allow running %s. Make it executable (chmod 0755) or name another executable", probe.Target, detailOr(probe.Path, "the Agent Overflow executable"))
	}
	if probe.OS == "linux" && !probe.WSL {
		return errors.New(strings.TrimSuffix(updateInstructions(probe.Target), "."))
	}
	return fmt.Errorf("Agent Overflow on %s is older than this computer's and cannot be set up over SSH. Update it on %s, restart it there (agent-overflow service stop, then agent-overflow service start, or reopen the app), then check again", probe.Target, probe.Target) //nolint:staticcheck // ST1005: the user sees this sentence as written.
}

func detailOr(detail, fallback string) string {
	if detail == "" {
		return fallback
	}
	return detail
}

// install fetches the verified artifact on this computer, then streams it to
// the host, which checks the same digest before publishing it.
func (m *Manager) install(ctx context.Context, target string) error {
	version, err := m.deps.Release.Version(ctx)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "agent-overflow-ssh-*")
	if err != nil {
		return fmt.Errorf("stage the download: %w", err)
	}
	defer func() {
		// The staged copy lives in the temp directory; a failed cleanup
		// leaves a file there, which the log names.
		if err := file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			log.Printf("sshsetup: close the staged download %s: %v", file.Name(), err)
		}
		if err := os.Remove(file.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("sshsetup: remove the staged download %s: %v", file.Name(), err)
		}
	}()
	digest, err := m.deps.Release.Fetch(ctx, version, &limitedWriter{w: file, left: artifactLimit})
	if err != nil {
		return fmt.Errorf("download Agent Overflow %s: %w", version, err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("stage the download: %w", err)
	}
	diagnostic := procutil.NewTailBuffer(2048)
	if err := m.deps.Runner.Run(ctx, target, installCommand(digest), file, io.Discard, diagnostic); err != nil {
		return commandError("install Agent Overflow on "+target, diagnostic, err)
	}
	return nil
}

type limitedWriter struct {
	w    io.Writer
	left int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		return 0, errors.New("the release artifact is larger than expected")
	}
	l.left -= int64(len(p))
	return l.w.Write(p)
}

// startBackend starts the installed service, or installs it when the person
// agreed to. Pairing waits for the backend it starts.
func (m *Manager) startBackend(ctx context.Context, request Request, binary remoteBinary, probe Probe, held *session) error {
	var args []string
	switch probe.Service {
	case ServiceStopped, ServiceRunning:
		args = []string{"service", "start"}
	case ServiceNotInstalled:
		if !request.InstallService {
			return fmt.Errorf("Agent Overflow is installed on %s but is not running. Choose to install its background service, or start it there with agent-overflow service install", request.Target) //nolint:staticcheck // ST1005: the user sees this sentence as written.
		}
		args = []string{"service", "install"}
	default:
		return fmt.Errorf("Agent Overflow is installed on %s but is not running, and its service manager did not answer. Start it there with agent-overflow serve, then try again", request.Target) //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	m.step(held, StepService)
	_, err := m.runStep(ctx, request.Target, cliCommand(binary, args...), strings.Join(args, " ")+" on "+request.Target)
	return err
}

// joinTailnet turns the host's tailnet on and waits while its owner signs the
// node in. Pairing then advertises the tailnet address.
func (m *Manager) joinTailnet(ctx context.Context, target string, binary remoteBinary, held *session) error {
	m.step(held, StepTailnet)
	status, err := m.networkCommand(ctx, target, binary, "network", "tailnet", "enable", "--json", "--wait", "30s")
	if err != nil {
		return err
	}
	ticker := time.NewTicker(m.signInPoll)
	defer ticker.Stop()
	for status.Route != RouteTailnet {
		if status.SignInURL == "" && status.TailnetError != "" {
			// The node failed to start: no sign-in is coming.
			return fmt.Errorf("%s could not join your tailnet: %s", target, secret.ScrubText(boundedLine(status.TailnetError, 512)))
		}
		signIn := status.SignInURL
		m.update(held, func(s *Status) {
			s.Step = StepSignIn
			s.SignInURL = signIn
		})
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not join your tailnet before setup timed out", target)
		case <-ticker.C:
		}
		if status, err = m.networkCommand(ctx, target, binary, "network", "status", "--json"); err != nil {
			return err
		}
	}
	m.update(held, func(s *Status) {
		s.Step = StepPairing
		s.SignInURL = ""
	})
	return nil
}

func (m *Manager) networkCommand(ctx context.Context, target string, binary remoteBinary, args ...string) (hostNetwork, error) {
	stdout, err := m.runStep(ctx, target, cliCommand(binary, args...), strings.Join(args[:min(len(args), 3)], " ")+" on "+target)
	if err != nil {
		return hostNetwork{}, err
	}
	var status hostNetwork
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &status); err != nil || status.Route == "" {
		return hostNetwork{}, fmt.Errorf("%s did not return its network status", target)
	}
	status.SignInURL = boundedLine(status.SignInURL, 1024)
	if status.SignInURL != "" && !strings.HasPrefix(status.SignInURL, "https://") {
		status.SignInURL = ""
	}
	return status, nil
}

// pairRecord is one line of the remote `pair --json` stream.
type pairRecord struct {
	Type string `json:"type"`
	Data struct {
		URL                string `json:"url"`
		VerificationNumber string `json:"verificationNumber"`
	} `json:"data"`
}

// pair runs the remote pairing console and owns both halves of its ceremony:
// this computer redeems the invitation the console printed and compares the
// number the console shows with the one the redemption answered. When the
// endpoint is authenticated, the invitation came over this strict-host-key
// SSH session and the redemption reached the same verified backend, so the
// comparison stands in for a person's and the number is sent at once.
// Otherwise the person compares and confirms it.
func (m *Manager) pair(ctx context.Context, request Request, binary remoteBinary, network string, held *session, input *io.PipeReader) error {
	m.step(held, StepPairing)
	diagnostic := procutil.NewTailBuffer(4096)
	output, writer := io.Pipe()
	done := make(chan error, 1)
	if !m.work.Go(func() {
		err := m.deps.Runner.Run(ctx, request.Target, pairCommand(binary, request.LAN, network), input, writer, diagnostic)
		_ = writer.CloseWithError(err)
		done <- err
	}) {
		return errors.New("SSH setup is closed")
	}
	var attachment Attachment
	awaited := make(chan error, 1)
	paired, auto := false, false
	var readErr error
	protocolErr := func() error {
		// Closing a pipe's read side cannot fail.
		defer func() { _ = output.Close() }()
		scanner := bufio.NewScanner(output)
		scanner.Buffer(make([]byte, 4096), 16*1024)
		for scanner.Scan() {
			var record pairRecord
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				return errors.New("the remote command did not return an Agent Overflow pairing record")
			}
			switch record.Type {
			case "invitation":
				if attachment.ID != "" || record.Data.URL == "" {
					return errors.New("unexpected SSH pairing state")
				}
				link, err := deviceclient.DecodeLink(record.Data.URL)
				if err != nil {
					return fmt.Errorf("the pairing link from %s cannot be used: %w", request.Target, err)
				}
				// Decided before the invitation is spent: a cleartext
				// redemption never confirms without a person comparing.
				auto = link.Authenticated()
				if attachment, err = m.deps.Attacher.Attach(ctx, record.Data.URL); err != nil {
					if errors.Is(err, ErrAlreadyConnected) {
						return fmt.Errorf("%s is already connected to this computer", request.Target)
					}
					if network == "tailnet" && deviceclient.IsUnreachable(err) {
						return fmt.Errorf("This computer could not reach %s over your tailnet. Turn on Tailscale on this computer (Settings → Network), or pick local network instead", request.Target) //nolint:staticcheck // ST1005: the user sees this sentence as written.
					}
					return fmt.Errorf("connect to %s: %w", request.Target, err)
				}
				redeemed := attachment
				m.mu.Lock()
				held.attached = redeemed
				m.mu.Unlock()
				// On the manager's lifetime, not this setup's: once the number
				// is sent the far computer may accept it after this setup ends,
				// and this wait is what activates the attachment then.
				if !m.work.Go(func() { awaited <- m.deps.Attacher.Await(m.life, redeemed) }) {
					return errors.New("SSH setup is closed")
				}
				if !auto {
					m.notice(held, fmt.Sprintf("The address %s offered is not encrypted, so this computer cannot prove the pairing reached %s rather than something on the network between them. Connect only on a network you trust, or turn on its tailnet so setup can verify it.", request.Target, request.Target))
				}
			case "verification":
				if attachment.ID == "" || !validNumber(record.Data.VerificationNumber) {
					return errors.New("unexpected SSH pairing state")
				}
				if record.Data.VerificationNumber != attachment.VerificationNumber {
					return errors.New("the verification numbers do not match, so the connection was canceled")
				}
				m.mu.Lock()
				held.number = attachment.VerificationNumber
				if settled(held.status.State) {
					m.mu.Unlock()
					return context.Canceled
				}
				if auto {
					m.dispatchLocked(held)
				} else {
					held.status.State = StateVerification
					held.status.VerificationNumber = attachment.VerificationNumber
					held.touched = time.Now()
				}
				m.mu.Unlock()
			case "paired":
				m.mu.Lock()
				dispatched := held.dispatched
				m.mu.Unlock()
				if !dispatched {
					return errors.New("unexpected SSH pairing state")
				}
				paired = true
				// Nothing more is sent: closing stdin lets the console exit.
				_ = held.input.Close()
			default:
				return errors.New("unexpected SSH pairing state")
			}
		}
		readErr = scanner.Err()
		return nil
	}()
	if protocolErr != nil {
		m.mu.Lock()
		m.stopLocked(held)
		m.mu.Unlock()
	}
	runErr := <-done
	switch {
	case protocolErr != nil:
		return protocolErr
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && !paired:
		return fmt.Errorf("setting up %s timed out", request.Target)
	case ctx.Err() != nil && !paired:
		return ctx.Err()
	case !paired:
		cause := readErr
		if cause == nil {
			cause = orClosed(runErr)
		}
		m.mu.Lock()
		dispatched := held.dispatched
		m.mu.Unlock()
		if dispatched {
			return fmt.Errorf("%s did not confirm the pairing (%v). If it appears under Connected computers, it finished there", request.Target, commandError("pair", diagnostic, cause))
		}
		return commandError("pair with "+request.Target, diagnostic, cause)
	}
	select {
	case err := <-awaited:
		if err != nil {
			return fmt.Errorf("%s confirmed the pairing and this computer could not finish connecting: %w", request.Target, err)
		}
	case <-ctx.Done():
		return fmt.Errorf("%s confirmed the pairing and this computer did not finish connecting in time", request.Target)
	}
	m.update(held, func(status *Status) {
		status.State = StateConnected
		status.Step = ""
		status.ComputerID = attachment.ID
	})
	return nil
}

func orClosed(err error) error {
	if err == nil {
		return errors.New("SSH closed before pairing completed")
	}
	return err
}

func validNumber(number string) bool {
	if len(number) != 6 {
		return false
	}
	for _, ch := range number {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// requestBinary is the executable a request names, as a later Start over
// SSH would name it again.
func requestBinary(request Request) string {
	if binary := strings.TrimSpace(request.Binary); binary != "" {
		return binary
	}
	return DefaultBinary
}

// sentence ends text with a period.
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasSuffix(text, ".") {
		return text
	}
	return text + "."
}

// updateInstructions is how to bring an older Linux install up to date.
func updateInstructions(target string) string {
	return fmt.Sprintf("Agent Overflow on %s is older than this computer's and cannot be set up over SSH. Update it there (on a computer without a desktop: %s), restart it (agent-overflow service stop, then agent-overflow service start, or reopen the app), then check again.", target, InstallCommand)
}
