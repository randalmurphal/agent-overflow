package sshsetup

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"unicode"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/workgroup"
)

// DefaultBinary is the remote executable a request names when it names none.
// It is looked up on the remote PATH and then at the fixed install locations
// in the probe script, because a non-interactive SSH command does not read
// the login files that usually add ~/.local/bin or Homebrew to PATH.
const DefaultBinary = "agent-overflow"

// installedBinary is where an SSH install publishes the headless binary,
// relative to the remote home.
const installedBinary = ".local/bin/agent-overflow"

// Request names one SSH host and the setup a person agreed to. Each setup
// choice is applied only when the probe the flow runs first shows it is
// needed.
type Request struct {
	Target string `json:"target"`
	// Binary is the remote executable: a command name (looked up remotely),
	// "~/path" under the remote home, or a path. Empty means DefaultBinary.
	Binary string `json:"binary"`
	// InstallBinary installs the verified headless Linux amd64 binary to
	// ~/.local/bin/agent-overflow when none is installed.
	InstallBinary bool `json:"installBinary,omitempty"`
	// InstallService installs the background service when none is.
	InstallService bool `json:"installService,omitempty"`
	// EnableLinger runs `loginctl enable-linger` so a Linux service keeps
	// running after logout.
	EnableLinger bool `json:"enableLinger,omitempty"`
	// LAN opens the remote backend to its local network while pairing.
	LAN bool `json:"lan,omitempty"`
	// Tailnet joins the remote backend to the owner's tailnet.
	Tailnet bool `json:"tailnet,omitempty"`
}

// Runner runs one remote command on an SSH target. stdin may be nil.
type Runner interface {
	Run(ctx context.Context, target, command string, stdin io.Reader, stdout, stderr io.Writer) error
}

// OSRunner runs the system ssh client with this desktop's SSH configuration
// and keys.
type OSRunner struct{}

// remoteBinary is a parsed Request.Binary. The probe and every command pass
// it to the remote script as data: mode selects how the script resolves
// value, and nothing in it is ever parsed as shell text.
type remoteBinary struct {
	mode  string // "name", "home" or "path"
	value string
}

var installedRemoteBinary = remoteBinary{mode: "home", value: installedBinary}

func validTarget(target string) error {
	if target == "" || len(target) > 255 || strings.HasPrefix(target, "-") {
		return errors.New("enter an SSH host or configured alias")
	}
	for _, ch := range target {
		if !unicode.IsLetter(ch) && !unicode.IsDigit(ch) && !strings.ContainsRune("@._-:[]", ch) {
			return errors.New("SSH host must contain only a host, user@host, or configured alias")
		}
	}
	return nil
}

func parseBinary(binary string) (remoteBinary, error) {
	binary = strings.TrimSpace(binary)
	if binary == "" {
		binary = DefaultBinary
	}
	if len(binary) > 4096 || strings.ContainsAny(binary, "\x00\r\n") {
		return remoteBinary{}, errors.New("enter the remote Agent Overflow executable path")
	}
	switch {
	case strings.HasPrefix(binary, "~/"):
		if len(binary) == 2 {
			return remoteBinary{}, errors.New("enter the remote Agent Overflow executable path")
		}
		return remoteBinary{mode: "home", value: binary[2:]}, nil
	case strings.HasPrefix(binary, "~"):
		return remoteBinary{}, errors.New("name the executable as ~/path, an absolute path or a command name")
	case strings.HasPrefix(binary, "-"):
		return remoteBinary{}, errors.New("the remote executable cannot start with -")
	case !strings.Contains(binary, "/"):
		return remoteBinary{mode: "name", value: binary}, nil
	}
	return remoteBinary{mode: "path", value: binary}, nil
}

func validate(request Request) (remoteBinary, error) {
	if err := validTarget(request.Target); err != nil {
		return remoteBinary{}, err
	}
	return parseBinary(request.Binary)
}

// The remote scripts run under `sh -c` with their inputs as positional
// arguments, so the user's login shell parses only one quoted word per
// argument. Each script is one line with no backslash or "!", which every
// common login shell (sh, bash, zsh, fish, csh) passes through unchanged
// inside single quotes. None evaluates its input, sources a login file, takes
// a URL or runs sudo.

// resolveScript sets $bin from the first two arguments and shifts them away.
const resolveScript = `say() { printf "%s" "$*"; echo; }; bin=""; ` +
	`case "$1" in home) bin="$HOME/$2";; path) bin="$2";; ` +
	`name) bin=$(command -v "$2" 2>/dev/null); case "$bin" in /*) ;; *) bin="";; esac; ` +
	`if [ -z "$bin" ] && [ "$2" = agent-overflow ]; then ` +
	`for c in "$HOME/.local/bin/agent-overflow" /opt/homebrew/bin/agent-overflow "/Applications/Agent Overflow.app/Contents/MacOS/Agent Overflow"; do ` +
	`if [ -e "$c" ]; then bin="$c"; break; fi; done; fi;; esac; shift 2; `

// cliScript runs the resolved executable with the remaining arguments.
const cliScript = resolveScript +
	`[ -n "$bin" ] || { echo "Agent Overflow is not installed on this computer." >&2; exit 127; }; exec "$bin" "$@"`

