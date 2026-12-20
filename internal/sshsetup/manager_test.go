package sshsetup

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/testutil/waitfor"
)

// pinnedLink and cleartextLink are invitations as the remote console prints
// them: one whose backend carries a certificate pin, one with none.
var (
	pinnedLink    = invitation("http://192.0.2.4:8123", "sha256:"+strings.Repeat("ab", 32))
	cleartextLink = invitation("http://192.0.2.4:8123", "")
)

func invitation(endpoint, fingerprint string) string {
	payload, _ := json.Marshal(map[string]any{
		"v": 1, "purpose": "own-device", "backendId": "remote-backend", "endpoint": endpoint,
		"token": "one-time-secret-token", "certFingerprint": fingerprint,
	})
	return endpoint + "/#pair=" + base64.RawURLEncoding.EncodeToString(payload)
}

// remote scripts one SSH host: what its probe reports and how its pairing
// console behaves. Commands are matched against what this package builds.
type remote struct {
	t       *testing.T
	mu      sync.Mutex
	probe   string
	probes  []string // replaces probe for successive probes
	ran     []string
	failure map[string]string // command name -> stderr of a failing run
	network []string          // successive `network ... --json` answers
	gate    chan struct{}     // when set, `network status` answers once it closes
	paired  string            // the last pairing command
	install []byte
	digest  string
	pair    func(ctx context.Context, in io.Reader, out io.Writer) error
}

const readyProbe = "os=Linux\narch=x86_64\nlinger=Linger=no\npath=/home/u/.local/bin/agent-overflow\nexec=0\ncli=yes\n" +
	`service={"manager":"systemd","installed":true,"running":true}` + "\n" +
	`network={"route":"lan","url":"http://192.0.2.4:8123/","https":false,"tailnet":false}` + "\n"

func (r *remote) name(command string) string {
	for _, binary := range []remoteBinary{{"name", DefaultBinary}, installedRemoteBinary} {
		switch command {
		case probeCommand(binary):
			return "probe"
		case pairCommand(binary, false, ""), pairCommand(binary, true, "lan"), pairCommand(binary, false, "tailnet"):
			r.paired = command
			return "pair"
		case cliCommand(binary, "service", "start"):
			return "service start"
		case cliCommand(binary, "service", "install"):
			return "service install"
		case cliCommand(binary, "network", "tailnet", "enable", "--json", "--wait", "30s"):
			return "tailnet enable"
		case cliCommand(binary, "network", "status", "--json"), cliCommand(binary, "network", "status", "--json", "--wait", "30s"):
			return "network status"
		}
	}
	if command == lingerCommand() {
		return "linger"
	}
	if strings.HasPrefix(command, "sh -c "+quote(installScript)) {
		return "install"
	}
	r.t.Errorf("unexpected remote command %q", command)
	return "unknown"
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (r *remote) Run(ctx context.Context, target, command string, in io.Reader, out, stderr io.Writer) error {
	name := r.name(command)
	r.mu.Lock()
	r.ran = append(r.ran, name)
	failure, fails := r.failure[name]
	probe := r.probe
	if name == "probe" && len(r.probes) > 0 {
		probe, r.probes = r.probes[0], r.probes[1:]
	}
	var network string
	if name == "tailnet enable" || name == "network status" {
		if len(r.network) == 0 {
			r.mu.Unlock()
			r.t.Errorf("unscripted %s", name)
			return errors.New("unscripted")
		}
		network, r.network = r.network[0], r.network[1:]
	}
	r.mu.Unlock()
	if fails {
		_, _ = fmt.Fprint(stderr, failure)
		return errors.New("exit status 1")
	}
	switch name {
	case "probe":
		_, err := io.WriteString(out, probe)
		return err
	case "install":
		data, err := io.ReadAll(in)
		r.mu.Lock()
		r.install, r.digest = data, strings.Trim(strings.TrimPrefix(command, "sh -c "+quote(installScript)+" ao-setup "), "'")
		r.mu.Unlock()
		return err
	case "tailnet enable", "network status":
		if name == "network status" && r.gate != nil {
			<-r.gate
		}
		_, err := io.WriteString(out, network+"\n")
		return err
	case "pair":
		return r.pair(ctx, in, out)
	}
	return nil
}

func (r *remote) commands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ran...)
}

