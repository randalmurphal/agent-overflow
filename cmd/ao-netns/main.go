// Command ao-netns runs a program inside the test namespace from
// internal/netisolate: loopback plus a private LAN interface and no route
// off it, a private temp directory (in RAM when the host can afford it),
// and the lowest CPU priority. The Make test targets run `go test` and the
// frontend test scripts under it, so no test reaches the host network. The
// go command's own work directory goes to a per-run directory on disk,
// removed once the run's last process has exited.
//
//	ao-netns <program> [args...]
//
// It passes stdio, the working directory and the environment through, exits
// with the program's status (128+N when signal N ended it), and forwards the
// signals a test runner sends, including SIGQUIT, which `go test` sends a
// timed-out test binary for a stack dump. When ao-netns itself is killed,
// the program gets SIGTERM. A host that refuses unprivileged user
// namespaces fails the run; nothing falls back to the host network. On
// non-Linux hosts the program runs directly.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"

	"agent-overflow/internal/netisolate"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == netisolate.HelperArg {
		os.Exit(netisolate.RunHelper(os.Args[2:], os.Stderr))
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// forwarded are the signals a test runner or terminal sends to the process
// it started, which is this one rather than the program.
var forwarded = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	diag := &diagnostics{w: stderr}
	code := runIsolated(args, stdin, stdout, stderr, diag)
	if code == 0 && diag.failed() != nil {
		return 1
	}
	return code
}

// diagnostics writes ao-netns's own lines to stderr. The first failed
// write is kept so run fails a success it could not report. Safe for the
// signal-forwarding goroutine.
type diagnostics struct {
	w   io.Writer
	mu  sync.Mutex
	err error
}

func (d *diagnostics) println(args ...any) {
	_, err := fmt.Fprintln(d.w, args...)
	if err == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		d.err = err
	}
}

func (d *diagnostics) failed() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

func runIsolated(args []string, stdin io.Reader, stdout, stderr io.Writer, diag *diagnostics) int {
	// The program's parent-death signal fires when the thread that starts it
	// exits (netisolate.Command); this one lasts until the program is waited for.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if len(args) == 0 {
		diag.println("usage: ao-netns <program> [args...]")
		return 2
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		diag.println("ao-netns:", err)
		return 127
	}
	command := exec.Command(path, args[1:]...)
	command.Args[0] = args[0]
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	release, err := netisolate.Command(command, stderr)
	if err != nil {
		diag.println("ao-netns:", err)
		return 1
	}
	// Runs after the program has exited, whatever ended it; a signal
	// reaches the program, not this process.
	defer func() {
		if err := release(); err != nil {
			diag.println("ao-netns:", err)
		}
	}()

	signals := make(chan os.Signal, len(forwarded))
	signal.Notify(signals, forwarded...)
	defer signal.Stop(signals)
	if err := command.Start(); err != nil {
		diag.println("ao-netns: start in an isolated network namespace (unprivileged user namespaces must be enabled):", err)
		return 1
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-signals:
				if err := command.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
					diag.println("ao-netns: forward", sig, "to the program:", err)
				}
			case <-done:
				return
			}
		}
	}()
	err = command.Wait()
	close(done)
	return exitStatus(err, diag)
}

func exitStatus(err error, diag *diagnostics) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		diag.println("ao-netns:", err)
		return 1
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exitErr.ExitCode()
}
