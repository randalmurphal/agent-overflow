package provider

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestUserHomeNeedsAnAbsoluteDirectory(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"", "relative/home"} {
		if user, err := NewUserHome(dir); err == nil || !user.IsZero() {
			t.Errorf("NewUserHome(%q) = %q, %v; want a refusal", dir, user.Dir(), err)
		}
		if home, err := CanonicalHome(dir); err == nil || !home.IsZero() {
			t.Errorf("CanonicalHome(%q) = %q, %v; want a refusal", dir, home, err)
		}
	}
	dir := t.TempDir()
	user, err := NewUserHome(dir + string(filepath.Separator))
	if err != nil || user.Dir() != filepath.Clean(dir) {
		t.Fatalf("NewUserHome(%q) = %q, %v", dir, user.Dir(), err)
	}
	home, err := CanonicalHome(dir)
	if err != nil || home != user.Home() || home.Require() != nil {
		t.Fatalf("CanonicalHome(%q) = %q, %v; want %q", dir, home, err, user.Home())
	}
	if !(UserHome{}).Home().IsZero() {
		t.Fatal("the zero UserHome yields a home")
	}
}

// pathAccessors are every provider path a Home derives.
var pathAccessors = map[string]func(Home) (string, error){
	"ClaudeConfigDir":   Home.ClaudeConfigDir,
	"ClaudeConfigJSON":  Home.ClaudeConfigJSON,
	"ClaudeProjectsDir": Home.ClaudeProjectsDir,
	"CodexDir":          Home.CodexDir,
}

// The canonical home derives exactly the paths the provider CLIs use under
// the user's home, spelled out here rather than through any helper.
func TestCanonicalHomeDerivesTheUsersProviderPaths(t *testing.T) {
	t.Parallel()
	user := filepath.Join(t.TempDir(), "user")
	home, err := CanonicalHome(user)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"ClaudeConfigDir":   user + "/.claude",
		"ClaudeConfigJSON":  user + "/.claude.json",
		"ClaudeProjectsDir": user + "/.claude/projects",
		"CodexDir":          user + "/.codex",
	}
	for name, accessor := range pathAccessors {
		got, err := accessor(home)
		if err != nil || got != filepath.FromSlash(want[name]) {
			t.Errorf("canonical %s = %q, %v; want %q", name, got, err, filepath.FromSlash(want[name]))
		}
	}
}

// A dedicated home is one provider's configuration directory: Claude's
// `.claude.json` and projects live inside it, and the Codex home is the
// directory itself. Every path of another provider is refused, never
// guessed.
func TestDedicatedHomeDerivesOnlyItsProvidersPaths(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "dedicated")
	for _, tc := range []struct {
		kind ProviderKind
		want map[string]string
	}{
		{Claude, map[string]string{
			"ClaudeConfigDir":   dir,
			"ClaudeConfigJSON":  dir + "/.claude.json",
			"ClaudeProjectsDir": dir + "/projects",
		}},
		{Codex, map[string]string{"CodexDir": dir}},
	} {
		home, err := DedicatedHome(tc.kind, dir)
		if err != nil || home.Require() != nil || home.String() != dir {
			t.Fatalf("DedicatedHome(%s, %q) = %q, %v", tc.kind, dir, home, err)
		}
		for name, accessor := range pathAccessors {
			got, err := accessor(home)
			want, ok := tc.want[name]
			switch {
			case ok && (err != nil || got != filepath.FromSlash(want)):
				t.Errorf("dedicated %s %s = %q, %v; want %q", tc.kind, name, got, err, filepath.FromSlash(want))
			case !ok && (!errors.Is(err, ErrNotInHome) || got != ""):
				t.Errorf("dedicated %s %s = %q, %v; want ErrNotInHome", tc.kind, name, got, err)
			}
		}
	}
	for _, tc := range []struct {
		kind ProviderKind
		dir  string
	}{
		{Claude, "relative"},
		{Codex, ""},
		{Agy, dir},
		{ClaudeTUI, dir},
	} {
		if home, err := DedicatedHome(tc.kind, tc.dir); err == nil || !home.IsZero() {
			t.Errorf("DedicatedHome(%s, %q) = %q, %v; want a refusal", tc.kind, tc.dir, home, err)
		}
	}
}

// The zero Home answers no path.
func TestZeroHomeAnswersNoPath(t *testing.T) {
	t.Parallel()
	if err := (Home{}).Require(); !errors.Is(err, ErrNoHome) {
		t.Fatalf("zero Home Require() = %v, want ErrNoHome", err)
	}
	for name, accessor := range pathAccessors {
		if got, err := accessor(Home{}); !errors.Is(err, ErrNoHome) || got != "" {
			t.Errorf("zero Home %s = %q, %v; want ErrNoHome", name, got, err)
		}
	}
}