// console is the remote `pair --json` console: it prints the invitation and,
// once redeemed, the number, then waits for the number on stdin.
func console(link string, number string, entered chan<- string) func(context.Context, io.Reader, io.Writer) error {
	return func(ctx context.Context, in io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", link)
		_, _ = fmt.Fprintf(out, `{"type":"verification","data":{"verificationNumber":%q}}`+"\n", number)
		line, err := bufio.NewReader(in).ReadString('\n')
		if entered != nil {
			entered <- strings.TrimSpace(line)
		}
		if err != nil {
			return errors.New("verification did not match; the pairing was canceled")
		}
		if strings.TrimSpace(line) != number {
			return errors.New("verification did not match; the pairing was canceled")
		}
		_, _ = fmt.Fprintln(out, `{"type":"paired"}`)
		return nil
	}
}

type attacher struct {
	mu        sync.Mutex
	number    string
	attached  []string
	forgotten []string
	await     chan error
	attachErr error
	// outcome is what Abandon answers; removed records the abandon.
	outcome Abandoned
	// beforeAbandon, when set, is checked as Abandon begins.
	beforeAbandon func() error
}

func (a *attacher) Attach(_ context.Context, link string) (Attachment, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.attached = append(a.attached, link)
	if a.attachErr != nil {
		return Attachment{}, a.attachErr
	}
	return Attachment{ID: "computer-1", Name: "GPU", VerificationNumber: a.number, SessionID: "session-1"}, nil
}

func (a *attacher) Await(ctx context.Context, attachment Attachment) error {
	if attachment.SessionID != "session-1" {
		return errors.New("awaited another pairing")
	}
	select {
	case err := <-a.await:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *attacher) Abandon(_ context.Context, attachment Attachment) (Abandoned, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if attachment.SessionID != "session-1" {
		return AbandonKept, errors.New("abandoned another pairing")
	}
	if a.beforeAbandon != nil {
		if err := a.beforeAbandon(); err != nil {
			return AbandonKept, err
		}
	}
	if a.outcome == AbandonRemoved {
		a.forgotten = append(a.forgotten, attachment.ID)
	}
	return a.outcome, nil
}

func (a *attacher) forgot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.forgotten...)
}

func newAttacher(number string) *attacher {
	return &attacher{number: number, await: make(chan error, 1), outcome: AbandonRemoved}
}

type release struct {
	artifact []byte
	err      error
}

func (r release) Version(context.Context) (string, error) { return "v1.2.3", r.err }
func (r release) Fetch(_ context.Context, _ string, dst io.Writer) (string, error) {
	sum := sha256.Sum256(r.artifact)
	_, err := dst.Write(r.artifact)
	return hex.EncodeToString(sum[:]), err
}

func newManager(t *testing.T, r *remote, a *attacher, rel Release) *Manager {
	t.Helper()
	m := New(t.Context(), Deps{Runner: r, Attacher: a, Release: rel})
	m.signInPoll = time.Millisecond
	m.consoleGrace = time.Millisecond
	t.Cleanup(m.Close)
	return m
}

func awaitState(t *testing.T, m *Manager, id string, states ...string) Status {
	t.Helper()
	var status Status
	waitfor.Until(t, fmt.Sprintf("setup state %v", states), func() bool {
		var err error
		if status, err = m.Get(id); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(states, status.State)
	})
	return status
}

var request = Request{Target: "gpu"}

// Over an authenticated endpoint the setup compares the numbers itself and
// confirms at once; it reports connected only after the remote reported the
// pairing and this computer's attachment is active.
func TestAuthenticatedSetupConfirmsWithoutAPerson(t *testing.T) {
	entered := make(chan string, 1)
	r := &remote{t: t, probe: readyProbe, pair: console(pinnedLink, "123456", entered)}
	a := newAttacher("123456")
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-entered; got != "123456" {
		t.Fatalf("sent %q", got)
	}
	held := awaitState(t, m, status.ID, StateConfirming)
	if held.VerificationNumber != "" {
		t.Fatalf("an automatic confirmation exposed its number: %+v", held)
	}
	// The attachment's wait is still blocked on a.await, so the setup
	// cannot have left confirming.
	if got, _ := m.Get(status.ID); got.State != StateConfirming {
		t.Fatalf("left confirming before this computer's attachment was active: %+v", got)
	}
	a.await <- nil
	done := awaitState(t, m, status.ID, StateConnected, StateError)
	if done.State != StateConnected || done.ComputerID != "computer-1" || len(done.Notices) != 0 || done.Binary != DefaultBinary {
		t.Fatalf("result %+v", done)
	}
	if err := m.Confirm(status.ID); err == nil {
		t.Fatal("confirmed a finished setup")
	}
}

