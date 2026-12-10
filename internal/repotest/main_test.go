// Package repotest holds the tests of the repository's scripts, packaging and
// release configuration: shell scripts run under signals, the Android smoke
// and emulator scripts against fakes, the macOS bundle packager and the
// release workflow's artifact contract. They read and run files by their
// slash path from the checkout's root through reporoot. Static checks of the
// Go source belong in internal/treecheck.
package repotest

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"

	"agent-overflow/internal/testutil/providerpath"
)

func TestMain(m *testing.M) {
	os.Exit(providerpath.Run(m))
}

// closeForTest closes c and fails the test on a close error. A handle the
// test already closed is not a failure, so a cleanup may close what the
// test body closed first.
func closeForTest(t testing.TB, what string, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, net.ErrClosed) {
		t.Errorf("close %s: %v", what, err)
	}
}

// stopChildForTest kills a child that may still be running and reaps it.
// The exit status the kill causes is expected; any other wait error fails
// the test.
func stopChildForTest(t testing.TB, child *exec.Cmd) {
	t.Helper()
	if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("stop %s: %v", child.Path, err)
	}
	var exit *exec.ExitError
	if err := child.Wait(); err != nil && !errors.As(err, &exit) {
		t.Errorf("reap %s: %v", child.Path, err)
	}
}