// A dedicated home sits inside its provider's main home under the user's
// home, named by the account id, which must be one path element.
func TestDedicatedHomeOfLivesInTheProvidersMainHome(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "user")
	user, err := NewUserHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[ProviderKind]string{
		Claude: dir + "/.claude/agent-overflow-homes/acct-1",
		Codex:  dir + "/.codex/agent-overflow-homes/acct-1",
	} {
		home, err := user.DedicatedHomeOf(kind, "acct-1")
		if err != nil {
			t.Fatalf("DedicatedHomeOf(%s): %v", kind, err)
		}
		if want, _ := DedicatedHome(kind, filepath.FromSlash(want)); home != want {
			t.Errorf("DedicatedHomeOf(%s) = %q, want %q", kind, home, want)
		}
	}
	for _, tc := range []struct {
		kind ProviderKind
		id   string
	}{{Claude, ""}, {Claude, ".."}, {Codex, "a/b"}, {Codex, `a\b`}, {Agy, "acct-1"}, {ClaudeTUI, "acct-1"}} {
		if home, err := user.DedicatedHomeOf(tc.kind, tc.id); err == nil || !home.IsZero() {
			t.Errorf("DedicatedHomeOf(%s, %q) = %q, %v; want a refusal", tc.kind, tc.id, home, err)
		}
	}
}

// A Claude launch names its configuration directory only in a home
// DedicatedHome made: the canonical home names none, so a launch there
// leaves CLAUDE_CONFIG_DIR unset, and a home with no Claude directory, or no
// home, refuses.
func TestOnlyAClaudeConfigHomeNamesItsDirectory(t *testing.T) {
	t.Parallel()
	canonical, err := CanonicalHome("/home/someone")
	if err != nil {
		t.Fatal(err)
	}
	if dir, named, err := canonical.ClaudeLaunchConfigDir(); err != nil || named || dir != "" {
		t.Errorf("canonical home names %q, %v, %v; want none", dir, named, err)
	}
	claude, err := DedicatedHome(Claude, "/home/someone/.claude/agent-overflow-homes/a")
	if err != nil {
		t.Fatal(err)
	}
	if dir, named, err := claude.ClaudeLaunchConfigDir(); err != nil || !named || dir != "/home/someone/.claude/agent-overflow-homes/a" {
		t.Errorf("Claude config home names %q, %v, %v; want its directory", dir, named, err)
	}
	codex, err := DedicatedHome(Codex, "/home/someone/.codex/agent-overflow-homes/a")
	if err != nil {
		t.Fatal(err)
	}
	if _, named, err := codex.ClaudeLaunchConfigDir(); !errors.Is(err, ErrNotInHome) || named {
		t.Errorf("Codex home = %v, %v; want ErrNotInHome", named, err)
	}
	if _, named, err := (Home{}).ClaudeLaunchConfigDir(); !errors.Is(err, ErrNoHome) || named {
		t.Errorf("zero home = %v, %v; want ErrNoHome", named, err)
	}
	signIn, err := ClaudeSignInHome("/tmp/./sign-in")
	if err != nil {
		t.Fatal(err)
	}
	if dir, named, err := signIn.ClaudeLaunchConfigDir(); err != nil || !named || dir != "/tmp/sign-in" {
		t.Errorf("sign-in home names %q, %v, %v; want its directory", dir, named, err)
	}
	if _, err := ClaudeSignInHome("relative"); err == nil {
		t.Error("a sign-in home took a relative directory")
	}
}

// Only a dedicated account's home is Dedicated, for Claude and Codex: a
// sign-in names its directory but keeps the configured environment, as the
// canonical home does.
func TestOnlyADedicatedAccountHomeIsDedicated(t *testing.T) {
	t.Parallel()
	canonical, err := CanonicalHome("/home/someone")
	if err != nil {
		t.Fatal(err)
	}
	claudeHome, err := DedicatedHome(Claude, "/home/someone/.claude/agent-overflow-homes/a")
	if err != nil {
		t.Fatal(err)
	}
	codexHome, err := DedicatedHome(Codex, "/home/someone/.codex/agent-overflow-homes/a")
	if err != nil {
		t.Fatal(err)
	}
	signIn, err := ClaudeSignInHome("/tmp/sign-in")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		home Home
		want bool
	}{
		"canonical":        {canonical, false},
		"sign-in":          {signIn, false},
		"dedicated claude": {claudeHome, true},
		"dedicated codex":  {codexHome, true},
	} {
		if got := tc.home.Dedicated(); got != tc.want {
			t.Errorf("%s home Dedicated = %v, want %v", name, got, tc.want)
		}
	}
}
