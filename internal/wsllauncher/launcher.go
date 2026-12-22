package wsllauncher

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"agent-overflow/internal/workgroup"
)

// DefaultBootstrapPrefix is the line prefix the WSL-side backend writes
// to stdout to hand its listen address back to the launcher.
//
// Why a stdout sentinel rather than fd 3: real fd-3 plumbing through
// wsl.exe is awkward (Windows pipes don't propagate cleanly through
// the WSL boundary). A magic-prefixed stdout line is portable, easy to
// match, and tolerant to other startup chatter on stdout.
const DefaultBootstrapPrefix = "__AO_BOOTSTRAP__:"

// ResetTransportPortFlag is the backend boot flag (no dashes) that tells
// the WSL-side backend to discard this install's pinned listen port
// before binding and adopt whatever it lands on.
//
// It lives here because it is a contract between two binaries built from
// this repo: the Windows launcher spells it on the child's argv
// (LaunchOptions.ExtraArgs) when its connectivity probe proved the
// pinned port unreachable from the host, and the backend declares it in
// its own flag set. One definition means a rename cannot leave one side
// passing a flag the other rejects.
const ResetTransportPortFlag = "reset-transport-port"

// UpdatingToFlag is the backend boot flag (no dashes) naming the version
// whose committed update this launch finishes, for the backend's startup
// report. The launcher takes it from its update record
// (UpdateSequence.Reconcile), the one source of that version. It is shared
// for the reason ResetTransportPortFlag is.
const UpdatingToFlag = "updating-to"

// UpdatingToArgs is the backend argv naming version, or nothing when this
// launch finishes no update.
func UpdatingToArgs(version string) []string {
	if version == "" {
		return nil
	}
	return []string{"--" + UpdatingToFlag, version}
}

// UpdateFailedToFlag and UpdateFailedReasonFlag are the backend boot flags
// (no dashes) naming an update from the backend's version that the
// launcher's record settled as rolled back or failed, and why, for the
// backend's notice that the update did not apply. They are shared for the
// reason ResetTransportPortFlag is.
const (
	UpdateFailedToFlag     = "update-failed-to"
	UpdateFailedReasonFlag = "update-failed-reason"
)

// RefusePendingMigrationsFlag is the backend boot flag (no dashes) that
// makes the backend refuse to migrate its database live: with migrations
// pending it answers MigrationsPendingError on its bootstrap instead of
// starting, and the launcher migrates the database through a snapshot and a
// trial first (UpdateSequence.Migrate). It is shared for the reason
// ResetTransportPortFlag is.
const RefusePendingMigrationsFlag = "refuse-pending-migrations"

// updateFailedReasonLimit bounds the reason on the backend's command line,
// which Windows caps.
const updateFailedReasonLimit = 512

// PageURLPath is the backend transport route that answers a page URL.
// The launcher asks it twice over a document's life: once for the bare
// URL to navigate to (the reload keybinding, since the boot URL is a
// one-shot string the backend assembled) and once per loaded document
// for the one-time ticket that document exchanges for its cookie.
//
// PageURLWebviewQuery selects the second answer shape: a caller that
// owns the window it is navigating gets the URL and the ticket as
// separate JSON fields (pagehost.Answer) rather than one ticketed URL,
// so no credential ever reaches a URL the launcher logs or a window
// diagnostic reports.
//
// Both live here for the same reason ResetTransportPortFlag does: they
// are a contract between two binaries built from this repo, and
// restating them keeps the Windows launcher from linking the transport
// server it never runs. A drift guard in this package's tests compares
// them to their transport-side originals.
const (
	PageURLPath         = "/pageurl"
	PageURLWebviewQuery = "?host=webview"
)

// ErrNotSupported is the sentinel returned by every Windows-only entry
// point on macOS and Linux hosts. The wsllauncher package compiles on
// non-Windows so the Wails build for the desktop binary can import
// shared types (Distro, Bootstrap), but anything that actually spawns
// wsl.exe is a no-go off Windows.
//
// On Windows hosts ErrNotSupported is unused (the real Launch /
// InstallPayload implementations succeed or surface their own concrete
// errors); declaring the sentinel cross-platform keeps callers' error
// chain checks compilable on both hosts.
//
// Callers should pair errors.Is(err, ErrNotSupported) checks with their
// platform-specific fallbacks rather than substring-matching the
// message.
var ErrNotSupported = errors.New("wsllauncher: only available on Windows")

