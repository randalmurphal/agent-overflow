package git

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/mockexec"
)

func TestParseRepositoryID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id, forge, host string
		number          int64
		ok              bool
	}{
		{"github:github.com:123", "github", "github.com", 123, true},
		{"gitlab:git.example.com:8443:9", "gitlab", "git.example.com:8443", 9, true},
		{"github:github.com:0", "", "", 0, false},
		{"github:github.com:-4", "", "", 0, false},
		{"github:github.com:012", "", "", 0, false},
		{"github:github.com:", "", "", 0, false},
		{"github::12", "", "", 0, false},
		{":github.com:12", "", "", 0, false},
		{"github:GitHub.com:12", "", "", 0, false},
		{"github:github.com/x:12", "", "", 0, false},
		{"github:user@github.com:12", "", "", 0, false},
		{"github:github.com:443:12", "", "", 0, false},
		{"github", "", "", 0, false},
		{"", "", "", 0, false},
	} {
		forge, host, number, ok := ParseRepositoryID(tc.id)
		if ok != tc.ok || forge != tc.forge || host != tc.host || number != tc.number {
			t.Errorf("ParseRepositoryID(%q) = %q %q %d %v", tc.id, forge, host, number, ok)
		}
	}
}

func TestCloneURLIsTheVerifiedHostAndForgePath(t *testing.T) {
	t.Parallel()
	got, err := cloneURL("github", "github.com", "Owner/.github")
	if err != nil || got != "https://github.com/Owner/.github.git" {
		t.Fatalf("cloneURL = %q, %v", got, err)
	}
	got, err = cloneURL("gitlab", "git.example.com:8443", "grp/sub/tool")
	if err != nil || got != "https://git.example.com:8443/grp/sub/tool.git" {
		t.Fatalf("cloneURL = %q, %v", got, err)
	}
	for _, tc := range []struct{ forge, path string }{
		{"github", "owner/repo/extra"},
		{"github", "owner"},
		{"gitlab", "../evil/repo"},
		{"gitlab", "grp/../repo"},
		{"gitlab", "grp/./repo"},
		{"gitlab", "grp//repo"},
		{"github", "-owner/repo"},
		{"github", "owner/-upload-pack=x"},
		{"github", "owner/re po"},
		{"github", "owner/repo?x=1"},
		{"github", "owner/repo#x"},
		{"github", "owner/re%2Fpo"},
		{"github", "owner/" + strings.Repeat("a", cloneSegmentLimit+1)},
		{"gitlab", strings.Repeat("a/", clonePathSegments) + "a"},
		{"github", ""},
	} {
		if got, err := cloneURL(tc.forge, "github.com", tc.path); err == nil {
			t.Errorf("cloneURL(%s, %q) = %q, want a refusal", tc.forge, tc.path, got)
		}
	}
}

func TestResolveCloneSourceReadsTheRepositoryByID(t *testing.T) {
	t.Parallel()
	t.Run("github", func(t *testing.T) {
		t.Parallel()
		c, calls := newForgeAPICore(t, func(call forgeAPICall) forgeAPIAnswer {
			if call.Method != http.MethodGet || call.Path != "repositories/123" || call.Host != "github.com" {
				return forgeUnexpected(t, call)
			}
			return forgeAPIAnswer{Body: `{"id":123,"full_name":"Owner/Repo","clone_url":"file:///etc"}`}
		})
		src, err := c.ResolveCloneSource(context.Background(), "github:github.com:123")
		if err != nil {
			t.Fatal(err)
		}
		if src.Forge != "github" || src.Host != "github.com" || src.Path != "Owner/Repo" || src.Name != "Repo" || src.url != "https://github.com/Owner/Repo.git" {
			t.Fatalf("source %+v", src)
		}
		if len(calls.all()) != 1 {
			t.Fatalf("requests %+v", calls.all())
		}
	})
	t.Run("gitlab", func(t *testing.T) {
		t.Parallel()
		c, _ := newForgeAPICore(t, func(call forgeAPICall) forgeAPIAnswer {
			if call.Path != "projects/9" || call.Host != "gitlab.com" {
				return forgeUnexpected(t, call)
			}
			return forgeAPIAnswer{Body: `{"id":9,"path_with_namespace":"grp/sub/tool"}`}
		})
		src, err := c.ResolveCloneSource(context.Background(), "gitlab:gitlab.com:9")
		if err != nil || src.Path != "grp/sub/tool" || src.Name != "tool" || src.url != "https://gitlab.com/grp/sub/tool.git" {
			t.Fatalf("source %+v, %v", src, err)
		}
	})
}

