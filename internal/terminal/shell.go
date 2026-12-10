package terminal

import "agent-overflow/internal/shellenv"

// resolveShell picks a shell binary and its argv. An explicit Shell wins;
// otherwise shellenv.UserShell: $SHELL, else /bin/sh.
//
// args default to the empty slice so callers get a login-style interactive
// shell only when they explicitly pass -l or equivalent. This keeps test
// behaviour deterministic.
func resolveShell(shell string, args []string) (string, []string) {
	if shell == "" {
		shell = shellenv.UserShell()
	}
	if args == nil {
		args = []string{}
	}
	return shell, args
}