// A cleartext endpoint never confirms on its own: the person compares the
// number and confirms, and only then is it sent.
func TestCleartextSetupWaitsForThePerson(t *testing.T) {
	entered := make(chan string, 1)
	r := &remote{t: t, probe: readyProbe, pair: console(cleartextLink, "654321", entered)}
	a := newAttacher("654321")
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	held := awaitState(t, m, status.ID, StateVerification)
	if held.VerificationNumber != "654321" || len(held.Notices) != 1 {
		t.Fatalf("verification %+v", held)
	}
	// The verification state is set where an automatic setup sends the
	// number, so nothing can have been sent yet.
	select {
	case got := <-entered:
		t.Fatalf("sent %q before the person confirmed", got)
	default:
	}
	if err := m.Confirm(status.ID); err != nil {
		t.Fatal(err)
	}
	if got := <-entered; got != "654321" {
		t.Fatalf("sent %q", got)
	}
	a.await <- nil
	if done := awaitState(t, m, status.ID, StateConnected, StateError); done.State != StateConnected {
		t.Fatalf("result %+v", done)
	}
	if len(a.forgot()) != 0 {
		t.Fatal("forgot a confirmed attachment")
	}
}

func TestMismatchedNumbersCancelAndRetireTheAttachment(t *testing.T) {
	entered := make(chan string, 1)
	r := &remote{t: t, probe: readyProbe, pair: console(pinnedLink, "111111", entered)}
	a := newAttacher("222222")
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	failed := awaitState(t, m, status.ID, StateError)
	if !strings.Contains(failed.Error, "do not match") || failed.VerificationNumber != "" {
		t.Fatalf("result %+v", failed)
	}
	if got := <-entered; got != "" {
		t.Fatalf("sent %q after a mismatch", got)
	}
	if forgot := a.forgot(); len(forgot) != 1 {
		t.Fatalf("forgot %v", forgot)
	}
}

// Once the number is sent the far computer may hold the pairing, so neither
// a remote failure nor a cancel retires it here.
func TestADispatchedConfirmationIsNeverRetired(t *testing.T) {
	r := &remote{t: t, probe: readyProbe, pair: func(_ context.Context, in io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", pinnedLink)
		_, _ = fmt.Fprintln(out, `{"type":"verification","data":{"verificationNumber":"123456"}}`)
		if _, err := bufio.NewReader(in).ReadString('\n'); err != nil {
			return err
		}
		_, _ = fmt.Fprint(out, "")
		return errors.New("the backend refused the confirmation")
	}}
	a := newAttacher("123456")
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	failed := awaitState(t, m, status.ID, StateError)
	if !strings.Contains(failed.Error, "did not confirm") {
		t.Fatalf("result %+v", failed)
	}
	m.Cancel(status.ID)
	if forgot := a.forgot(); len(forgot) != 0 {
		t.Fatalf("retired a dispatched pairing: %v", forgot)
	}

	// The remote confirmed and this computer's activation failed: an error,
	// and still nothing retired.
	r2 := &remote{t: t, probe: readyProbe, pair: console(pinnedLink, "123456", nil)}
	a2 := newAttacher("123456")
	a2.await <- errors.New("the pairing was refused")
	m2 := newManager(t, r2, a2, nil)
	status, err = m2.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := awaitState(t, m2, status.ID, StateError); !strings.Contains(got.Error, "could not finish connecting") {
		t.Fatalf("result %+v", got)
	}
	if len(a2.forgot()) != 0 {
		t.Fatal("retired a confirmed pairing")
	}
}

