package gitenv

import (
	"strings"
	"testing"
)

// lastValue is the value exec.Cmd hands the child for key: the last entry
// wins.
func lastValue(env []string, key string) (string, bool) {
	value, found := "", false
	for _, entry := range env {
		if name, v, ok := strings.Cut(entry, "="); ok && name == key {
			value, found = v, true
		}
	}
	return value, found
}

func TestNonInteractiveOverridesTheInheritedPromptConfiguration(t *testing.T) {
	env := NonInteractive([]string{
		"GIT_TERMINAL_PROMPT=1",
		"GIT_ASKPASS=/usr/lib/ssh/user-askpass",
		"SSH_ASKPASS=/usr/lib/ssh/user-askpass",
		"SSH_ASKPASS_REQUIRE=force",
		"GCM_INTERACTIVE=auto",
		"WSLENV=FOO/p:TERM",
	})
	for key, want := range map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS":         "",
		"SSH_ASKPASS":         "",
		"SSH_ASKPASS_REQUIRE": "never",
		"GCM_INTERACTIVE":     "never",
		"WSLENV":              "FOO/p:TERM:GIT_TERMINAL_PROMPT:SSH_ASKPASS_REQUIRE:GCM_INTERACTIVE",
	} {
		if got, ok := lastValue(env, key); !ok || got != want {
			t.Errorf("%s = %q (set %v), want %q", key, got, ok, want)
		}
	}
}

func TestNonInteractiveCreatesWSLENV(t *testing.T) {
	env := NonInteractive([]string{"PATH=/usr/bin"})
	if got, _ := lastValue(env, "WSLENV"); got != "GIT_TERMINAL_PROMPT:SSH_ASKPASS_REQUIRE:GCM_INTERACTIVE" {
		t.Fatalf("WSLENV = %q", got)
	}
}

func TestNonInteractiveTwiceListsEachNameOnce(t *testing.T) {
	once := NonInteractive([]string{"WSLENV=TERM"})
	twice := NonInteractive(once)
	a, _ := lastValue(once, "WSLENV")
	b, _ := lastValue(twice, "WSLENV")
	if a != b {
		t.Fatalf("WSLENV grew on a second pass: %q then %q", a, b)
	}
}

func TestNonInteractiveLeavesTheCallersSliceAlone(t *testing.T) {
	backing := make([]string, 1, 16)
	backing[0] = "PATH=/usr/bin"
	NonInteractive(backing)
	if spare := backing[:2][1]; spare != "" {
		t.Fatalf("wrote %q into the caller's spare capacity", spare)
	}
}