// Bootstrap is what the WSL backend writes back to the launcher.
// Mirrors the JSON the Linux backend emits when --print-url-fd is set
// (internal/boot writeBootstrap).
type Bootstrap struct {
	Port int `json:"port"`
	// Token is the backend's session credential, for the launcher's own
	// requests: the connectivity probe and the notification socket. It is
	// never put on the page URL — a browser is served a one-time page
	// ticket instead (internal/transport/credential.go).
	Token string `json:"token"`
	// PID is the Linux backend pid. It is diagnostic identity evidence for
	// profiled Windows/WSL harness launches. Older backends omit it.
	PID int `json:"pid,omitempty"`
	// PageURL is the fully assembled URL the WebView2 navigates to. It
	// carries no credential: the launcher owns that window, so every
	// document it loads is handed its one-time ticket by injection
	// (internal/pagehost). Assembled by the backend because the client id
	// and page marker on it are the backend's to know; the launcher
	// navigates to it as given rather than rebuilding the rule on the
	// Windows side. A second navigation (the reload keybinding) asks the
	// backend's transport.PageURLPath route for a fresh one.
	PageURL string `json:"pageUrl"`
	// ClientID is the backend installation's durable UI-state client
	// identity (internal/boot ensureClientID). It already rides PageURL as
	// ?cid=; it stays here for the launcher's diagnostics.
	ClientID   string `json:"clientId"`
	PageMarker string `json:"pageMarker"`
}

// LaunchOptions configures Launch.
type LaunchOptions struct {
	// Distro is the WSL distribution name (`-d <distro>` argument to
	// wsl.exe). Required.
	Distro string

	// BinaryPath is the absolute path inside the distro to the Linux
	// agent-overflow binary (e.g. /home/user/.local/bin/agent-overflow).
	// Required.
	BinaryPath string

	// ExtraArgs are appended after the bootstrap-mode flags. Two users:
	// tests injecting a known-good fixture script, and the launcher's
	// fresh-port retry passing "--" + ResetTransportPortFlag.
	ExtraArgs []string

	// StdoutPrefix overrides DefaultBootstrapPrefix. Empty falls back
	// to DefaultBootstrapPrefix.
	StdoutPrefix string

	// BootstrapIdleTimeout overrides how long the child may write nothing
	// before its bootstrap line. Zero falls back to
	// DefaultBootstrapIdleTimeout.
	BootstrapIdleTimeout time.Duration

	// CommandRunner overrides exec.CommandContext for testing. Empty
	// uses the real wsl.exe via the package's resolveCommand helper.
	CommandRunner CommandRunner

	// PassthroughEnv lists environment variable names to forward into
	// the WSL child via WSLENV. Names unset in this process are
	// skipped. Diagnostics like AGENT_OVERFLOW_PPROF ride this;
	// anything load-bearing belongs in explicit launch args instead.
	PassthroughEnv []string

	// MemoryLimitBytes applies a Linux RLIMIT_DATA boundary to the WSL
	// backend and its descendants. Windows Job Objects do not cross the
	// WSL namespace, so profiled harness launches need both this inherited
	// Linux limit and the launcher's Windows-side tree boundary.
	// Zero leaves the production launcher unchanged.
	MemoryLimitBytes uint64

	// UseParentJob skips the launcher's private Windows Job Object. Harness
	// Windows entrypoints put the launcher itself in one aggregate Job Object
	// first, so nesting a second job around wsl.exe would leave the WebView2
	// tree outside the same boundary and can fail on hosts without nested-job
	// support. The parent job still owns the child process lifetime.
	UseParentJob bool
}

const (
	// DefaultBootstrapIdleTimeout is the default value for
	// LaunchOptions.BootstrapIdleTimeout. A cold WSL2 VM takes over 20 s to
	// start its first process, and wsl.exe gives up on one that cannot start
	// after about 30 s with an error of its own, which is the one worth
	// showing. A backend finishing an interrupted restore before it binds
	// writes well within it.
	DefaultBootstrapIdleTimeout = 45 * time.Second
	// bootstrapCeiling bounds the wait for the bootstrap line however much
	// the child writes. A restore of a large database fits in it.
	bootstrapCeiling = 10 * time.Minute
)