func TestCancelBeforeDispatchStopsTheConsoleAndRetires(t *testing.T) {
	stopped := make(chan struct{})
	r := &remote{t: t, probe: readyProbe, pair: func(ctx context.Context, in io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", cleartextLink)
		_, _ = fmt.Fprintln(out, `{"type":"verification","data":{"verificationNumber":"123456"}}`)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}}
	a := newAttacher("123456")
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, m, status.ID, StateVerification)
	m.Cancel(status.ID)
	<-stopped
	if got := awaitState(t, m, status.ID, StateCanceled); got.VerificationNumber != "" {
		t.Fatalf("result %+v", got)
	}
	waitfor.Until(t, "the canceled attachment retired", func() bool { return len(a.forgot()) == 1 })
	if err := m.Confirm(status.ID); err == nil {
		t.Fatal("confirmed a canceled setup")
	}
	m.Close()
	if _, err := m.Begin(request); err == nil {
		t.Fatal("began after Close")
	}
	if _, err := m.Probe(t.Context(), request); err == nil {
		t.Fatal("probed after Close")
	}
}

// A cancel whose pairing the far computer's owner confirmed meanwhile keeps
// it, and says so: the owner, not the setup, decides it stays.
func TestCancelKeepsAPairingConfirmedElsewhere(t *testing.T) {
	r := &remote{t: t, probe: readyProbe, pair: func(ctx context.Context, _ io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", cleartextLink)
		_, _ = fmt.Fprintln(out, `{"type":"verification","data":{"verificationNumber":"123456"}}`)
		<-ctx.Done()
		return ctx.Err()
	}}
	a := newAttacher("123456")
	a.outcome = AbandonKept
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, m, status.ID, StateVerification)
	m.Cancel(status.ID)
	waitfor.Until(t, "the kept pairing's notice", func() bool {
		got, _ := m.Get(status.ID)
		return len(got.Notices) == 1 && strings.Contains(got.Notices[0], "kept") && got.State == StateCanceled
	})
	if len(a.forgot()) != 0 {
		t.Fatal("forgot a pairing the far computer confirmed")
	}
}

// A host with nothing installed gets this computer's verified release when
// the person agreed, streamed with its digest; the setup then uses the
// installed binary.
func TestMissingBinaryInstallsTheVerifiedRelease(t *testing.T) {
	missing := "os=Linux\narch=x86_64\nbinary=missing\n"
	installed := strings.Replace(readyProbe, `"running":true`, `"running":false`, 1)
	installed = strings.Replace(installed, "network={", "unused={", 1)
	r := &remote{t: t, probes: []string{missing, installed},
		network: []string{`{"route":"lan","url":"http://192.0.2.4:8123/"}`},
		pair:    console(pinnedLink, "123456", nil)}
	a := newAttacher("123456")
	a.await <- nil
	artifact := []byte("verified headless artifact")
	m := newManager(t, r, a, release{artifact: artifact})

	probe, err := m.Probe(t.Context(), request)
	if err != nil || probe.Install.Version != "v1.2.3" || probe.Executable != ExecutableMissing {
		t.Fatalf("probe %+v, %v", probe, err)
	}
	r.probes = []string{missing, installed}
	install := request
	install.InstallBinary = true
	status, err := m.Begin(install)
	if err != nil {
		t.Fatal(err)
	}
	got := awaitState(t, m, status.ID, StateConnected, StateError)
	if got.State != StateConnected || got.Binary != "~/.local/bin/agent-overflow" {
		t.Fatalf("result %+v", got)
	}
	sum := sha256.Sum256(artifact)
	if string(r.install) != string(artifact) || r.digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("streamed %q with %q", r.install, r.digest)
	}
	if got := strings.Join(r.commands(), ","); got != "probe,probe,install,probe,service start,network status,pair" {
		t.Fatalf("commands %s", got)
	}
}