// probeScript reports the host and the executable as key=value lines. It
// asks the executable only for `help`, a CLI verb in every release: an
// older release would boot its desktop app for a verb it does not know.
const probeScript = resolveScript +
	`say "os=$(uname -s 2>/dev/null)"; say "arch=$(uname -m 2>/dev/null)"; ` +
	`if [ -e /proc/sys/fs/binfmt_misc/WSLInterop ] || grep -qi microsoft /proc/sys/kernel/osrelease 2>/dev/null; then say wsl=yes; fi; ` +
	`if command -v loginctl >/dev/null 2>&1; then say "linger=$(loginctl show-user "$(id -un)" --property=Linger 2>/dev/null)"; fi; ` +
	`[ -n "$bin" ] || { say binary=missing; exit 0; }; say "path=$bin"; ` +
	`[ -e "$bin" ] || { say binary=missing; exit 0; }; [ -d "$bin" ] && { say binary=missing; exit 0; }; ` +
	`[ -x "$bin" ] || { say binary=permission_denied; exit 0; }; ` +
	`out=$("$bin" help 2>&1); rc=$?; say "exec=$rc"; ` +
	`case "$out" in *"network tailnet enable"*) say cli=yes;; *) say cli=no; ` +
	`case "$rc" in 126|127) say "detail=$(printf "%s" "$out" | head -c 400 | tr -s "[:space:]" " ")";; esac; exit 0;; esac; ` +
	`say "service=$("$bin" service status --json 2>/dev/null | tail -n 1)"; ` +
	`say "network=$("$bin" network status --json 2>/dev/null | tail -n 1)"`

// installScript receives the artifact on stdin, checks it against the
// sha256 in $1 and publishes it at ~/.local/bin/agent-overflow without
// replacing anything there: the private temp file sits in the same
// directory and `ln` refuses an existing name.
const installScript = `sum="$1"; dir="$HOME/.local/bin"; dest="$dir/agent-overflow"; ` +
	`[ -e "$dest" ] && { echo "$dest already exists." >&2; exit 3; }; ` +
	`mkdir -p "$dir" || exit 1; tmp=$(mktemp "$dir/.agent-overflow.tmp.XXXXXX") || exit 1; ` +
	`fail() { rm -f "$tmp"; exit "$1"; }; cat > "$tmp" || fail 1; ` +
	`got=$( { sha256sum "$tmp" 2>/dev/null || shasum -a 256 "$tmp"; } | cut -d " " -f 1); ` +
	`[ "$got" = "$sum" ] || { echo "The received file does not match its published checksum." >&2; fail 4; }; ` +
	`chmod 0755 "$tmp" || fail 1; ln "$tmp" "$dest" || fail 3; rm -f "$tmp"`

// lingerScript lets the user's services outlive their login sessions.
const lingerScript = `loginctl enable-linger "${USER:-$(id -un)}"`

// LingerCommand is the command a person runs on the remote computer when
// setup could not enable lingering itself.
const LingerCommand = `loginctl enable-linger "$USER"`

func remoteCommand(script string, args ...string) string {
	var b strings.Builder
	b.WriteString("sh -c ")
	b.WriteString(stringsx.ShellQuote(script))
	b.WriteString(" ao-setup")
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(stringsx.ShellQuote(arg))
	}
	return b.String()
}

func probeCommand(binary remoteBinary) string {
	return remoteCommand(probeScript, binary.mode, binary.value)
}

func cliCommand(binary remoteBinary, args ...string) string {
	return remoteCommand(cliScript, append([]string{binary.mode, binary.value}, args...)...)
}

func installCommand(sha256 string) string { return remoteCommand(installScript, sha256) }

func lingerCommand() string { return remoteCommand(lingerScript) }

// pairCommand runs the remote pairing console. network, when set, is the
// network the invitation's address must be on; lan also turns LAN access on.
func pairCommand(binary remoteBinary, lan bool, network string) string {
	args := []string{"pair", "--json", "--class", "desktop", "--wait", "30s"}
	if lan {
		args = append(args, "--lan")
	}
	if network != "" {
		args = append(args, "--network", network)
	}
	return cliCommand(binary, args...)
}

// Arguments is the ssh argv for one remote command. Host keys must already be
// known, no prompt can appear, and nothing is forwarded either way. A shared
// control connection is never used or offered: it would carry the command
// over a master whose host key was accepted under other options.
func Arguments(target, command string) ([]string, error) {
	if err := validTarget(target); err != nil {
		return nil, err
	}
	return []string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2", "-o", "PermitLocalCommand=no",
		"-o", "ClearAllForwardings=yes", "-o", "ForwardAgent=no", "-o", "ForwardX11=no",
		"-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "ControlPersist=no",
		"-o", "RemoteCommand=none", "--", target, command}, nil
}

func (OSRunner) Run(ctx context.Context, target, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	if testing.Testing() {
		return errors.New("tests must inject an SSH runner")
	}
	args, err := Arguments(target, command)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ssh", args...)
	procutil.ConfigureGroup(cmd)
	return runCommand(cmd, stdin, stdout, stderr)
}

// runCommand runs cmd to its exit. exec copies a stdin that is not a file on
// a goroutine Wait joins, and that copy stays blocked on a pipe the caller
// keeps open for a confirmation the remote never asks for once it has exited.
// So the copy runs here, outside Wait, and a stdin that can be closed is
// closed once the process exits, which ends the copy.
func runCommand(cmd *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if file, ok := stdin.(*os.File); ok || stdin == nil {
		if ok {
			cmd.Stdin = file
		}
		return cmd.Run()
	}
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var copying workgroup.Group
	copying.Go(func() {
		_, _ = io.Copy(pipe, stdin)
		_ = pipe.Close()
	})
	err = cmd.Wait()
	if closer, ok := stdin.(io.Closer); ok {
		_ = closer.Close()
	}
	copying.Wait()
	return err
}
