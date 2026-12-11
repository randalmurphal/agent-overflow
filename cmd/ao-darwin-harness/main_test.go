//go:build darwin

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/harness/instanceinfo"
	"agent-overflow/internal/harnessclient"
)

func TestSupervisedUpArgsUsesHarnessDriver(t *testing.T) {
	got, err := supervisedUpArgs([]string{"--harness", "--window"}, "/tmp/run.app/Contents/MacOS/agent-overflow", "/tmp/run", "/tmp/ao-mockprovider", "/tmp/ao-mockforge", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"up", "--window", "--binary", "/tmp/run.app/Contents/MacOS/agent-overflow", "--data-dir", "/tmp/run", "--mock-provider", "/tmp/ao-mockprovider", "--mock-forge", "/tmp/ao-mockforge"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("supervised args = %v, want %v", got, want)
	}
}

func TestSupervisedUpArgsRejectsUnscopedArguments(t *testing.T) {
	if _, err := supervisedUpArgs([]string{"--harness", "--window", "--data-dir", "/tmp/other"}, "/tmp/app", "/tmp/run", "/tmp/mock", "", 0); err == nil {
		t.Fatal("unsupported backend argument was accepted")
	}
}

func TestSupervisedUpArgsPreservesSoakAutopilot(t *testing.T) {
	got, err := supervisedUpArgs([]string{"--soak", "--autopilot", "--window"}, "/tmp/app", "/tmp/run", "/tmp/mock", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"up", "--window", "--binary", "/tmp/app", "--data-dir", "/tmp/run", "--mock-provider", "/tmp/mock", "--soak", "--autopilot"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("supervised soak args = %v, want %v", got, want)
	}
}

func TestSupervisedUpArgsPassesForeground(t *testing.T) {
	got, err := supervisedUpArgs([]string{"--harness", "--window", "--foreground"}, "/tmp/app", "/tmp/run", "/tmp/mock", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"up", "--window", "--binary", "/tmp/app", "--data-dir", "/tmp/run", "--foreground", "--mock-provider", "/tmp/mock"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("supervised foreground args = %v, want %v", got, want)
	}
}

func TestSupervisedUpArgsPassesMemoryLimit(t *testing.T) {
	got, err := supervisedUpArgs([]string{"--harness", "--window"}, "/tmp/app", "/tmp/run", "/tmp/mock", "", 805306368)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"up", "--window", "--binary", "/tmp/app", "--data-dir", "/tmp/run", "--mock-provider", "/tmp/mock", "--memory-limit-bytes", "805306368"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("supervised memory-limit args = %v, want %v", got, want)
	}
}

func TestWaitSupervisedProcessReturnsWhenProcessExits(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var checks atomic.Int32
	err := waitSupervisedProcess(ctx, 4242, "100.000001", time.Millisecond, func(pid int) (string, bool, error) {
		if pid != 4242 {
			t.Fatalf("checked pid %d, want 4242", pid)
		}
		if checks.Add(1) < 3 {
			return "100.000001", true, nil
		}
		return "", false, nil
	})
	if err != nil {
		t.Fatalf("waitSupervisedProcess = %v, want nil on process exit", err)
	}
	if checks.Load() != 3 {
		t.Fatalf("checks = %d, want 3", checks.Load())
	}
}

func TestWaitSupervisedProcessDetectsPIDReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var checks atomic.Int32
	err := waitSupervisedProcess(ctx, 4242, "100.000001", time.Millisecond, func(int) (string, bool, error) {
		if checks.Add(1) == 1 {
			return "100.000001", true, nil
		}
		return "200.000002", true, nil
	})
	if err != nil {
		t.Fatalf("waitSupervisedProcess = %v, want nil when PID birth changes", err)
	}
}

func TestWaitSupervisedProcessStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var checks atomic.Int32
	err := waitSupervisedProcess(ctx, 4242, "100.000001", time.Millisecond, func(int) (string, bool, error) {
		if checks.Add(1) == 2 {
			cancel()
		}
		return "100.000001", true, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitSupervisedProcess = %v, want context.Canceled", err)
	}
}