func TestHostsSetupCannotInstallOnGetInstructions(t *testing.T) {
	for name, tc := range map[string]struct {
		probe   string
		release Release
		want    string
	}{
		"mac":         {"os=Darwin\narch=arm64\nbinary=missing\n", release{}, "Agent Overflow app on gpu"},
		"wsl":         {"os=Linux\narch=x86_64\nwsl=yes\nbinary=missing\n", release{}, "Windows"},
		"arm":         {"os=Linux\narch=aarch64\nbinary=missing\n", release{}, "aarch64"},
		"dev build":   {"os=Linux\narch=x86_64\nbinary=missing\n", release{err: errors.New("no published release matches")}, "no published release"},
		"no consent":  {"os=Linux\narch=x86_64\nbinary=missing\n", nil, "sh -s -- --headless"},
		"loader":      {"os=Linux\narch=x86_64\npath=/x\nexec=127\ncli=no\ndetail=error while loading shared libraries: libgtk-3.so.0\n", release{}, "cannot start"},
		"permissions": {"os=Linux\narch=x86_64\npath=/x\nbinary=permission_denied\n", release{}, "chmod"},
		"older":       {"os=Linux\narch=x86_64\npath=/x\nexec=2\ncli=no\ndetail=unknown command\n", release{}, "service update"},
		"older mac":   {"os=Darwin\narch=arm64\npath=/x\nexec=2\ncli=no\n", release{}, "reopen the app"},
	} {
		r := &remote{t: t, probe: tc.probe}
		m := newManager(t, r, newAttacher("123456"), tc.release)
		probe, err := m.Probe(t.Context(), request)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if probe.Install.Version != "" {
			t.Fatalf("%s offered an install: %+v", name, probe)
		}
		if (name == "loader" || name == "older") && !strings.Contains(probe.Install.Manual, InstallCommand) {
			t.Fatalf("a loader failure gave no install command: %+v", probe.Install)
		}
		install := request
		install.InstallBinary = true
		status, err := m.Begin(install)
		if err != nil {
			t.Fatal(err)
		}
		got := awaitState(t, m, status.ID, StateError)
		if probe.Executable == ExecutableUnsupportedCLI {
			for _, advice := range []string{probe.Install.Manual, got.Error} {
				if !strings.Contains(advice, "agent-overflow service update") || strings.Contains(advice, "service stop") || !strings.Contains(advice, "reopen the app") {
					t.Fatalf("%s: wrong upgrade instructions: %q", name, advice)
				}
			}
		}
		if !strings.Contains(got.Error, tc.want) && !strings.Contains(probe.Install.Manual, tc.want) {
			t.Fatalf("%s: %+v / %+v", name, got, probe.Install)
		}
		for _, command := range r.commands() {
			if command != "probe" {
				t.Fatalf("%s changed the host: %v", name, r.commands())
			}
		}
	}
}

func TestStartsOrInstallsTheServiceOnlyAsAgreed(t *testing.T) {
	stopped := strings.Replace(readyProbe, `"running":true`, `"running":false`, 1)
	stopped = strings.Replace(stopped, "network={", "unused={", 1)
	absent := strings.Replace(stopped, `"installed":true`, `"installed":false`, 1)
	lan := `{"route":"lan","url":"http://192.0.2.4:8123/"}`
	for name, tc := range map[string]struct {
		probe   string
		request Request
		want    string
	}{
		"stopped":         {stopped, request, "probe,service start,network status,pair"},
		"absent, refused": {absent, request, "probe"},
		"absent, agreed":  {absent, Request{Target: "gpu", InstallService: true}, "probe,service install,network status,pair"},
	} {
		a := newAttacher("123456")
		a.await <- nil
		r := &remote{t: t, probe: tc.probe, network: []string{lan}, pair: console(pinnedLink, "123456", nil)}
		m := newManager(t, r, a, nil)
		status, err := m.Begin(tc.request)
		if err != nil {
			t.Fatal(err)
		}
		awaitState(t, m, status.ID, StateConnected, StateError)
		if got := strings.Join(r.commands(), ","); got != tc.want {
			t.Fatalf("%s ran %s", name, got)
		}
	}
}

// A refused linger is a notice with the exact command, and setup goes on.
func TestRefusedLingerNamesTheCommandAndContinues(t *testing.T) {
	a := newAttacher("123456")
	a.await <- nil
	r := &remote{t: t, probe: readyProbe, failure: map[string]string{"linger": "Could not enable linger: Access denied"},
		pair: console(pinnedLink, "123456", nil)}
	m := newManager(t, r, a, nil)
	status, err := m.Begin(Request{Target: "gpu", EnableLinger: true})
	if err != nil {
		t.Fatal(err)
	}
	got := awaitState(t, m, status.ID, StateConnected, StateError)
	if got.State != StateConnected || len(got.Notices) != 1 || !strings.Contains(got.Notices[0], LingerCommand) || !strings.Contains(got.Notices[0], "Access denied") {
		t.Fatalf("result %+v", got)
	}
	enabled := strings.Replace(readyProbe, "Linger=no", "Linger=yes", 1)
	r2 := &remote{t: t, probe: enabled, pair: console(pinnedLink, "123456", nil)}
	a2 := newAttacher("123456")
	a2.await <- nil
	m2 := newManager(t, r2, a2, nil)
	status, err = m2.Begin(Request{Target: "gpu", EnableLinger: true})
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, m2, status.ID, StateConnected)
	if got := strings.Join(r2.commands(), ","); got != "probe,pair" {
		t.Fatalf("lingering host ran %s", got)
	}
}

