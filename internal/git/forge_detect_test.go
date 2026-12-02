package git

import (
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/testutil"
)

func TestClassifyBuiltInOrigins(t *testing.T) {
	t.Parallel()
	core := NewCore()
	cases := []struct {
		name string
		url  string
		want string
	}{
		// GitHub Cloud — recognised without CLI config.
		{"github https", "https://github.com/owner/repo", "github"},
		{"github https with .git", "https://github.com/owner/repo.git", "github"},
		{"github https explicit 443", "https://github.com:443/owner/repo.git", "github"},
		{"github http", "http://github.com/owner/repo", "github"},
		{"github ssh alias", "git@github.com:owner/repo.git", "github"},
		{"github ssh-over-443 url", "ssh://git@ssh.github.com:443/owner/repo.git", "github"},
		{"github ssh-over-443 scp", "git@ssh.github.com:owner/repo.git", "github"},
		{"github ssh url", "ssh://git@github.com/owner/repo.git", "github"},
		{"github ssh url with port", "ssh://git@github.com:22/owner/repo.git", "github"},
		{"github git protocol", "git://github.com/owner/repo.git", "github"},
		{"github mixed case", "https://GitHub.com/owner/repo", "github"},
		{"github with at-sign in path", "https://github.com/foo@bar/repo", "github"},
		{"ghe.com tenant https", "https://acme.ghe.com/owner/repo.git", "github"},
		{"ghe.com tenant ssh", "acme@acme.ghe.com:owner/repo.git", "github"},
		{"ghe.com tenant mixed case", "https://My-Corp.GHE.COM/Owner/Repo", "github"},

		// GitLab — recognised without CLI config.
		{"gitlab https", "https://gitlab.com/group/repo", "gitlab"},
		{"gitlab https subgroup", "https://gitlab.com/group/sub/repo", "gitlab"},
		{"gitlab https with .git", "https://gitlab.com/group/repo.git", "gitlab"},
		{"gitlab ssh alias", "git@gitlab.com:group/repo.git", "gitlab"},
		{"gitlab ssh alias subgroup", "git@gitlab.com:group/sub/repo.git", "gitlab"},
		{"gitlab ssh url", "ssh://git@gitlab.com/group/repo.git", "gitlab"},

		// Unrecognised without CLI config → "".
		{"empty", "", ""},
		{"whitespace", "   ", ""},
		{"bitbucket", "https://bitbucket.org/owner/repo", ""},
		{"gitea self-hosted", "https://git.example.com/owner/repo", ""},
		{"unconfigured ghes", "https://github.acme.corp/owner/repo.git", ""},
		{"unconfigured self-hosted gitlab", "https://gitlab.acme.corp/group/repo.git", ""},
		{"bare ghe.com", "https://ghe.com/owner/repo", ""},
		{"ghe.com api subdomain", "https://api.acme.ghe.com/owner/repo", ""},
		{"ghe.com ssh subdomain", "ssh://git@ssh.acme.ghe.com:443/owner/repo.git", ""},
		{"github non-default web port", "https://github.com:8443/owner/repo", ""},
		{"github subdomain", "https://api.github.com/owner/repo", ""},
		{"gitlab subdomain", "https://about.gitlab.com/group/repo", ""},
		{"plain ssh server", "user@example.com:repo.git", ""},
		{"local bare path", "/var/lib/git/repo.git", ""},

		// Lookalike-host rejections (security regression guards).
		{"github lookalike domain", "https://evilgithub.com/owner/repo", ""},
		{"github subdomain attacker", "https://github.com.attacker.com/owner/repo", ""},
		{"gitlab lookalike domain", "https://evilgitlab.com/group/repo", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := core.classifyOrigin(originIdentity{url: tc.url, known: tc.url != ""}); got != tc.want {
				t.Errorf("classifyOrigin(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestClassifyOriginsWithCustomHosts(t *testing.T) {
	t.Parallel()
	core := NewCore(WithStaticForgeHosts(map[string]string{
		"github.acme.corp":          "github",
		"gitlab.mycompany.com":      "gitlab",
		"gitlab.mycompany.com:8443": "gitlab",
		"[::1]:8443":                "github",
		"both.corp.test":            "ambiguous",
	}))
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"ghes https", "https://github.acme.corp/owner/repo.git", "github"},
		{"ghes ssh", "git@github.acme.corp:owner/repo.git", "github"},
		{"ghes ssh custom port", "ssh://git@github.acme.corp:2222/owner/repo.git", "github"},
		{"self-hosted gitlab https", "https://gitlab.mycompany.com/group/repo", "gitlab"},
		{"self-hosted gitlab ssh", "git@gitlab.mycompany.com:group/repo.git", "gitlab"},
		{"self-hosted gitlab explicit web port", "https://gitlab.mycompany.com:8443/group/repo.git", "gitlab"},
		{"different web port on same host stays unconfigured", "https://gitlab.mycompany.com:9443/group/repo.git", ""},
		{"ipv6 web authority", "https://[::1]:8443/owner/repo.git", "github"},
		{"ambiguous host classifies empty", "https://both.corp.test/owner/repo.git", ""},
		{"lookalike domain", "https://evil-gitlab.mycompany.com.attacker.com/x/y", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := core.classifyOrigin(originIdentity{url: tc.url, known: true}); got != tc.want {
				t.Errorf("classifyOrigin(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestStaticHostsReclassifyWithoutWaitingForOriginTTL(t *testing.T) {
	t.Parallel()
	repo := initGitRepo(t)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://gitlab.mycompany.com/group/repo.git")

	core := NewCore()
	if got := core.DetectForge(repo); got != "" {
		t.Fatalf("DetectForge before config = %q, want empty", got)
	}

	// Updating the host catalog takes effect immediately on the next read
	// because forgeCache caches the origin identity, not a stale forge string.
	core.SetIsolatedForgeHosts(map[string]string{"gitlab.mycompany.com": "gitlab"})
	if got := core.DetectForge(repo); got != "gitlab" {
		t.Errorf("DetectForge after adding host = %q, want gitlab", got)
	}

	core.SetIsolatedForgeHosts(nil)
	if got := core.DetectForge(repo); got != "" {
		t.Errorf("DetectForge after clearing host = %q, want empty", got)
	}
}

func TestInvalidateAllForgeCacheClearsEveryEntry(t *testing.T) {
	t.Parallel()
	core := NewCore()
	now := core.nowFn()
	core.recordOrigin("/repo/a", originIdentity{url: "https://github.com/owner/a.git", known: true}, now)
	core.recordOrigin("/repo/b", originIdentity{url: "https://gitlab.com/owner/b.git", known: true}, now)

	core.InvalidateAllForgeCache()

	core.forgeCacheMu.RLock()
	defer core.forgeCacheMu.RUnlock()
	if len(core.forgeCache) != 0 {
		t.Fatalf("forgeCache size = %d, want 0", len(core.forgeCache))
	}
}

// forgeFor dispatches on the detected forge; an unsupported origin gets the
// nullForge (empty ID).
func TestDetectForgeReadsOriginURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		originURL string
		want      string
	}{
		{"github", "https://github.com/owner/repo.git", "github"},
		{"ghe.com", "https://acme.ghe.com/owner/repo.git", "github"},
		{"gitlab", "git@gitlab.com:group/repo.git", "gitlab"},
		{"unconfigured self-hosted", "https://git.example.com/owner/repo", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initGitRepo(t)
			testutil.RunGit(t, repo, "remote", "add", "origin", tc.originURL)

			if got := NewCore().DetectForge(repo); got != tc.want {
				t.Errorf("DetectForge() = %q, want %q", got, tc.want)
			}
			if got := NewCore().forgeFor(repo).ID(); got != tc.want {
				t.Errorf("forgeFor().ID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDetectForgeReturnsEmptyForNoOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, cwd string }{
		{"repo without origin", initGitRepo(t)},
		{"not a repo", t.TempDir()},
		{"empty cwd", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewCore().DetectForge(tc.cwd); got != "" {
				t.Errorf("DetectForge(%q) = %q, want empty", tc.cwd, got)
			}
		})
	}
}

// TestDetectForgeCachesResults pins the perf optimisation that repeated
// DetectForge calls within forgeDetectionTTL do NOT shell out for
// `git remote get-url origin` again. The cache mirrors prCache's
// discipline — same TTL pattern, same nowFn override for tests.
func TestDetectForgeCachesResults(t *testing.T) {
	t.Parallel()
	repo := initGitRepo(t)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/owner/repo.git")

	core := NewCore()
	cwd, err := filepath.Abs(repo)
	if err != nil {
		t.Fatalf("Abs(): %v", err)
	}

	// First call: cold cache → shell out + cache.
	if got := core.DetectForge(cwd); got != "github" {
		t.Fatalf("first DetectForge = %q, want github", got)
	}

	// Mutate the origin URL on disk; the cache must still return the
	// previously-classified value because the TTL hasn't elapsed.
	testutil.RunGit(t, repo, "remote", "set-url", "origin", "https://gitlab.com/owner/repo.git")
	if got := core.DetectForge(cwd); got != "github" {
		t.Errorf("warm DetectForge after URL change = %q, want github (cached)", got)
	}

	// Drive nowFn past the TTL → cache miss → re-shell-out → new value.
	core.nowFn = func() time.Time { return time.Now().Add(forgeDetectionTTL + time.Second) }
	if got := core.DetectForge(cwd); got != "gitlab" {
		t.Errorf("post-TTL DetectForge = %q, want gitlab", got)
	}
}

func TestRecordOriginReplacesExisting(t *testing.T) {
	t.Parallel()
	core := NewCore()
	cwd := t.TempDir()
	now := core.nowFn()

	core.recordOrigin(cwd, originIdentity{url: "https://github.com/owner/repo.git", known: true}, now)
	if got := core.DetectForge(cwd); got != "github" {
		t.Fatalf("DetectForge after seed = %q, want github", got)
	}

	core.recordOrigin(cwd, originIdentity{url: "https://gitlab.com/owner/repo.git", known: true}, now)
	if got := core.DetectForge(cwd); got != "gitlab" {
		t.Fatalf("DetectForge after re-seed = %q, want gitlab", got)
	}
}

// TestInvalidateForgeCache pins the contract that the public
// invalidation API drops the cached entry for cwd, so the next
// DetectForge call re-runs origin URL classification.
func TestInvalidateForgeCache(t *testing.T) {
	t.Parallel()
	repo := initGitRepo(t)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/owner/repo.git")

	core := NewCore()
	if got := core.DetectForge(repo); got != "github" {
		t.Fatalf("first DetectForge = %q, want github", got)
	}

	// Mutate origin behind DetectForge's cache.
	testutil.RunGit(t, repo, "remote", "set-url", "origin", "https://gitlab.com/owner/repo.git")

	// Without invalidation the cache wins (verified in
	// TestDetectForgeCachesResults). With invalidation the next call
	// re-classifies.
	core.InvalidateForgeCache(repo)
	if got := core.DetectForge(repo); got != "gitlab" {
		t.Errorf("DetectForge after InvalidateForgeCache = %q, want gitlab", got)
	}
}

// TestInvalidateForgeCacheIsScopedToCwd confirms invalidation only
// drops the targeted cwd's entry.
func TestInvalidateForgeCacheIsScopedToCwd(t *testing.T) {
	t.Parallel()
	core := NewCore()
	now := core.nowFn()
	core.recordOrigin("/repo/a", originIdentity{url: "https://github.com/owner/a.git", known: true}, now)
	core.recordOrigin("/repo/b", originIdentity{url: "https://gitlab.com/owner/b.git", known: true}, now)

	core.InvalidateForgeCache("/repo/a")

	core.forgeCacheMu.RLock()
	_, hasA := core.forgeCache["/repo/a"]
	entryB, hasB := core.forgeCache["/repo/b"]
	core.forgeCacheMu.RUnlock()

	if hasA {
		t.Error("InvalidateForgeCache did not drop /repo/a")
	}
	if !hasB || core.classifyOrigin(entryB.origin) != "gitlab" {
		t.Error("InvalidateForgeCache should not have touched /repo/b")
	}
}
