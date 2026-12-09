//go:build darwin

package devscan

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"
)

// lsof prints both wildcards as `*:port`; the `t` field of the same file
// record is what says which family a wildcard is.
func TestParseLSOFCarriesTheAddressThatReachesEachSocket(t *testing.T) {
	output := "p100\ncnode\nf10\ntIPv4\nn*:3000\nf11\ntIPv6\nn*:3001\nf12\ntIPv4\nn127.0.0.1:3002\nf13\ntIPv6\nn[::1]:3003\nf14\ntIPv4\nn192.168.1.2:3004\n"
	want := map[int]netip.Addr{
		3000: netip.MustParseAddr("127.0.0.1"),
		3001: netip.IPv6Loopback(),
		3002: netip.MustParseAddr("127.0.0.1"),
		3003: netip.IPv6Loopback(),
	}
	got := parseLSOF(output)
	if len(got) != len(want) {
		t.Fatalf("listeners = %+v, want ports %v", got, want)
	}
	for _, l := range got {
		if l.PID != 100 || l.Comm != "node" || l.Addr != want[l.Port] {
			t.Errorf("listener = %+v, want pid 100, node, addr %v", l, want[l.Port])
		}
	}
}

func TestParseLSOFCWDsExtractsWorkingDirectories(t *testing.T) {
	output := "p100\nfcwd\nn/tmp/ws-a/app\np200\nfcwd\nn/Users/dev/project with spaces\n"
	got := parseLSOFCWDs(output)
	if got[100] != "/tmp/ws-a/app" {
		t.Fatalf("pid 100 cwd = %q, want /tmp/ws-a/app", got[100])
	}
	if got[200] != "/Users/dev/project with spaces" {
		t.Fatalf("pid 200 cwd = %q, want /Users/dev/project with spaces", got[200])
	}
}

func TestInterpretEnumeratorResultDistinguishesEmptyLSOFFromErrors(t *testing.T) {
	exitOneEmpty := errors.New("exit status 1")
	isEmpty := func(err error) bool { return errors.Is(err, exitOneEmpty) }

	// lsof exit status 1 with empty stdout and empty stderr means no matching sockets.
	out, err := interpretEnumeratorResultWith(nil, nil, exitOneEmpty, true, isEmpty)
	if err != nil || out != "" {
		t.Fatalf("empty lsof exit 1 = (%q, %v), want (\"\", nil)", out, err)
	}

	// lsof timeout/cancellation fails even if partial stdout was written before kill.
	out, err = interpretEnumeratorResultWith(context.DeadlineExceeded, []byte("p100\n"), exitOneEmpty, true, isEmpty)
	if !errors.Is(err, context.DeadlineExceeded) || out != "" {
		t.Fatalf("timed-out lsof = (%q, %v), want DeadlineExceeded", out, err)
	}

	// lsof exit with non-empty stderr or other exec error is a real failure.
	out, err = interpretEnumeratorResultWith(nil, nil, exec.ErrNotFound, true, isEmpty)
	if !errors.Is(err, exec.ErrNotFound) || out != "" {
		t.Fatalf("missing lsof = (%q, %v), want ErrNotFound", out, err)
	}

	// lsof exit 1 with partial stdout and no timeout keeps the output.
	out, err = interpretEnumeratorResultWith(nil, []byte("p100\n"), exitOneEmpty, true, isEmpty)
	if err != nil || out != "p100\n" {
		t.Fatalf("partial lsof = (%q, %v), want (\"p100\\n\", nil)", out, err)
	}

	// ps (allowEmptyExitOne=false) must treat exit 1 as a failure.
	out, err = interpretEnumeratorResultWith(nil, nil, exitOneEmpty, false, isEmpty)
	if !errors.Is(err, exitOneEmpty) || out != "" {
		t.Fatalf("ps exit 1 = (%q, %v), want exitOneEmpty", out, err)
	}

	// Non-ExitError and stderr-bearing ExitError are never treated as empty lsof.
	if isEmptyLSOFExit(exec.ErrNotFound) {
		t.Fatal("isEmptyLSOFExit(ErrNotFound) = true, want false")
	}
	if isEmptyLSOFExit(&exec.ExitError{Stderr: []byte("lsof: permission denied")}) {
		t.Fatal("isEmptyLSOFExit with stderr = true, want false")
	}
}

func TestEnumerateListenersRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := enumerateListeners(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("enumerateListeners(canceled) = %v, want context.Canceled", err)
	}
	if cwds, err := readListenerCWDs(ctx, []listener{{PID: 100}}); !errors.Is(err, context.Canceled) || cwds != nil {
		t.Fatalf("readListenerCWDs(canceled) = (%v, %v), want (nil, context.Canceled)", cwds, err)
	}
}

// TestRunEnumeratorRealExitCodes exercises runEnumerator and isEmptyLSOFExit
// against real subprocess *exec.ExitError values using the test binary itself
// as a hermetic helper (never invoking lsof or ps).
func TestRunEnumeratorRealExitCodes(t *testing.T) {
	helperArgs := func(mode string) []string {
		return []string{"-test.run=^TestDevscanEnumeratorHelperProcess$", "--", mode}
	}
	t.Setenv("GO_WANT_DEVSCAN_HELPER_PROCESS", "1")

	t.Run("lsof exit 1 with empty stdout and stderr returns empty without error", func(t *testing.T) {
		out, err := runEnumerator(t.Context(), true, os.Args[0], helperArgs("exit1-empty")...)
		if err != nil || out != "" {
			t.Fatalf("runEnumerator(exit1-empty) = (%q, %v), want (\"\", nil)", out, err)
		}
	})

	t.Run("lsof exit 1 with stderr fails", func(t *testing.T) {
		out, err := runEnumerator(t.Context(), true, os.Args[0], helperArgs("exit1-stderr")...)
		if err == nil || out != "" {
			t.Fatalf("runEnumerator(exit1-stderr) = (%q, %v), want error", out, err)
		}
	})

	t.Run("lsof exit 2 with empty stderr fails", func(t *testing.T) {
		out, err := runEnumerator(t.Context(), true, os.Args[0], helperArgs("exit2-empty")...)
		if err == nil || out != "" {
			t.Fatalf("runEnumerator(exit2-empty) = (%q, %v), want error", out, err)
		}
	})

	t.Run("ps exit 1 with empty stdout and stderr fails", func(t *testing.T) {
		out, err := runEnumerator(t.Context(), false, os.Args[0], helperArgs("exit1-empty")...)
		if err == nil || out != "" {
			t.Fatalf("runEnumerator(ps exit1-empty) = (%q, %v), want error", out, err)
		}
	})

	t.Run("lsof exit 1 with partial stdout keeps output", func(t *testing.T) {
		out, err := runEnumerator(t.Context(), true, os.Args[0], helperArgs("exit1-stdout")...)
		if err != nil || out != "p100\n" {
			t.Fatalf("runEnumerator(exit1-stdout) = (%q, %v), want (\"p100\\n\", nil)", out, err)
		}
	})

	t.Run("context timeout returns DeadlineExceeded even after partial stdout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		out, err := runEnumerator(ctx, true, os.Args[0], helperArgs("partial-then-hang")...)
		if !errors.Is(err, context.DeadlineExceeded) || out != "" {
			t.Fatalf("runEnumerator(timeout) = (%q, %v), want DeadlineExceeded", out, err)
		}
	})
}

func TestDevscanEnumeratorHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DEVSCAN_HELPER_PROCESS") != "1" {
		return
	}
	mode := ""
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	switch mode {
	case "exit1-empty":
		os.Exit(1)
	case "exit1-stderr":
		fmt.Fprintln(os.Stderr, "lsof: permission denied")
		os.Exit(1)
	case "exit2-empty":
		os.Exit(2)
	case "exit1-stdout":
		fmt.Print("p100\n")
		os.Exit(1)
	case "partial-then-hang":
		fmt.Print("p100\n")
		// Hang until the caller's deadline kills this process; the
		// real-clock sleep only bounds a run nobody kills.
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	os.Exit(0)
}
