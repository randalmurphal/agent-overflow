package shellenv

import "testing"

// Not parallel: sets SHELL.
func TestUserShellIsTheTrimmedSHELLOrBinSh(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"/bin/zsh", "/bin/zsh"},
		{"  /usr/bin/fish\n", "/usr/bin/fish"},
		{"", "/bin/sh"},
		{"   ", "/bin/sh"},
	} {
		t.Setenv("SHELL", tc.env)
		if got := UserShell(); got != tc.want {
			t.Errorf("UserShell() with SHELL=%q = %q, want %q", tc.env, got, tc.want)
		}
	}
}