// CommandRunner is the seam tests use to substitute a stub script for
// wsl.exe. Production callers leave it nil and the launcher uses
// exec.CommandContext("wsl.exe", ...).
type CommandRunner func(ctx context.Context, name string, args ...string) *exec.Cmd

// Launcher controls the lifetime of a wsl.exe child process. The
// concrete cleanup behaviour differs by host: on Windows the child is
// pinned to a Job Object so that closing the parent's handle terminates
// every descendant; on non-Windows hosts (where Launch errors out)
// Launcher exposes a no-op Stop so test code can construct the type.
type Launcher struct {
	cmd      *exec.Cmd
	platform platformLauncher

	// killChild is the belt-and-braces terminate Stop sends after the
	// platform close. A field only so tests can inject the refusal
	// Windows reports for a process the Job Object already killed; nil
	// means the real os.Process.Kill.
	killChild func() error

	stopOnce sync.Once
	stopErr  error
	waitMu   sync.Mutex
	waitDone chan struct{}
	waitErr  error
}

// platformLauncher is the host-specific cleanup hook. Windows installs
// a Job Object handle here; other hosts get an empty struct.
type platformLauncher interface {
	// adopt assigns the running child to the platform's containment
	// primitive. Called once after cmd.Start succeeds.
	adopt(cmd *exec.Cmd) error

	// close tears down the containment primitive, killing the child as
	// a side effect on Windows.
	close() error
}

// Wait blocks until the child process exits and returns its run error.
// It does not close the platform primitive; callers defer Stop separately.
// Concurrent or repeated calls share the same process result.
func (l *Launcher) Wait() error {
	if l.cmd == nil {
		return errors.New("wsllauncher: Launcher has no underlying command")
	}
	l.waitMu.Lock()
	if done := l.waitDone; done != nil {
		l.waitMu.Unlock()
		<-done
		return l.waitErr
	}
	l.waitDone = make(chan struct{})
	done := l.waitDone
	l.waitMu.Unlock()
	l.waitErr = l.cmd.Wait()
	close(done)
	return l.waitErr
}

func (l *Launcher) waitedProcess(err error) bool {
	if !errors.Is(err, syscall.EINVAL) {
		return false
	}
	// Windows Wait releases the process handle, so a later Kill returns EINVAL
	// instead of ErrProcessDone. Wait may still be publishing its result.
	l.waitMu.Lock()
	done := l.waitDone
	l.waitMu.Unlock()
	if done == nil {
		return false
	}
	<-done
	return l.cmd.ProcessState != nil
}

// Stop terminates the child. On Windows this closes the Job Object
// handle, which the kernel translates into a kill signal for every
// process assigned to it. Stop is idempotent — a second call returns
// the original error (or nil).
func (l *Launcher) Stop() error {
	l.stopOnce.Do(func() {
		var errs []error
		platformClosed := false
		if l.platform != nil {
			if err := l.platform.close(); err != nil {
				errs = append(errs, fmt.Errorf("close platform handle: %w", err))
			} else {
				platformClosed = true
			}
		}
		// On non-Windows hosts (where the Job Object doesn't exist), or
		// as a belt-and-braces follow-up on Windows, send a kill signal
		// directly.
		if l.cmd != nil && l.cmd.Process != nil {
			if err := l.killAfterPlatformClose(platformClosed); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			l.stopErr = errors.Join(errs...)
		}
	})
	return l.stopErr
}

// childExitConfirmWindow bounds how long a failed belt-and-braces Kill
// waits for proof that the child is already gone. A process the platform
// close killed is reaped in milliseconds; anything past this window is a
// process that is still running, which is the case whose Kill failure is
// worth reporting.
const childExitConfirmWindow = 2 * time.Second

// killAfterPlatformClose sends the direct kill and decides whether its
// failure means anything.
//
// os.ErrProcessDone is the documented sentinel for a child that has
// already exited, and waitedProcess covers the Windows variant where Wait
// released the handle first; errors.Is unwraps the platform-specific
// error chain so neither needs substring matching.
//
// Neither covers the ordinary Windows teardown. Closing the Job Object
// kills the child, and TerminateProcess against a process that is already
// dying answers ERROR_ACCESS_DENIED, so every window close logged
// "kill child: TerminateProcess: Access is denied" about a child the
// close had just successfully killed. The error names a permission
// problem that does not exist, and a reader chasing a real teardown
// failure has to rule it out first. So after a SUCCESSFUL platform close,
// a Kill failure is only reported for a process that is still alive:
// confirmed exit is the whole answer, and it is the same fact Wait
// already produces.
func (l *Launcher) killAfterPlatformClose(platformClosed bool) error {
	kill := l.killChild
	if kill == nil {
		kill = l.cmd.Process.Kill
	}
	err := kill()
	if err == nil || errors.Is(err, os.ErrProcessDone) || l.waitedProcess(err) {
		return nil
	}
	if platformClosed && l.childExited(childExitConfirmWindow) {
		return nil
	}
	return fmt.Errorf("kill child: %w", err)
}

