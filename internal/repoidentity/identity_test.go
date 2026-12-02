package repoidentity

import (
	"strings"
	"testing"
)

func TestRepositoryCoordinates(t *testing.T) {
	for _, tc := range []struct{ raw, safe, key string }{
		{"https://user:TOKEN@github.com/Owner/Repo.git?token=SECRET#frag", "https://github.com/Owner/Repo.git", "github.com/owner/repo"},
		{"https://github.com:443/Owner/Repo.git", "https://github.com:443/Owner/Repo.git", "github.com/owner/repo"},
		{"https://acme.ghe.com/Owner/Repo.git", "https://acme.ghe.com/Owner/Repo.git", "acme.ghe.com/owner/repo"},
		{"acme@acme.ghe.com:Owner/Repo.git", "acme.ghe.com:Owner/Repo.git", "acme.ghe.com/owner/repo"},
		{"ssh://git@ssh.github.com:443/Owner/Repo.git", "ssh://ssh.github.com:443/Owner/Repo.git", "github.com/owner/repo"},
		{"git@ssh.github.com:Owner/Repo.git", "git@ssh.github.com:Owner/Repo.git", "github.com/owner/repo"},
		{"git@github.com:Owner/Repo.git", "git@github.com:Owner/Repo.git", "github.com/owner/repo"},
		{"https://gitlab.example:8443/Team/Repo.git", "https://gitlab.example:8443/Team/Repo.git", "gitlab.example:8443/Team/Repo"},
		{"http://gitlab.example:80/Team/Repo.git", "http://gitlab.example:80/Team/Repo.git", "gitlab.example/Team/Repo"},
		{"https://[::1]:8443/Team/Repo.git", "https://[::1]:8443/Team/Repo.git", "[::1]:8443/Team/Repo"},
		{"ssh://git@gitlab.example:2222/Team/Repo.git", "ssh://gitlab.example:2222/Team/Repo.git", "gitlab.example/Team/Repo"},
		{"ssh://git@[::1]:2222/Team/Repo.git", "ssh://[::1]:2222/Team/Repo.git", "[::1]/Team/Repo"},
		{"user@self.example:Team/Repo.git", "self.example:Team/Repo.git", "self.example/Team/Repo"},
		{"file:///srv/repo", "file:///srv/repo", ""},
		{"https://user:%invalid@github.com/repo", "", ""},
	} {
		if got := SafeRemote(tc.raw); got != tc.safe {
			t.Errorf("safe %q = %q, want %q", tc.raw, got, tc.safe)
		}
		if got := Locator(tc.raw); got != tc.key {
			t.Errorf("key %q = %q, want %q", tc.raw, got, tc.key)
		}
	}
	if Matches("github:github.com:1", "github:github.com:2") {
		t.Fatal("conflicting IDs merged")
	}
	if !Matches("github:github.com:1", "github:github.com:1") {
		t.Fatal("renamed repository failed to match")
	}
	if got := RedactText("failed: https://user:SECRET@example.com/o/r?token=OTHER"); got != "failed: [remote]" {
		t.Fatal(got)
	}
}

func TestRedactTextKeepsQuotedPasswordsPrivate(t *testing.T) {
	for _, raw := range []string{
		"failed: 'https://user:sec'ret@github.com/a/b'",
		`failed: "https://user:sec'ret@github.com/a/b"`,
	} {
		if got := RedactText(raw); strings.Contains(got, "sec") || strings.Contains(got, "ret@") {
			t.Errorf("credential remains in %q", got)
		}
	}
}

// git quotes the remote and follows it with a colon; both survive, and a
// second pass changes nothing.
func TestRedactTextKeepsGitsPunctuationAroundARemote(t *testing.T) {
	for _, remote := range []string{"https://user:sec'ret@github.com/a/b.git", "git@github.com:a/b.git"} {
		const want = "fatal: could not read Username for '[remote]': terminal prompts disabled"
		got := RedactText("fatal: could not read Username for '" + remote + "': terminal prompts disabled")
		if got != want {
			t.Errorf("RedactText = %q, want %q", got, want)
		}
		if again := RedactText(got); again != got {
			t.Errorf("a second pass changed it to %q", again)
		}
	}
}

func TestDiagnosticsContainNoRepositoryURL(t *testing.T) {
	for _, remote := range []string{"https://github.com/a/b", "git@github.com:a/b.git", "work-host:repo.git", "ssh://git@work-host/a/b"} {
		if got := RedactText("failed '" + remote + "'"); strings.Contains(got, remote) || !strings.Contains(got, "[remote]") {
			t.Fatalf("remote survived: %q", got)
		}
	}
}