// The tailnet's sign-in link is shown while setup waits for the owner, and
// pairing starts once the node is up.
func TestTailnetSignInIsShownUntilTheNodeJoins(t *testing.T) {
	local := strings.Replace(readyProbe, `"route":"lan"`, `"route":"local"`, 1)
	r := &remote{t: t, probe: local, network: []string{
		`{"route":"local","tailnet":true,"signInUrl":"https://login.example.test/a/123"}`,
		`{"route":"tailnet","url":"https://gpu.example.ts.net","https":true,"tailnet":true}`,
	}, gate: make(chan struct{}), pair: console(pinnedLink, "123456", nil)}
	a := newAttacher("123456")
	a.await <- nil
	m := newManager(t, r, a, nil)
	status, err := m.Begin(Request{Target: "gpu", Tailnet: true})
	if err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the tailnet sign-in link", func() bool {
		got, _ := m.Get(status.ID)
		return got.SignInURL == "https://login.example.test/a/123" && got.Step == StepSignIn
	})
	close(r.gate)
	done := awaitState(t, m, status.ID, StateConnected, StateError)
	if done.State != StateConnected || done.SignInURL != "" {
		t.Fatalf("result %+v", done)
	}
	if got := strings.Join(r.commands(), ","); got != "probe,tailnet enable,network status,pair" {
		t.Fatalf("commands %s", got)
	}

	// A host only reachable from itself is refused before any invitation
	// exists unless the person chose a route.
	r2 := &remote{t: t, probe: local}
	m2 := newManager(t, r2, newAttacher("123456"), nil)
	status, err = m2.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := awaitState(t, m2, status.ID, StateError); !strings.Contains(got.Error, "only from itself") {
		t.Fatalf("result %+v", got)
	}
}

func TestErrorsAndRecordsNeverCarryTheInvitation(t *testing.T) {
	r := &remote{t: t, probe: readyProbe, pair: func(_ context.Context, _ io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", pinnedLink)
		return errors.New("exit 1")
	}}
	a := newAttacher("123456")
	a.attachErr = fmt.Errorf("redeem %s with token=one-time-secret-token: refused", pinnedLink)
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	got := awaitState(t, m, status.ID, StateError)
	encoded, _ := json.Marshal(got)
	for _, secret := range []string{"one-time-secret-token", "#pair=", strings.SplitN(pinnedLink, "#pair=", 2)[1][:40]} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("status carried %q: %s", secret, encoded)
		}
	}
	if !strings.Contains(got.Error, "refused") {
		t.Fatalf("the error lost its words: %s", got.Error)
	}
}

func TestMalformedStreamsAreVisibleFailures(t *testing.T) {
	for _, line := range []string{
		`{"type":"paired"}`,
		`{"type":"verification","data":{"verificationNumber":"123456"}}`,
		fmt.Sprintf(`{"type":"invitation","data":{"url":%q}}`, pinnedLink) + "\n" + `{"type":"verification","data":{"verificationNumber":"ABCDEF"}}`,
		strings.Repeat("x", 17000),
	} {
		r := &remote{t: t, probe: readyProbe, pair: func(_ context.Context, _ io.Reader, out io.Writer) error {
			_, err := fmt.Fprintln(out, line)
			return err
		}}
		m := newManager(t, r, newAttacher("123456"), nil)
		status, err := m.Begin(request)
		if err != nil {
			t.Fatal(err)
		}
		if got := awaitState(t, m, status.ID, StateError); got.Error == "" || len(got.Error) > 5000 {
			t.Fatalf("bad failure %+v", got)
		}
	}
}

