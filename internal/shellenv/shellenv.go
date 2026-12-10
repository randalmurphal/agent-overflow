// Package shellenv probes the user's login shell for PATH and the TLS
// certificate and proxy variables, and merges the result into the running
// process's environment.
//
// Why: when this binary is launched outside an interactive terminal
// (the WSL-side backend spawned by `wsl.exe -d <distro> -- <bin>`, a
// macOS .app double-clicked from Finder, or a Linux desktop entry), the
// inherited PATH is the minimal default the OS hands out, not the
// PATH the user's shell builds via .profile / .bashrc / .zshrc. As a
// result, exec.LookPath misses everything installed via nvm, asdf,
// volta, ~/.local/bin, ~/.npm-global/bin, and so on.
//
// The same gap hides certificate and proxy settings a TLS-inspecting
// network needs (SSL_CERT_FILE, NODE_EXTRA_CA_CERTS, HTTPS_PROXY, ...), so
// child processes such as uv or Python requests fail where the user's
// terminal works.
//
// Probe the user's login-interactive shell, merge its PATH entries into
// the inherited environment, and import those variables where the process
// has none of its own.
//
// Sync runs once at startup. RefreshPath is the one later re-probe, run
// when a person asks to refresh installed tools: it recomputes PATH alone
// against the PATH the process was launched with. Errors are best-effort:
// callers report them and proceed with the unmodified PATH. Nothing here
// should ever block startup.
package shellenv

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"
)

// UserShell is the shell a terminal or a composer command runs under: the
// person's $SHELL, or /bin/sh when the environment names none.
func UserShell() string {
	if shell := strings.TrimSpace(os.Getenv("SHELL")); shell != "" {
		return shell
	}
	return "/bin/sh"
}

// probeTimeout caps the shell probe. Bash startup with nvm / asdf
// sourced is typically 100-300 ms; 5 s leaves room for slow disks and
// pathological rc files without making startup feel hung when the
// shell never returns.
const probeTimeout = 5 * time.Second

// probeDrainGrace is how long a probe waits, after its shell exits, for
// whatever the rc files started to let go of its output.
const probeDrainGrace = time.Second

// RefreshTimeout bounds one RefreshPath: a probe of $SHELL and of each
// fallback shell (at most two), each with its drain.
const RefreshTimeout = 3 * (probeTimeout + probeDrainGrace)

// Sync probes the user's login shell, merges its PATH into
// os.Getenv("PATH"), imports the certificate and proxy variables the
// process lacks, and adds loopback to NO_PROXY when a proxy is set. It is a no-op on Windows (the Windows .exe
// launcher in cmd/agent-overflow-windows never spawns provider
// children: providers run inside the WSL Linux backend, where this
// package is doSync()'d on startup).
//
// Best-effort: any failure (no shell, shell exited non-zero, sentinel
// markers missing, etc.) returns an error and leaves PATH and the imported
// variables untouched; the NO_PROXY loopback entries are still added.
// Callers should log and proceed.
func Sync(ctx context.Context) error {
	return doSync(ctx)
}

// ErrNotSynced is RefreshPath's refusal in a process whose boot did not read
// the login shell (a harness, soak or frontend-only boot): such a process
// promises to resolve no real tooling, and it has no launch PATH to merge
// against.
var ErrNotSynced = errors.New("this computer did not read its login shell at startup")

// PathRefresh is what one RefreshPath changed: whether PATH changed at all,
// reordering included, and how many entries it added and removed. The
// entries themselves stay on this computer.
type PathRefresh struct {
	Changed bool
	Added   int
	Removed int
}

// launch is the PATH the process was started with, captured by the first
// Sync before it merged anything in. RefreshPath merges against it, so an
// entry a removed tool left behind leaves PATH again and a profile that
// extends PATH (PATH=$PATH:...) never folds an earlier merge back in. mu
// also serializes refreshes: one probe at a time, each from the same base.
var launch struct {
	mu       sync.Mutex
	captured bool
	path     string
}

// captureLaunchPath records the launch PATH once, before Sync changes it.
func captureLaunchPath(path string) {
	launch.mu.Lock()
	defer launch.mu.Unlock()
	if !launch.captured {
		launch.captured, launch.path = true, path
	}
}

// RefreshPath probes the login shell again and sets PATH to its entries
// followed by the launch PATH's. It changes nothing else: the certificate
// and proxy variables Sync imported, and processes already running, keep
// what they have; every child started afterwards inherits the new PATH. On
// any failure PATH is left as it was. Concurrent calls run one after
// another. It refuses with ErrNotSynced when Sync never ran. On Windows it
// changes nothing and reports no change, like Sync.
func RefreshPath(ctx context.Context) (PathRefresh, error) {
	if !refreshesPath {
		return PathRefresh{}, nil
	}
	launch.mu.Lock()
	defer launch.mu.Unlock()
	if !launch.captured {
		return PathRefresh{}, ErrNotSynced
	}
	return refreshPath(ctx, launch.path)
}