func TestResolveCloneSourceRefusals(t *testing.T) {
	t.Parallel()
	reason := func(t *testing.T, err error) string {
		t.Helper()
		refusal, ok := errors.AsType[*CloneRefusal](err)
		if !ok {
			t.Fatalf("error %v (%T), want a CloneRefusal", err, err)
		}
		if strings.Contains(refusal.Message, "://") {
			t.Fatalf("message %q names a URL", refusal.Message)
		}
		return refusal.Reason
	}
	answer := func(status int, body string) func(forgeAPICall) forgeAPIAnswer {
		return func(forgeAPICall) forgeAPIAnswer { return forgeAPIAnswer{Status: status, Body: body} }
	}
	for _, tc := range []struct {
		name, id, want string
		answer         func(forgeAPICall) forgeAPIAnswer
		requests       int
	}{
		{"malformed id", "github:github.com:x", CloneNoIdentity, nil, 0},
		{"other forge", "bitbucket:bitbucket.org:4", CloneUnsupportedForge, nil, 0},
		{"host not configured here", "github:ghe.example.com:4", CloneForgeNotSignedIn, nil, 0},
		{"not visible", "github:github.com:4", CloneNotFound, answer(http.StatusNotFound, `{"message":"Not Found"}`), 1},
		{"forbidden", "gitlab:gitlab.com:4", CloneNotFound, answer(http.StatusForbidden, `{}`), 1},
		{"another repository answered", "github:github.com:4", CloneForgeUnavailable, answer(0, `{"id":5,"full_name":"o/r"}`), 1},
		{"unsafe path answered", "github:github.com:4", CloneForgeUnavailable, answer(0, `{"id":4,"full_name":"../r"}`), 1},
		{"forge down", "github:github.com:4", CloneForgeUnavailable, answer(http.StatusBadGateway, `{}`), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			respond := tc.answer
			if respond == nil {
				respond = func(call forgeAPICall) forgeAPIAnswer { return forgeUnexpected(t, call) }
			}
			c, calls := newForgeAPICore(t, respond)
			_, err := c.ResolveCloneSource(context.Background(), tc.id)
			if got := reason(t, err); got != tc.want {
				t.Fatalf("reason %q, want %q (%v)", got, tc.want, err)
			}
			if n := len(calls.all()); n != tc.requests {
				t.Fatalf("%d requests, want %d", n, tc.requests)
			}
		})
	}
}

// cloneFixture is a bare origin with one commit and a Core whose isolated
// clones are served from it, resolved as github.com/acme/widgets id 77.
func cloneFixture(t *testing.T) (core *Core, bare string) {
	t.Helper()
	work := seedRepo(t)
	bare = filepath.Join(t.TempDir(), "widgets.git")
	runGitStdout(t, work, "clone", "-q", "--bare", work, bare)
	svc, _ := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
		if call.Path != "repositories/77" {
			return forgeUnexpected(t, call)
		}
		return forgeAPIAnswer{Body: `{"id":77,"full_name":"acme/widgets"}`}
	})
	core = NewCore(WithIsolatedForgeCLIs("", nil), WithForgeAPI(svc))
	core.AddIsolatedCloneOrigin("Acme/Widgets", bare)
	return core, bare
}