// childExited reports whether the child was REAPED within the window:
// Wait returned and published its process state.
//
// It waits through Launcher.Wait rather than reading cmd.ProcessState
// directly: the production launcher already has a Wait in flight, and
// ProcessState is only safe to read once that Wait has closed its done
// channel (the same ordering waitedProcess relies on). A false answer
// means "not confirmed dead", never "confirmed alive", which is the safe
// direction for a caller that reports Kill failures on it.
func (l *Launcher) childExited(within time.Duration) bool {
	reaped := make(chan struct{})
	go func() {
		_ = l.Wait()
		close(reaped)
	}()
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case <-reaped:
		return l.cmd.ProcessState != nil
	case <-timer.C:
		return false
	}
}

// buildLaunchArgs assembles the wsl.exe argument vector for spawning the
// WSL-side backend.
//
// `--cd "~"` pins the backend's working directory to the distro user's
// home. Without it, wsl.exe defaults the Linux cwd to the *translated*
// Windows cwd — for the production launcher that's this .exe's install dir
// under /mnt/c, a slow 9p mount. A backend rooted there runs git probes on
// a Windows drive and trips WSL's git-performance notification. The backend
// also self-corrects on startup (relocateOffWindowsDriveMount in the root
// main package), but pinning here keeps it off the mount from the first
// instruction and covers the shell-env probe that runs before that
// correction.
//
// Order matters: wsl.exe options (--cd, -d) must precede `--exec`, after
// which everything is the Linux argv, passed VERBATIM to the executable.
// `--exec` rather than `--` is load-bearing: the `--` form joins the argv
// with spaces and re-parses it through the user's LOGIN shell, which
// destroys quoting and pre-expands `$` references in the memory-limit
// wrapper's script (a zsh login shell turns `exec "$@"` into `exec ""`).
// The backend never needed the login shell: it probes the login shell's
// PATH and TLS/proxy settings itself via internal/shellenv. After the command,
// `--print-url-fd 0` selects headless mode without overriding the backend's
// saved network bind. It hands {port, token} back over the stdout bootstrap
// sentinel: fd 0 here selects that stdout channel (writeBootstrap,
// readBootstrapLine) rather than an fd-3 pipe, which wsl.exe does not
// carry reliably.
func buildLaunchArgs(distro, binaryPath string, extraArgs []string) []string {
	return buildLaunchArgsWithMemoryLimit(distro, binaryPath, extraArgs, 0)
}

func buildLaunchArgsWithMemoryLimit(distro, binaryPath string, extraArgs []string, memoryLimitBytes uint64) []string {
	command := []string{binaryPath}
	if memoryLimitBytes > 0 {
		// The WSL Linux kernel is a separate resource namespace from the
		// Windows Job Object. Install the limit before exec so the backend
		// cannot allocate outside the boundary during startup. The backend
		// remains argv-identical after the wrapper, which preserves all of
		// its existing bootstrap and profile parsing.
		kib := memoryLimitBytes / 1024
		if kib == 0 {
			kib = 1
		}
		command = []string{
			"/bin/sh", "-c",
			`limit="$1"; shift; ulimit -d "$limit" || { printf '%s\n' 'harness containment: setrlimit(RLIMIT_DATA) failed' >&2; exit 125; }; exec "$@"`,
			"agent-overflow-memory-limit",
			fmt.Sprintf("%d", kib),
			binaryPath,
		}
	}
	args := []string{
		"--cd", "~",
		"-d", distro,
		"--exec",
		command[0],
	}
	args = append(args, command[1:]...)
	args = append(args, "--print-url-fd", "0")
	return append(args, extraArgs...)
}