func TestArgumentsNeverLoosenHostChecksOrForward(t *testing.T) {
	args, err := Arguments("gpu", "true")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, option := range []string{"StrictHostKeyChecking=yes", "BatchMode=yes", "ForwardAgent=no", "ClearAllForwardings=yes", "PermitLocalCommand=no", "RemoteCommand=none",
		"ControlMaster=no", "ControlPath=none", "ControlPersist=no"} {
		if !strings.Contains(joined, option) {
			t.Fatalf("missing %s: %s", option, joined)
		}
	}
	if args[len(args)-3] != "--" || args[len(args)-2] != "gpu" {
		t.Fatal(joined)
	}
	for _, target := range []string{"-oProxyCommand=bad", "host;touch /tmp/no", "host\narg", "user@host argument", ""} {
		if _, err := Arguments(target, "true"); err == nil {
			t.Fatalf("accepted %q", target)
		}
	}
	for _, binary := range []string{"~", "~other/bin/ao", "-x", "a\nb"} {
		if _, err := parseBinary(binary); err == nil {
			t.Fatalf("accepted binary %q", binary)
		}
	}
	if err := (OSRunner{}).Run(t.Context(), "gpu", "true", nil, io.Discard, io.Discard); err == nil {
		t.Fatal("test reached real SSH")
	}
}

// A stopped host whose saved settings turn on only a tailnet that is not up
// yet waits for it, then pairs on it, though the person chose no route.
func TestStoppedHostWaitsForItsOnlyRoute(t *testing.T) {
	stopped := strings.Replace(readyProbe, `"running":true`, `"running":false`, 1)
	stopped = strings.Replace(stopped, "network={", "unused={", 1)
	r := &remote{t: t, probe: stopped, network: []string{
		`{"route":"local","tailnet":true}`,
		`{"route":"local","tailnet":true,"signInUrl":"https://login.example.test/a/1"}`,
		`{"route":"tailnet","url":"https://gpu.example.ts.net","https":true,"tailnet":true}`,
	}, pair: console(pinnedLink, "123456", nil)}
	a := newAttacher("123456")
	a.await <- nil
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := awaitState(t, m, status.ID, StateConnected, StateError); got.State != StateConnected {
		t.Fatalf("result %+v", got)
	}
	if got := strings.Join(r.commands(), ","); got != "probe,service start,network status,tailnet enable,network status,pair" {
		t.Fatalf("commands %s", got)
	}
	if r.paired != pairCommand(remoteBinary{"name", DefaultBinary}, false, "tailnet") {
		t.Fatalf("paired with %q", r.paired)
	}
}

// Local network chosen on a host already on a tailnet pairs on the local
// network: this computer may not be on that tailnet.
func TestAChosenLocalNetworkWinsOverARunningTailnet(t *testing.T) {
	onTailnet := strings.Replace(readyProbe, `"route":"lan"`, `"route":"tailnet","tailnet":true`, 1)
	r := &remote{t: t, probe: onTailnet, pair: console(pinnedLink, "123456", nil)}
	a := newAttacher("123456")
	a.await <- nil
	m := newManager(t, r, a, nil)
	status, err := m.Begin(Request{Target: "gpu", LAN: true})
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, m, status.ID, StateConnected)
	if r.paired != pairCommand(remoteBinary{"name", DefaultBinary}, true, "lan") {
		t.Fatalf("paired with %q", r.paired)
	}

	// Without the choice, the tailnet is the network the invitation names.
	r2 := &remote{t: t, probe: onTailnet, pair: console(pinnedLink, "123456", nil)}
	a2 := newAttacher("123456")
	a2.await <- nil
	m2 := newManager(t, r2, a2, nil)
	status, err = m2.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, m2, status.ID, StateConnected)
	if r2.paired != pairCommand(remoteBinary{"name", DefaultBinary}, false, "tailnet") {
		t.Fatalf("paired with %q", r2.paired)
	}
}

// A node that failed to start offers no sign-in; setup says why at once
// rather than waiting out its lifetime.
func TestATailnetThatCannotStartFailsAtOnce(t *testing.T) {
	r := &remote{t: t, probe: readyProbe, network: []string{
		`{"route":"lan","tailnet":true,"tailnetError":"tsnet: listen: address already in use"}`,
	}}
	m := newManager(t, r, newAttacher("123456"), nil)
	status, err := m.Begin(Request{Target: "gpu", Tailnet: true})
	if err != nil {
		t.Fatal(err)
	}
	got := awaitState(t, m, status.ID, StateError)
	if !strings.Contains(got.Error, "could not join your tailnet") || !strings.Contains(got.Error, "address already in use") {
		t.Fatalf("result %+v", got)
	}
	if got := strings.Join(r.commands(), ","); got != "probe,tailnet enable" {
		t.Fatalf("commands %s", got)
	}
}