func TestIsolatedCloneServesTheHarnessOriginAndLeavesTheCanonicalOrigin(t *testing.T) {
	t.Parallel()
	core, _ := cloneFixture(t)
	src, err := core.ResolveCloneSource(context.Background(), "github:github.com:77")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "widgets")
	if err := core.CloneRepository(context.Background(), src, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "README")); err != nil {
		t.Fatalf("checkout: %v", err)
	}
	if origin := strings.TrimSpace(runGitStdout(t, dir, "remote", "get-url", "origin")); origin != "https://github.com/acme/widgets.git" {
		t.Fatalf("origin %q", origin)
	}

	desktop := NewCore()
	desktop.AddIsolatedCloneOrigin("acme/widgets", "/elsewhere")
	if len(desktop.cloneOrigins.origins) != 0 {
		t.Fatal("a desktop Core took an isolated clone origin")
	}
}

func TestCloneOfAnUnresolvedSourceIsRefused(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "x")
	err := NewCore().CloneRepository(context.Background(), CloneSource{Path: "o/r"}, dir)
	if refusal, ok := errors.AsType[*CloneRefusal](err); !ok || refusal.Reason != CloneFailed {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dir created: %v", err)
	}
}

// globalGitConfig points every git child at a global configuration file of
// the test's own, with lines, instead of the machine's.
func globalGitConfig(t *testing.T, lines ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// A clone may use only the protocol its transport allows. The same fetch
// with the protocol allowed succeeds, so the refusals are the policy's.
func TestCloneTransportIsLimitedToItsProtocol(t *testing.T) {
	_, bare := cloneFixture(t)
	globalGitConfig(t)
	core := NewCore()
	for _, from := range []string{"file://" + bare, bare} {
		dir := filepath.Join(t.TempDir(), "w")
		err := core.cloneFrom(context.Background(), cloneTransport{from: from, protocol: "https"}, dir, "acme/widgets", "example.invalid")
		refusal, ok := errors.AsType[*CloneRefusal](err)
		if !ok || refusal.Reason != CloneFailed || !strings.Contains(refusal.Message, "not allowed") {
			t.Fatalf("clone from %s over https only: %v", from, err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("clone from %s left %s: %v", from, dir, err)
		}
	}
	dir := filepath.Join(t.TempDir(), "w")
	if err := core.cloneFrom(context.Background(), cloneTransport{from: "file://" + bare, protocol: "file"}, dir, "acme/widgets", "example.invalid"); err != nil {
		t.Fatalf("the clone with file allowed: %v", err)
	}
}

// A url.<base>.insteadOf rule in the user's configuration never moves the
// clone off the verified address, HTTPS to HTTPS included, and a rule as
// long as the address itself, which the clone's own rule cannot outrank, is
// refused before anything is fetched.
func TestCloneDoesNotFollowInsteadOfRewrites(t *testing.T) {
	_, bare := cloneFixture(t)
	const verified = "https://github.com/acme/widgets.git"
	globalGitConfig(t, `[url "https://mirror.invalid/"]`, `	insteadOf = https://github.com/`)
	core := NewCore()
	transport := cloneTransport{from: verified, protocol: "https"}
	if err := core.cloneAddress(context.Background(), transport, "acme/widgets"); err != nil {
		t.Fatalf("an HTTPS mirror rule outranked the clone's own: %v", err)
	}
	effective := strings.TrimSpace(runGitStdout(t, t.TempDir(), append(cloneConfig(verified), "ls-remote", "--get-url", "--", verified)...))
	if effective != verified {
		t.Fatalf("git would fetch %q", effective)
	}
	// The control: without the clone's own rule git follows the mirror.
	if plain := strings.TrimSpace(runGitStdout(t, t.TempDir(), "ls-remote", "--get-url", "--", verified)); plain != "https://mirror.invalid/acme/widgets.git" {
		t.Fatalf("the control was not rewritten (%q), so this test proves nothing", plain)
	}

	// A shorter rule to a place git could fetch from, with that protocol
	// allowed: only the clone's own rule keeps it off the local copy.
	mirror := t.TempDir()
	if err := os.Symlink(bare, filepath.Join(mirror, "widgets.git")); err != nil {
		t.Fatal(err)
	}
	globalGitConfig(t, `[url "file://`+mirror+`/"]`, `	insteadOf = https://example.invalid/`)
	from := "https://example.invalid/widgets.git"
	dir := filepath.Join(t.TempDir(), "w")
	if err := core.cloneFrom(context.Background(), cloneTransport{from: from, protocol: "https:file"}, dir, "acme/widgets", "example.invalid"); err == nil {
		t.Fatal("the clone followed the rewrite to the local copy")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clone left %s: %v", dir, err)
	}
	// The control: plain git with the same protocols follows the rule.
	control := exec.Command("git", "clone", "-q", "--", from, filepath.Join(t.TempDir(), "control"))
	control.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=https:file")
	if out, err := control.CombinedOutput(); err != nil {
		t.Fatalf("the control clone did not follow the rule, so this test proves nothing: %v\n%s", err, out)
	}

	globalGitConfig(t, `[url "https://mirror.invalid/x.git"]`, `	insteadOf = `+verified)
	err := core.cloneFrom(context.Background(), transport, filepath.Join(t.TempDir(), "w"), "acme/widgets", "github.com")
	refusal, ok := errors.AsType[*CloneRefusal](err)
	if !ok || refusal.Reason != CloneAddressRewritten || strings.Contains(refusal.Message, "://") {
		t.Fatalf("a rule as long as the address: %v", err)
	}
}

// A user's URL-specific http.<url>.followRedirects=true cannot let the
// clone follow a redirect off the verified host: the clone names the
// setting for the host and for the whole address, which no user entry can
// out-match.
func TestCloneRedirectsStayOffWhateverTheUserMatches(t *testing.T) {
	const verified = "https://github.com/acme/widgets.git"
	for _, scope := range []string{"https://github.com", "https://github.com/acme", verified} {
		globalGitConfig(t, `[http "`+scope+`"]`, `	followRedirects = true`)
		effective := strings.TrimSpace(runGitStdout(t, t.TempDir(), append(cloneConfig(verified), "config", "--get-urlmatch", "http.followRedirects", verified)...))
		if effective != "false" {
			t.Fatalf("with http.%s.followRedirects=true the clone would follow redirects (%q)", scope, effective)
		}
		// The control: git alone takes the user's value.
		if plain := strings.TrimSpace(runGitStdout(t, t.TempDir(), "-c", "http.followRedirects=false", "config", "--get-urlmatch", "http.followRedirects", verified)); plain != "true" {
			t.Fatalf("the control (%s) read %q, so this test proves nothing", scope, plain)
		}
	}
}

// CheckoutRoot answers a checkout's top level, the same from a folder inside
// it, and nothing outside any repository.
func TestCheckoutRoot(t *testing.T) {
	t.Parallel()
	repo := seedRepo(t)
	inner := filepath.Join(repo, "inner")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(repo)
	for _, dir := range []string{repo, inner} {
		root, ok, err := NewCore().CheckoutRoot(context.Background(), dir)
		if err != nil || !ok || root != want {
			t.Fatalf("CheckoutRoot(%s) = %q %v %v, want %q", dir, root, ok, err, want)
		}
	}
	if root, ok, err := NewCore().CheckoutRoot(context.Background(), t.TempDir()); err != nil || ok {
		t.Fatalf("outside a repository: %q %v %v", root, ok, err)
	}
}

// No hook runs during a clone, from the user's hooks directory or a template,
// no template is copied, and no submodule is fetched even when the user's
// configuration recurses into them.
func TestCloneRunsNoHookTemplateOrSubmodule(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "hook-ran")
	hook := "#!/bin/sh\ntouch " + marker + "\n"
	hooks := filepath.Join(root, "hooks")
	template := filepath.Join(root, "template")
	for _, dir := range []string{hooks, filepath.Join(template, "hooks")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mockexec.Write(t, filepath.Join(dir, "post-checkout"), hook)
	}
	if err := os.WriteFile(filepath.Join(template, "description"), []byte("from the template\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sub := seedRepo(t)
	super := seedRepo(t)
	runGitStdout(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	runGitStdout(t, super, "commit", "-q", "-m", "add sub")
	globalGitConfig(t,
		"[core]", "	hooksPath = "+hooks,
		"[init]", "	templateDir = "+template,
		"[submodule]", "	recurse = true",
		"[protocol]", "	allow = always",
	)

	dir := filepath.Join(t.TempDir(), "w")
	if err := NewCore().cloneFrom(context.Background(), cloneTransport{from: super, protocol: "file", local: true}, dir, "o/super", "example.invalid"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a hook ran: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-checkout")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the template's hook was copied: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, ".git", "description")); err == nil && strings.Contains(string(data), "from the template") {
		t.Fatal("the template was copied")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the submodule was fetched: %v", entries)
	}

	// The control: the same clone without the guards runs the hook.
	plain := exec.Command("git", "clone", "-q", "--", super, filepath.Join(t.TempDir(), "plain"))
	if out, err := plain.CombinedOutput(); err != nil {
		t.Fatalf("plain clone: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the control clone ran no hook, so this test proves nothing: %v", err)
	}
}

// cloneProbeGit logs the prompt and protocol environment and argv of every
// invocation, and fails a clone the way git does when the transfer needs
// credentials it may not ask for.
const cloneProbeGit = `#!/bin/sh
printf '%s|%s|%s|%s\n' "${GIT_TERMINAL_PROMPT-unset}" "${GCM_INTERACTIVE-unset}" "${GIT_ALLOW_PROTOCOL-unset}" "$*" >> "$AO_GIT_LOG"
case "$*" in *" ls-remote --get-url -- "*) for last; do :; done; echo "$last"; exit 0 ;; esac
echo "fatal: could not read Username for 'https://github.com': terminal prompts disabled" >&2
exit 128
`

// The desktop clone fetches the validated HTTPS URL over HTTPS only, with no
// credential prompt, and a transfer that needed credentials says how to set
// them up without naming the URL.
func TestDesktopCloneArgvEnvironmentAndCredentialRefusal(t *testing.T) {
	log := installMockGit(t, cloneProbeGit)
	src := CloneSource{RepositoryID: "github:github.com:1", Forge: "github", Host: "github.com", Path: "o/r", Name: "r", url: "https://github.com/o/r.git"}
	dir := filepath.Join(t.TempDir(), "r")
	err := NewCore().CloneRepository(context.Background(), src, dir)
	refusal, ok := errors.AsType[*CloneRefusal](err)
	if !ok || refusal.Reason != CloneForgeNotSignedIn || strings.Contains(refusal.Message, "://") || !strings.Contains(refusal.Message, "gh auth setup-git") {
		t.Fatalf("err %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("-c url.https://github.com/o/r.git.insteadOf=https://github.com/o/r.git -c core.hooksPath=%s -c submodule.recurse=false -c http.followRedirects=false -c http.https://github.com/.followRedirects=false -c http.https://github.com/o/r.git.followRedirects=false", os.DevNull)
	want := fmt.Sprintf("0|never|https|%s ls-remote --get-url -- https://github.com/o/r.git\n0|never|https|%s clone --quiet --no-recurse-submodules --template= -- https://github.com/o/r.git %s\n", config, config, dir)
	if string(data) != want {
		t.Fatalf("git ran\n%q\nwant\n%q", data, want)
	}
}