// errBootstrapEOF is a child that ended its stdout, which it does by exiting,
// without a bootstrap line. Its stderr says why.
var errBootstrapEOF = errors.New("child closed stdout before printing bootstrap")

// awaitBootstrap reads a started child's two streams until its bootstrap
// line arrives. The wait ends once neither stream has carried a byte for
// idle, or after bootstrapCeiling, or with ctx. logLine receives every other
// line of the stream it names, for the child's lifetime.
//
// On an error the caller closes both streams, which ends their readers
// (readBootstrapLine). A child that exited has its stderr logged first.
func awaitBootstrap(ctx context.Context, stdout, stderr io.Reader, prefix string, idle time.Duration, logLine func(stream, line string)) (Bootstrap, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	heard := &lastHeard{started: time.Now()}
	var diagnostics, watch workgroup.Group
	diagnostics.Go(func() {
		drainStderr(heard.reader(stderr), func(line string) { logLine("stderr", line) })
	})
	watch.Go(func() { cancel(heard.wait(ctx, idle, bootstrapCeiling)) })
	bs, err := readBootstrapLine(ctx, heard.reader(stdout), prefix, func(line string) { logLine("stdout", line) })
	cancel(nil)
	watch.Wait()
	if errors.Is(err, errBootstrapEOF) {
		if waitErr := waitWithin(ctx, &diagnostics, childExitConfirmWindow); waitErr != nil {
			err = fmt.Errorf("%w, and its stderr is still open", err)
		}
	}
	return bs, err
}

// waitWithin waits for group's members for at most within, also once ctx
// ended.
func waitWithin(ctx context.Context, group *workgroup.Group, within time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), within)
	defer cancel()
	return group.WaitContext(ctx)
}

// lastHeard is when a child last wrote to a stream read through reader.
type lastHeard struct {
	started time.Time
	// after is the time from started to the last read that returned bytes.
	after atomic.Int64
}

func (h *lastHeard) reader(r io.Reader) io.Reader { return heardReader{r, h} }

type heardReader struct {
	io.Reader
	heard *lastHeard
}

func (r heardReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.heard.after.Store(int64(time.Since(r.heard.started)))
	}
	return n, err
}

// wait returns once nothing was heard for idle, or ceiling passed since the
// start, with an error that says which; or nil once ctx ended.
func (h *lastHeard) wait(ctx context.Context, idle, ceiling time.Duration) error {
	for {
		now := time.Since(h.started)
		quietAt := time.Duration(h.after.Load()) + idle
		switch {
		case now >= ceiling:
			return fmt.Errorf("the backend was still starting after %s", ceiling)
		case now >= quietAt:
			return fmt.Errorf("the backend wrote nothing for %s", idle)
		}
		if sleepContext(ctx, min(quietAt, ceiling)-now) != nil {
			return nil
		}
	}
}

