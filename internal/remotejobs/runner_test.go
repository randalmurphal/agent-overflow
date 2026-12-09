package remotejobs

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil/providerpath"
	"github.com/google/uuid"
)

// The test binary is the only executable these tests run. AO_TEST_REMOTE_HELPER
// selects a role; storetest.Run never sees a helper invocation.
func TestMain(m *testing.M) {
	if role := os.Getenv("AO_TEST_REMOTE_HELPER"); role != "" {
		os.Exit(remoteHelper(role))
	}
	os.Exit(providerpath.Guard(func() int { return storetest.Run(m) }))
}

func remoteHelper(role string) int {
	switch role {
	case "leave-child":
		// A command that detaches a worker and exits at once: the shape of
		// `sh -c 'server &'`. The worker keeps writing so the pipe stays open.
		// The worker reports on its fd 3 once it has written, so the leader
		// leaves only after the worker's output is in the pipe: the test then
		// proves the pipe stayed AO's after the leader exited.
		ready, readyWrite, err := os.Pipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "AO_TEST_REMOTE_HELPER=worker")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		child.ExtraFiles = []*os.File{readyWrite}
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		if err := readyWrite.Close(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		if _, err := ready.Read(make([]byte, 1)); err != nil {
			fmt.Fprintln(os.Stderr, "worker never reported:", err)
			return 3
		}
		fmt.Println("leader-done")
		return 0
	case "worker":
		fmt.Println("worker-started")
		ready := os.NewFile(3, "ready")
		if _, err := ready.Write([]byte{1}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		if err := ready.Close(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		// The leftover sweep stops the worker; this bounds the life of one it
		// failed to stop.
		time.Sleep(30 * time.Second)
		return 0
	}
	fmt.Fprintln(os.Stderr, "unknown helper role")
	return 2
}

func helperArgv(t *testing.T, role string) ([]string, func() []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the destination runner never executes on Windows")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	env := func() []string {
		return []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "AO_TEST_REMOTE_HELPER=" + role}
	}
	return []string{binary}, env
}

// The manager reports the sweep on the receipt without changing the result,
// and the script cleanup still happens after the leftover stop.
func TestManagerRecordsLeftoverWarningOnSuccessfulReceipt(t *testing.T) {
	t.Parallel()
	argv, env := helperArgv(t, "leave-child")
	m, _ := logManager(t, logOptions(t, 1<<20), ProcessRunner(procutiltest.Reaper(), env))
	r := request()
	r.Argv = argv
	r.TimeoutSeconds = 0
	if _, err := m.Start("owner", uuid.NewString(), t.TempDir(), r); err != nil {
		t.Fatal(err)
	}
	got := settled(t, m, r.ID)
	if got.State != "succeeded" || got.ExitCode != 0 || !strings.Contains(got.Warning, "background processes") || !strings.Contains(got.Output, "worker-started") {
		t.Fatalf("receipt: %+v", got)
	}
	entries, err := os.ReadDir(m.logs.options.LogDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "script-") {
			t.Fatalf("script retained: %s", filepath.Join(m.logs.options.LogDir, entry.Name()))
		}
	}
}
