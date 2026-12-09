package main

import (
	"errors"
	"reflect"
	"testing"
)

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// A diagnostic that could not be written is kept, so run can fail a
// success it could not report.
func TestDiagnosticsKeepTheFirstWriteFailure(t *testing.T) {
	first := errors.New("stderr closed")
	diag := &diagnostics{w: failingWriter{err: first}}
	diag.println("ao-harness-e2e: one")
	diag.w = failingWriter{err: errors.New("later")}
	diag.printf("ao-harness-e2e: %s\n", "two")
	if err := diag.failed(); !errors.Is(err, first) {
		t.Fatalf("failed() = %v, want %v", err, first)
	}
}

func TestSkippedChecksFailWhenTheNoticeCannotBeWritten(t *testing.T) {
	t.Setenv(typecheckedEnv, "1")
	closed := errors.New("stdout closed")
	code, err := ensureSuiteChecked(t.TempDir(), failingWriter{err: closed}, failingWriter{err: closed})
	if code == 0 || !errors.Is(err, closed) {
		t.Fatalf("ensureSuiteChecked = %d, %v; want a failure wrapping %v", code, err, closed)
	}
}

func TestParseArgsKeepsPlaywrightFlags(t *testing.T) {
	opts, err := parseArgs([]string{"--memory-limit-bytes=1234", "--", "tests/harness.spec.ts", "--workers=1"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.limit != 1234 {
		t.Fatalf("limit = %d, want 1234", opts.limit)
	}
	if opts.mode != modeTests {
		t.Fatalf("mode = %v, want test mode", opts.mode)
	}
	if opts.hostNetwork {
		t.Fatal("host network enabled without --host-network")
	}
	if want := []string{"tests/harness.spec.ts", "--workers=1"}; !reflect.DeepEqual(opts.args, want) {
		t.Fatalf("Playwright args = %#v, want %#v", opts.args, want)
	}
}

func TestParseArgsHostNetworkIsLauncherOnly(t *testing.T) {
	opts, err := parseArgs([]string{"--host-network", "--config=playwright.android.config.ts"})
	if err != nil {
		t.Fatal(err)
	}
	if !opts.hostNetwork {
		t.Fatal("--host-network did not select the host network")
	}
	if want := []string{"--config=playwright.android.config.ts"}; !reflect.DeepEqual(opts.args, want) {
		t.Fatalf("Playwright args = %#v, want %#v", opts.args, want)
	}
}

func TestParseArgsRejectsZeroMemoryLimit(t *testing.T) {
	if _, err := parseArgs([]string{"--memory-limit-bytes", "0"}); err == nil {
		t.Fatal("zero memory limit succeeded")
	}
}

func TestParseArgsSelectsManagedModes(t *testing.T) {
	for _, tc := range []struct {
		arg  string
		want runMode
	}{
		{"--flow", modeFlow},
		{"--freeze-repro", modeFreeze},
	} {
		opts, err := parseArgs([]string{tc.arg, "--headed"})
		if err != nil {
			t.Fatal(err)
		}
		if opts.mode != tc.want || len(opts.args) != 1 || opts.args[0] != "--headed" {
			t.Fatalf("parse %s = mode %v, args %v", tc.arg, opts.mode, opts.args)
		}
	}
}

func TestParseArgsRejectsConflictingModes(t *testing.T) {
	for _, args := range [][]string{{"--test", "--flow"}, {"--flow", "--flow"}} {
		if _, err := parseArgs(args); err == nil {
			t.Fatalf("parse %v accepted conflicting modes", args)
		}
	}
}

func TestASuiteIsolatedOnceRunsInItsNamespace(t *testing.T) {
	for _, c := range []struct {
		hostNetwork, contained, want bool
	}{
		{false, false, true},
		{false, true, false},
		{true, false, false},
		{true, true, false},
	} {
		if got := needsIsolation(c.hostNetwork, c.contained); got != c.want {
			t.Fatalf("needsIsolation(host network %v, contained %v) = %v, want %v", c.hostNetwork, c.contained, got, c.want)
		}
	}
}