// readBootstrapLine drains the child's stdout until either the
// bootstrap-prefixed line shows up (success) or ctx fires (timeout /
// child died). The non-bootstrap lines are forwarded to the dropFn
// callback so the caller can log them — useful for diagnosing a child
// that died before printing the bootstrap.
//
// We read by line rather than buffering the whole stream because the
// child keeps running after handing off the bootstrap, so we must not
// block on stdout EOF.
//
// After the bootstrap line is consumed the scanner goroutine does NOT
// stop: it hands the rest of the stream to the same lifetime drain
// stderr gets. A stdout nobody reads fills the OS pipe buffer, and the
// next library that writes there (cgo/GTK chatter, chromedp, a stray
// Println) blocks the whole backend in write(2) with no error anywhere.
// Draining continues on the same scanner rather than a fresh reader so
// the bytes it already buffered past the sentinel are not lost.
//
// Goroutine ownership contract: when ctx fires while scanner.Scan() is
// blocked, this function returns immediately but the scanner goroutine
// is still parked inside the underlying Read. The CALLER is responsible
// for closing the underlying reader (e.g. cmd.StdoutPipe()) on the
// timeout path so the parked Read returns and the goroutine exits.
// Without that close, the goroutine leaks for the lifetime of the
// process — which on a stuck-child boot can be the entire launcher
// session. On the success path the goroutine lives on purpose: it ends
// when the child's stdout reaches EOF or the pipe is closed.
func readBootstrapLine(ctx context.Context, r io.Reader, prefix string, dropFn func(string)) (Bootstrap, error) {
	type result struct {
		bs  Bootstrap
		err error
	}
	resCh := make(chan result, 1)

	go func() {
		scanner := newStreamScanner(r)
		for {
			// Cheap pre-check before each Scan iteration so a steady
			// stream of non-bootstrap lines (think log spew) yields to
			// ctx cancellation between lines. Scan itself is blocking;
			// caller-side Close is what unparks an in-flight Read.
			select {
			case <-ctx.Done():
				resCh <- result{err: fmt.Errorf("read child stdout: %w", context.Cause(ctx))}
				return
			default:
			}

			if !scanner.Scan() {
				break
			}
			line := scanner.Text()
			if !strings.HasPrefix(line, prefix) {
				if dropFn != nil {
					dropFn(withoutBootstrap(line))
				}
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			// The record holds the session token, so neither it nor a
			// decoder's quote of it goes into an error.
			var bs Bootstrap
			if json.Unmarshal([]byte(payload), &bs) != nil {
				resCh <- result{err: fmt.Errorf("decode bootstrap: a record of %d bytes is not the JSON expected", len(payload))}
				return
			}
			if bs.Port <= 0 || bs.Token == "" || bs.PageURL == "" {
				resCh <- result{err: fmt.Errorf("invalid bootstrap: port %d, token present %t, page url present %t",
					bs.Port, bs.Token != "", bs.PageURL != "")}
				return
			}
			resCh <- result{bs: bs}
			drainStream(scanner, r, "stdout", dropFn)
			return
		}
		if err := scanner.Err(); err != nil {
			resCh <- result{err: fmt.Errorf("read child stdout: %w", err)}
			return
		}
		resCh <- result{err: errBootstrapEOF}
	}()

	select {
	case <-ctx.Done():
		return Bootstrap{}, fmt.Errorf("waiting for bootstrap: %w", context.Cause(ctx))
	case r := <-resCh:
		return r.bs, r.err
	}
}

// ReadBootstrapForTest is the package-external entry point into the
// bootstrap-line parser. It exists so tests in package main (which
// owns writeBootstrap) can drive the round-trip without re-importing
// the launcher's private helper. Production callers go through Launch.
//
// The contract matches readBootstrapLine: caller must close the
// reader to unblock the scanner if ctx fires.
func ReadBootstrapForTest(ctx context.Context, r io.Reader, prefix string) (Bootstrap, error) {
	return readBootstrapLine(ctx, r, prefix, nil)
}

// newStreamScanner returns the line scanner both child streams are read
// through, which decodes each line (wslLines). The 64 KiB line buffer is
// far more than the bootstrap line needs (port + token < 200 bytes); capping
// it explicitly means a child that floods a stream without a newline can't
// OOM the launcher.
func newStreamScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 64*1024)
	scanner.Split(new(wslLines).split)
	return scanner
}

// drainStream consumes the rest of a child stream for the lifetime of the
// child, forwarding whole lines to dropFn. label names the stream in the
// fallback log line.
//
// It never gives up on the stream while the stream is still open. An
// undrained pipe is not a lost log line: once the OS buffer fills, the
// child blocks inside write(2) forever, with no error raised on either
// side. So when the line scanner stops early — a line longer than its cap
// (bufio.ErrTooLong) or a transient read error — the remaining bytes are
// discarded instead, and the downgrade from "logged" to "discarded" is
// itself logged. A closed stream is the one clean stop: nothing can block
// on a pipe that no longer exists.
func drainStream(scanner *bufio.Scanner, r io.Reader, label string, dropFn func(string)) {
	for scanner.Scan() {
		if dropFn != nil {
			dropFn(withoutBootstrap(scanner.Text()))
		}
	}
	err := scanner.Err()
	if err == nil || errors.Is(err, os.ErrClosed) {
		return
	}
	log.Printf("wsllauncher: %s line scan stopped (%v); discarding the rest of the stream", label, err)
	if _, err := io.Copy(io.Discard, r); err != nil && !errors.Is(err, os.ErrClosed) {
		log.Printf("wsllauncher: %s discard drain ended: %v", label, err)
	}
}

// drainStderr forwards every stderr line through dropFn until the stream
// ends. Runs in its own goroutine for the lifetime of the child.
func drainStderr(r io.Reader, dropFn func(string)) {
	if r == nil {
		return
	}
	drainStream(newStreamScanner(r), r, "stderr", dropFn)
}