func TestWaitSupervisedProcessTracksRealChildProcess(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	birth, alive, err := instanceinfo.ProcessStart(cmd.Process.Pid)
	if err != nil || !alive || birth == "" {
		t.Fatalf("ProcessStart(%d) = (%q, %v, %v), want live process", cmd.Process.Pid, birth, alive, err)
	}
	done := make(chan error, 1)
	go func() {
		done <- waitSupervisedProcess(t.Context(), cmd.Process.Pid, birth, 10*time.Millisecond, instanceinfo.ProcessStart)
	}()
	select {
	case err := <-done:
		t.Fatalf("waitSupervisedProcess returned %v while child was still alive", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitSupervisedProcess after child exit = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitSupervisedProcess did not return after child exited")
	}
}

func TestSuperviseRunningStopsBackendOnPostStartErrors(t *testing.T) {
	root := t.TempDir()
	canonicalRoot, err := instanceinfo.CanonicalPath(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(canonicalRoot, "agent-overflow")
	validBootstrap := harnessclient.Bootstrap{
		PID:              4242,
		ProcessStartTime: "100.000001",
		DataRoot:         canonicalRoot,
		DataDir:          dataDir,
	}

	t.Run("read error stops backend", func(t *testing.T) {
		var stopped atomic.Int32
		err := superviseRunning(
			t.Context(),
			root,
			time.Millisecond,
			func(string) (harnessclient.Bootstrap, error) {
				return harnessclient.Bootstrap{}, errors.New("corrupt json")
			},
			func(int) (string, bool, error) { return "", false, nil },
			func() error { stopped.Add(1); return nil },
		)
		if err == nil {
			t.Fatal("superviseRunning = nil, want read error")
		}
		if stopped.Load() != 1 {
			t.Fatalf("stopFn calls = %d, want 1", stopped.Load())
		}
	})

	t.Run("validation error stops backend", func(t *testing.T) {
		var stopped atomic.Int32
		bad := validBootstrap
		bad.DataDir = filepath.Join(canonicalRoot, "other")
		err := superviseRunning(
			t.Context(),
			root,
			time.Millisecond,
			func(string) (harnessclient.Bootstrap, error) { return bad, nil },
			func(int) (string, bool, error) { return "", false, nil },
			func() error { stopped.Add(1); return nil },
		)
		if err == nil {
			t.Fatal("superviseRunning = nil, want validation error")
		}
		if stopped.Load() != 1 {
			t.Fatalf("stopFn calls = %d, want 1", stopped.Load())
		}
	})

	t.Run("missing process identity stops backend", func(t *testing.T) {
		var stopped atomic.Int32
		missing := validBootstrap
		missing.ProcessStartTime = ""
		err := superviseRunning(
			t.Context(),
			root,
			time.Millisecond,
			func(string) (harnessclient.Bootstrap, error) { return missing, nil },
			func(int) (string, bool, error) { return "", false, nil },
			func() error { stopped.Add(1); return nil },
		)
		if err == nil {
			t.Fatal("superviseRunning = nil, want missing identity error")
		}
		if stopped.Load() != 1 {
			t.Fatalf("stopFn calls = %d, want 1", stopped.Load())
		}
	})

	t.Run("processStart error stops backend", func(t *testing.T) {
		var stopped atomic.Int32
		err := superviseRunning(
			t.Context(),
			root,
			time.Millisecond,
			func(string) (harnessclient.Bootstrap, error) { return validBootstrap, nil },
			func(int) (string, bool, error) { return "", false, errors.New("sysctl failed") },
			func() error { stopped.Add(1); return nil },
		)
		if err == nil {
			t.Fatal("superviseRunning = nil, want processStart error")
		}
		if stopped.Load() != 1 {
			t.Fatalf("stopFn calls = %d, want 1", stopped.Load())
		}
	})

	t.Run("already exited instance file does not call stop", func(t *testing.T) {
		var stopped atomic.Int32
		err := superviseRunning(
			t.Context(),
			root,
			time.Millisecond,
			func(string) (harnessclient.Bootstrap, error) { return harnessclient.Bootstrap{}, os.ErrNotExist },
			func(int) (string, bool, error) { return "", false, nil },
			func() error { stopped.Add(1); return nil },
		)
		if err != nil {
			t.Fatalf("superviseRunning = %v, want nil", err)
		}
		if stopped.Load() != 0 {
			t.Fatalf("stopFn calls = %d, want 0", stopped.Load())
		}
	})
}

func TestParseApplicationType(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "legacy single-field format",
			input: "\"ApplicationType\"=\"UIElement\"\n",
			want:  "UIElement",
		},
		{
			name:  "macos 27 multi-line format",
			input: "\"agent-overflow\" ASN:0x0-0x2cb2cb:\n    bundleID=[ NULL ]\n    type=\"UIElement\" flavor=3\n",
			want:  "UIElement",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseApplicationType(tc.input)
			if !ok || got != tc.want {
				t.Fatalf("parseApplicationType(%q) = (%q, %v), want (%q, true)", tc.input, got, ok, tc.want)
			}
		})
	}
}
