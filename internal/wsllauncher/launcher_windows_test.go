//go:build windows

package wsllauncher

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/stringsx"
)

// These tests cover the Windows-only helpers that compile under the
// `windows` build tag. The logic is platform-agnostic (string parsing,
// path translation, shell quoting) but the functions themselves only
// exist on the Windows side. We compile this file via
// `GOOS=windows go test -c -o /dev/null ./internal/wsllauncher/` on
// macOS CI to catch syntax / type drift between hosts.

func TestWindowsToWSLPath(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{
			name: "lowercase_drive",
			in:   `c:\users\user\agent-overflow.exe`,
			want: "/mnt/c/users/user/agent-overflow.exe",
		},
		{
			name: "uppercase_drive",
			in:   `C:\Users\Alex\agent-overflow.exe`,
			want: "/mnt/c/Users/Alex/agent-overflow.exe",
		},
		{
			name: "non_c_drive",
			in:   `D:\dev\bin\agent-overflow.exe`,
			want: "/mnt/d/dev/bin/agent-overflow.exe",
		},
		{
			name: "double_backslashes",
			in:   `C:\\Users\\user\\bin`,
			want: "/mnt/c//Users//user//bin",
		},
		{
			name: "trailing_backslash",
			in:   `C:\Users\user\`,
			want: "/mnt/c/Users/user/",
		},
		{
			name:    "missing_colon",
			in:      `Cwindows\system32`,
			wantErr: true,
		},
		{
			name:    "single_char_path",
			in:      `C`,
			wantErr: true,
		},
		{
			name:    "empty",
			in:      "",
			wantErr: true,
		},
		{
			name:    "unc_path_rejected",
			in:      `\\server\share\file`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := windowsToWSLPath(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("windowsToWSLPath(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: "''"},
		{name: "no_specials", in: "/usr/bin/agent-overflow", want: "'/usr/bin/agent-overflow'"},
		{name: "single_quote", in: "Bob's Path", want: `'Bob'\''s Path'`},
		{name: "multiple_quotes", in: "a''b", want: `'a'\'''\''b'`},
		// $/`/\ must NOT be interpreted by the shell — single-quoted
		// strings disable all shell expansion. The bytes pass through
		// verbatim inside the quotes.
		{name: "dollar_literal", in: "$HOME/bin", want: "'$HOME/bin'"},
		{name: "backtick_literal", in: "`whoami`", want: "'`whoami`'"},
		{name: "backslash_literal", in: `a\b\c`, want: `'a\b\c'`},
		// Embedded newlines pass through too — the shell's single-quote
		// behaviour preserves them as part of the argument.
		{name: "newline", in: "a\nb", want: "'a\nb'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stringsx.ShellQuote(tc.in)
			if got != tc.want {
				t.Fatalf("stringsx.ShellQuote(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A launch whose bootstrap never comes kills its child and reaps it: the
// child's exit is published, so exec's watch of the cancellable context
// and the child's handles end with the launch, and the kill's exit status
// is not reported as a failure of its own.
func TestAFailedLaunchReapsItsChild(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var child *exec.Cmd
	_, _, err = Launch(ctx, LaunchOptions{
		Distro:               "test",
		BinaryPath:           "/test/agent-overflow",
		BootstrapIdleTimeout: 200 * time.Millisecond,
		CommandRunner: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
			child = exec.CommandContext(ctx, executable, "-test.run=^TestLauncherLifetimeChild$")
			child.Env = append(os.Environ(), "AO_TEST_LAUNCHER_LIFETIME=running")
			holdLifetimeChild(t, child)
			return child
		},
	})
	if err == nil {
		t.Fatal("a launch whose child never bootstrapped succeeded")
	}
	if strings.Contains(err.Error(), "reap") || strings.Contains(err.Error(), "kill") {
		t.Fatalf("the abandoned child's expected end was reported: %v", err)
	}
	if child == nil || child.ProcessState == nil {
		t.Fatalf("the failed launch (%v) left its child unreaped", err)
	}
}