// A tailnet address this computer cannot reach says what to change.
func TestAnUnreachableTailnetSaysWhatToDo(t *testing.T) {
	onTailnet := strings.Replace(readyProbe, `"route":"lan"`, `"route":"tailnet","tailnet":true`, 1)
	r := &remote{t: t, probe: onTailnet, pair: func(_ context.Context, _ io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", pinnedLink)
		return errors.New("exit 1")
	}}
	a := newAttacher("123456")
	a.attachErr = fmt.Errorf("redeem: %w", deviceclient.ErrUnreachable)
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := awaitState(t, m, status.ID, StateError); !strings.Contains(got.Error, "could not reach gpu over your tailnet") || !strings.Contains(got.Error, "pick local network") {
		t.Fatalf("result %+v", got)
	}
}

// The SSH refusals a person fixes in a terminal say how.
func TestProbeNamesTheFixForSSHRefusals(t *testing.T) {
	for stderr, want := range map[string]string{
		"Host key verification failed.":         "Run `ssh gpu` in a terminal once",
		"u@gpu: Permission denied (publickey).": "password logins are not supported",
	} {
		r := &remote{t: t, failure: map[string]string{"probe": stderr}}
		m := newManager(t, r, newAttacher("123456"), nil)
		if _, err := m.Probe(t.Context(), request); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", stderr, err)
		}
	}
}

// Cancel lets the pairing console withdraw its invitation, by closing its
// stdin, before the setup abandons the pairing: the far computer has said
// it is gone by the time this computer asks.
func TestCancelLetsTheConsoleWithdrawBeforeAbandoning(t *testing.T) {
	var withdrew atomic.Bool
	r := &remote{t: t, probe: readyProbe, pair: func(ctx context.Context, in io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", cleartextLink)
		_, _ = fmt.Fprintln(out, `{"type":"verification","data":{"verificationNumber":"123456"}}`)
		if _, err := bufio.NewReader(in).ReadString('\n'); err != nil && ctx.Err() == nil {
			withdrew.Store(true) // the console's deferred CancelDevicePairing
		}
		return errors.New("the pairing was canceled")
	}}
	a := newAttacher("123456")
	a.beforeAbandon = func() error {
		if !withdrew.Load() {
			return errors.New("abandoned before the console withdrew its invitation")
		}
		return nil
	}
	m := newManager(t, r, a, nil)
	// Long enough that only the console's own exit can end it in time.
	m.consoleGrace = time.Minute
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, m, status.ID, StateVerification)
	m.Cancel(status.ID)
	waitfor.Until(t, "the abandon", func() bool {
		got, _ := m.Get(status.ID)
		return len(a.forgot()) == 1 || len(got.Notices) != 0
	})
	if got, _ := m.Get(status.ID); got.State != StateCanceled || len(got.Notices) != 0 || len(a.forgot()) != 1 {
		t.Fatalf("a pairing the far computer ended said it was kept: %+v", got)
	}
}

// A replaced pairing is no notice either: nothing was kept.
func TestAReplacedPairingIsNotReportedKept(t *testing.T) {
	r := &remote{t: t, probe: readyProbe, pair: console(pinnedLink, "111111", nil)}
	a := newAttacher("222222")
	a.outcome = AbandonReplaced
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := awaitState(t, m, status.ID, StateError); len(got.Notices) != 0 {
		t.Fatalf("result %+v", got)
	}
}

// A computer already paired is reported, never re-paired over.
func TestAnAlreadyConnectedComputerIsReported(t *testing.T) {
	r := &remote{t: t, probe: readyProbe, pair: func(_ context.Context, _ io.Reader, out io.Writer) error {
		_, _ = fmt.Fprintf(out, `{"type":"invitation","data":{"url":%q}}`+"\n", pinnedLink)
		return errors.New("the pairing was canceled")
	}}
	a := newAttacher("123456")
	a.attachErr = ErrAlreadyConnected
	m := newManager(t, r, a, nil)
	status, err := m.Begin(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := awaitState(t, m, status.ID, StateError); got.Error != "gpu is already connected to this computer" {
		t.Fatalf("result %+v", got)
	}
}
