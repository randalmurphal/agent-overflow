package git

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/forgeapi"
	"agent-overflow/internal/testutil"
)

func testCLIEnv(t *testing.T, goos string, home string, vars map[string]string) cliHostEnv {
	t.Helper()
	// Always isolate XDG_CONFIG_DIRS so tests never read the developer's /etc/xdg.
	defaultSysDir := t.TempDir()
	return cliHostEnv{
		goos: goos,
		getenv: func(k string) string {
			if v, ok := vars[k]; ok {
				return v
			}
			if k == "XDG_CONFIG_DIRS" {
				return defaultSysDir
			}
			return ""
		},
		homeDir:  func() (string, error) { return home, nil },
		statFile: os.Stat,
		openFile: os.Open,
	}
}

func writeTestConfigFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// Chmod explicitly so process umask (e.g. 0o022) does not strip group-write bits under test.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestCLIForgeHostsDiscoveryPrecedenceAndEnvVars(t *testing.T) {
	t.Parallel()

	t.Run("gh GH_CONFIG_DIR overrides XDG and default even when absent", func(t *testing.T) {
		home := t.TempDir()
		writeTestConfigFile(t, filepath.Join(home, ".config", "gh", "hosts.yml"), "github.fallback.corp:\n  oauth_token: secret\n", 0o600)
		emptyDir := t.TempDir()
		cat := newForgeHostCatalog(time.Now)
		cat.setCLI(testCLIEnv(t, "linux", home, map[string]string{"GH_CONFIG_DIR": emptyDir}))

		if got := cat.lookup("github.fallback.corp"); got.outcome != forgeHostUnknown {
			t.Fatalf("GH_CONFIG_DIR absent fell back to ~/.config/gh: %+v", got)
		}
		writeTestConfigFile(t, filepath.Join(emptyDir, "hosts.yml"), "github.override.corp:\n  oauth_token: secret\n", 0o600)
		cat.forceRefresh()
		if got := cat.lookup("github.override.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
			t.Fatalf("GH_CONFIG_DIR override = %+v, want github", got)
		}
	})

	t.Run("glab legacy config precedes XDG and macOS platform path", func(t *testing.T) {
		home := t.TempDir()
		xdg := t.TempDir()
		writeTestConfigFile(t, filepath.Join(home, ".config", "glab-cli", "config.yml"), "hosts:\n  gitlab.legacy.corp:\n    token: secret\n", 0o600)
		writeTestConfigFile(t, filepath.Join(xdg, "glab-cli", "config.yml"), "hosts:\n  gitlab.xdg.corp:\n    token: secret\n", 0o600)
		writeTestConfigFile(t, filepath.Join(home, "Library", "Application Support", "glab-cli", "config.yml"), "hosts:\n  gitlab.mac.corp:\n    token: secret\n", 0o600)

		cat := newForgeHostCatalog(time.Now)
		cat.setCLI(testCLIEnv(t, "darwin", home, map[string]string{"XDG_CONFIG_HOME": xdg}))
		if got := cat.lookup("gitlab.legacy.corp"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("legacy glab config = %+v, want gitlab", got)
		}
		if got := cat.lookup("gitlab.xdg.corp"); got.outcome != forgeHostUnknown {
			t.Fatalf("XDG config shadowed legacy glab config: %+v", got)
		}
	})

	t.Run("glab falls through absent XDG user config to system XDG_CONFIG_DIRS", func(t *testing.T) {
		home := t.TempDir()
		xdg := t.TempDir()
		sysDir := t.TempDir()
		writeTestConfigFile(t, filepath.Join(sysDir, "glab-cli", "config.yml"), "hosts:\n  gitlab.sys.corp:\n    token: secret\n", 0o644)

		cat := newForgeHostCatalog(time.Now)
		cat.setCLI(testCLIEnv(t, "linux", home, map[string]string{
			"XDG_CONFIG_HOME": xdg,
			"XDG_CONFIG_DIRS": sysDir,
		}))
		if got := cat.lookup("gitlab.sys.corp"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("system glab config = %+v, want gitlab", got)
		}
	})

	t.Run("glab Unix permission checks and chmod recovery", func(t *testing.T) {
		home := t.TempDir()
		userCfg := filepath.Join(home, ".config", "glab-cli", "config.yml")
		writeTestConfigFile(t, userCfg, "hosts:\n  gitlab.perm.corp:\n    token: secret\n", 0o644)

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		cat := newForgeHostCatalog(func() time.Time { return now })
		cat.setCLI(testCLIEnv(t, "linux", home, nil))

		// Group/other-readable user config is refused by glab.
		if got := cat.lookup("gitlab.perm.corp"); got.outcome != forgeHostUnknown {
			t.Fatalf("0644 user glab config = %+v, want unknown", got)
		}
		// Tightening to 0600 without changing size or mtime recovers on refresh.
		if err := os.Chmod(userCfg, 0o600); err != nil {
			t.Fatal(err)
		}
		cat.forceRefresh()
		if got := cat.lookup("gitlab.perm.corp"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("after chmod 0600 = %+v, want gitlab", got)
		}

		// Group-writable system config is refused.
		sysDir := t.TempDir()
		sysCfg := filepath.Join(sysDir, "glab-cli", "config.yml")
		writeTestConfigFile(t, sysCfg, "hosts:\n  gitlab.syswrite.corp:\n    token: secret\n", 0o664)
		catSys := newForgeHostCatalog(func() time.Time { return now })
		catSys.setCLI(testCLIEnv(t, "linux", t.TempDir(), map[string]string{"XDG_CONFIG_DIRS": sysDir}))
		if got := catSys.lookup("gitlab.syswrite.corp"); got.outcome != forgeHostUnknown {
			t.Fatalf("0664 system glab config = %+v, want unknown", got)
		}
	})

	t.Run("glab same-host api_host port admitted, third-party api_host ignored", func(t *testing.T) {
		home := t.TempDir()
		writeTestConfigFile(t, filepath.Join(home, ".config", "glab-cli", "config.yml"), `hosts:
  git.split.corp:
    api_host: git.split.corp:3443
    token: secret
  git.proxy.corp:
    api_host: gateway.other.corp:8443
    token: secret
`, 0o600)
		cat := newForgeHostCatalog(time.Now)
		cat.setCLI(testCLIEnv(t, "linux", home, nil))

		if got := cat.lookup("git.split.corp"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("bare host = %+v, want gitlab", got)
		}
		if got := cat.lookup("git.split.corp:3443"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("same-host api_host port = %+v, want gitlab", got)
		}
		if got := cat.lookup("gateway.other.corp:8443"); got.outcome != forgeHostUnknown {
			t.Fatalf("third-party api_host must not become a standalone login: %+v", got)
		}
	})

	t.Run("Windows gh AppData and glab LocalAppData paths", func(t *testing.T) {
		home := t.TempDir()
		appData := t.TempDir()
		localAppData := t.TempDir()
		writeTestConfigFile(t, filepath.Join(appData, "GitHub CLI", "hosts.yml"), "ghes.win.corp:\n  oauth_token: secret\n", 0o600)
		writeTestConfigFile(t, filepath.Join(localAppData, "glab-cli", "config.yml"), "hosts:\n  gitlab.win.corp:\n    token: secret\n", 0o644)

		cat := newForgeHostCatalog(time.Now)
		cat.setCLI(testCLIEnv(t, "windows", home, map[string]string{
			"AppData":      appData,
			"LocalAppData": localAppData,
		}))
		if got := cat.lookup("ghes.win.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
			t.Fatalf("windows gh = %+v, want github", got)
		}
		if got := cat.lookup("gitlab.win.corp"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("windows glab = %+v, want gitlab", got)
		}
	})

	t.Run("GH_HOST and GITLAB_HOST > GITLAB_URI precedence and bad syntax rejected", func(t *testing.T) {
		cat := newForgeHostCatalog(time.Now)
		cat.setCLI(testCLIEnv(t, "linux", t.TempDir(), map[string]string{
			"GH_HOST":     "ghes.env.corp",
			"GITLAB_HOST": "https://gitlab.primary.corp:8443",
			"GITLAB_URI":  "https://gitlab.secondary.corp",
		}))
		if got := cat.lookup("ghes.env.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
			t.Fatalf("GH_HOST = %+v, want github", got)
		}
		if got := cat.lookup("gitlab.primary.corp:8443"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("GITLAB_HOST = %+v, want gitlab", got)
		}
		if got := cat.lookup("gitlab.secondary.corp"); got.outcome != forgeHostUnknown {
			t.Fatalf("GITLAB_URI should not apply when GITLAB_HOST is set: %+v", got)
		}
		glOnly := newForgeHostCatalog(time.Now)
		glOnly.setCLI(testCLIEnv(t, "linux", t.TempDir(), map[string]string{
			"GL_HOST": "https://gitlab.glhost.corp",
		}))
		if got := glOnly.lookup("gitlab.glhost.corp"); got.outcome != forgeHostKnown || got.forge != "gitlab" {
			t.Fatalf("GL_HOST = %+v, want gitlab", got)
		}
		for _, bad := range []string{
			"user:pass@gitlab.evil.corp",
			"https://user:pass@gitlab.evil.corp",
			"https://gitlab.evil.corp?q=1",
			"https://gitlab.evil.corp#frag",
			"https://gitlab.evil.corp/path",
		} {
			if _, ok := forgeapi.NormalizeHostAuthority(bad, true); ok {
				t.Errorf("forgeapi.NormalizeHostAuthority(%q) accepted invalid input", bad)
			}
		}
	})
}

func TestCLIForgeHostsFileSafetySymlinksAndTransientOpenRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ghDir := filepath.Join(dir, "gh")
	glabDir := filepath.Join(dir, "glab")

	// Non-regular gh/hosts.yml (directory): must never reach openFile.
	if err := os.MkdirAll(filepath.Join(ghDir, "hosts.yml"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Oversized glab config (> 256 KiB): must never reach openFile.
	oversized := "hosts:\n  gitlab.huge.corp:\n    token: " + string(make([]byte, maxCLIHostConfigBytes+1024)) + "\n"
	writeTestConfigFile(t, filepath.Join(glabDir, "config.yml"), oversized, 0o600)

	var opens atomic.Int32
	env := testCLIEnv(t, "linux", t.TempDir(), map[string]string{
		"GH_CONFIG_DIR":   ghDir,
		"GLAB_CONFIG_DIR": glabDir,
	})
	env.openFile = func(p string) (*os.File, error) {
		opens.Add(1)
		return os.Open(p)
	}
	cat := newForgeHostCatalog(time.Now)
	cat.setCLI(env)
	if got := cat.lookup("gitlab.huge.corp"); got.outcome != forgeHostUnknown {
		t.Fatalf("oversized config = %+v, want unknown", got)
	}
	if opens.Load() != 0 {
		t.Fatalf("non-regular or oversized config reached openFile %d times, want 0", opens.Load())
	}

	// Symlink to regular config works; symlink to directory is rejected without openFile.
	target := filepath.Join(dir, "real-hosts.yml")
	writeTestConfigFile(t, target, "ghes.sym.corp:\n  oauth_token: tok\n", 0o600)
	symDir := filepath.Join(dir, "sym-gh")
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(symDir, "hosts.yml")); err != nil {
		t.Fatal(err)
	}
	symEnv := testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GH_CONFIG_DIR": symDir})
	catSym := newForgeHostCatalog(time.Now)
	catSym.setCLI(symEnv)
	if got := catSym.lookup("ghes.sym.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
		t.Fatalf("symlink to regular hosts.yml = %+v, want github", got)
	}

	// Transient open failure (EACCES) must NOT be cached as a valid empty snapshot.
	var failFirst atomic.Bool
	failFirst.Store(true)
	errEnv := testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GH_CONFIG_DIR": symDir})
	errEnv.openFile = func(p string) (*os.File, error) {
		if failFirst.Swap(false) {
			return nil, fs.ErrPermission
		}
		return os.Open(p)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	catErr := newForgeHostCatalog(func() time.Time { return now })
	catErr.setCLI(errEnv)
	if got := catErr.lookup("ghes.sym.corp"); got.outcome != forgeHostUnknown {
		t.Fatalf("during EACCES = %+v, want unknown", got)
	}
	catErr.forceRefresh()
	if got := catErr.lookup("ghes.sym.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
		t.Fatalf("after EACCES cleared (identical stat metadata) = %+v, want github", got)
	}

	// Post-open TOCTOU guard: stat sees a valid 0600 glab config, but open lands
	// on a different (0644) file; readBoundedRegularFile must reject it.
	toctouDir := t.TempDir()
	goodCfg := filepath.Join(toctouDir, "config.yml")
	badCfg := filepath.Join(t.TempDir(), "swapped.yml")
	writeTestConfigFile(t, goodCfg, "hosts:\n  gl.good.corp:\n    token: secret\n", 0o600)
	writeTestConfigFile(t, badCfg, "hosts:\n  gl.swapped.corp:\n    token: secret\n", 0o644)
	toctouEnv := testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GLAB_CONFIG_DIR": toctouDir})
	toctouEnv.openFile = func(p string) (*os.File, error) {
		if p == goodCfg {
			return os.Open(badCfg)
		}
		return os.Open(p)
	}
	catTOCTOU := newForgeHostCatalog(time.Now)
	catTOCTOU.setCLI(toctouEnv)
	if got := catTOCTOU.lookup("gl.swapped.corp"); got.outcome != forgeHostUnknown {
		t.Fatalf("swapped file between stat and open = %+v, want unknown", got)
	}
}

func TestCLIForgeHostsAtomicReplaceEqualLengthSameMtimeAndInPlaceRefresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hostsPath := filepath.Join(dir, "hosts.yml")
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	now := fixedTime
	cat := newForgeHostCatalog(func() time.Time { return now })
	cat.setCLI(testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GH_CONFIG_DIR": dir}))

	// 1. Create initial hosts.yml with fixed mtime.
	writeTestConfigFile(t, hostsPath, "ghes-aaa.corp:\n  oauth_token: a\n", 0o600)
	if err := os.Chtimes(hostsPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if got := cat.lookup("ghes-aaa.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
		t.Fatalf("initial = %+v, want github", got)
	}

	// 2. Atomic rename with EQUAL-LENGTH hostname and IDENTICAL mtime:
	// detected via os.SameFile (inode change) once coalesce window passes.
	tmp := filepath.Join(dir, "hosts.yml.tmp")
	writeTestConfigFile(t, tmp, "ghes-bbb.corp:\n  oauth_token: b\n", 0o600)
	if err := os.Chtimes(tmp, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, hostsPath); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if got := cat.lookup("ghes-aaa.corp"); got.outcome != forgeHostUnknown {
		t.Fatalf("logged-out equal-length host after atomic replace = %+v, want unknown", got)
	}
	if got := cat.lookup("ghes-bbb.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
		t.Fatalf("new equal-length host after atomic replace = %+v, want github", got)
	}

	// 3. In-place equal-size edit with IDENTICAL mtime: detected immediately on explicit forceRefresh.
	writeTestConfigFile(t, hostsPath, "ghes-ccc.corp:\n  oauth_token: c\n", 0o600)
	if err := os.Chtimes(hostsPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	cat.forceRefresh()
	if got := cat.lookup("ghes-bbb.corp"); got.outcome != forgeHostUnknown {
		t.Fatalf("old host after in-place equal-size edit + forceRefresh = %+v, want unknown", got)
	}
	if got := cat.lookup("ghes-ccc.corp"); got.outcome != forgeHostKnown || got.forge != "github" {
		t.Fatalf("new host after in-place equal-size edit + forceRefresh = %+v, want github", got)
	}

	// 4. Delete hosts.yml -> host becomes unknown.
	if err := os.Remove(hostsPath); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if got := cat.lookup("ghes-ccc.corp"); got.outcome != forgeHostUnknown {
		t.Fatalf("after delete = %+v, want unknown", got)
	}
}

func TestWithIsolatedForgeCLIsBlocksCLIHostDiscoveryInEitherOptionOrder(t *testing.T) {
	dir := t.TempDir()
	writeTestConfigFile(t, filepath.Join(dir, "hosts.yml"), "ghes.dev.corp:\n  oauth_token: secret\n", 0o600)
	t.Setenv("GH_CONFIG_DIR", dir)

	for _, tc := range []struct {
		name string
		opts []CoreOption
	}{
		{"cli then isolated", []CoreOption{WithCLIForgeHosts(), WithIsolatedForgeCLIs("", nil)}},
		{"isolated then cli", []CoreOption{WithIsolatedForgeCLIs("", nil), WithCLIForgeHosts()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := NewCore(tc.opts...)
			if got := core.forgeHosts.lookup("ghes.dev.corp"); got.outcome != forgeHostUnknown {
				t.Fatalf("isolated Core discovered developer GH_CONFIG_DIR host: %+v", got)
			}
		})
	}
}

func TestDirectReferenceAdmissionAmbiguityAndLogoutAfterWarmup(t *testing.T) {
	t.Parallel()
	var tokenReads atomic.Int32
	uncalledSource := &countingTokenSource{
		count: &tokenReads,
		err:   errors.New("unexpected credential read"),
	}
	prodSvc, err := forgeapi.New(forgeapi.Options{Version: "test", TokenSource: uncalledSource})
	if err != nil {
		t.Fatal(err)
	}
	defer prodSvc.Close()

	// Unconfigured custom host, forge mismatch, and ambiguous host: zero token reads.
	dir := t.TempDir()
	writeTestConfigFile(t, filepath.Join(dir, "gh", "hosts.yml"), "ambig.corp:\n  oauth_token: a\n", 0o600)
	writeTestConfigFile(t, filepath.Join(dir, "glab", "config.yml"), "hosts:\n  ambig.corp:\n    token: b\n  only-gitlab.corp:\n    token: c\n", 0o600)

	core := NewCore(
		WithForgeAPI(prodSvc),
		withCLIForgeHostsEnv(testCLIEnv(t, "linux", t.TempDir(), map[string]string{
			"GH_CONFIG_DIR":   filepath.Join(dir, "gh"),
			"GLAB_CONFIG_DIR": filepath.Join(dir, "glab"),
		})),
	)
	for _, tc := range []struct {
		name    string
		ref     PRReference
		wantSub string
	}{
		{"unconfigured host", PRReference{Forge: "github", Host: "unconfigured.corp", Namespace: "o", Repo: "r", Number: 1}, "not configured in gh"},
		{"forge mismatch", PRReference{Forge: "github", Host: "only-gitlab.corp", Namespace: "o", Repo: "r", Number: 1}, "configured for GitLab, not GitHub"},
		{"ambiguous host", PRReference{Forge: "github", Host: "ambig.corp", Namespace: "o", Repo: "r", Number: 1}, "both gh and glab"},
		{"unconfigured port-qualified gh host", PRReference{Forge: "github", Host: "ghes.corp:8443", Namespace: "o", Repo: "r", Number: 1}, "does not support custom ports"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := core.ReadPR(t.Context(), tc.ref, PRReadParts{Detail: true}, nil, nil)
			var actionErr *ForgeActionError
			if !errors.As(err, &actionErr) || actionErr.Kind != ForgeErrorRefused || !strings.Contains(actionErr.Message, tc.wantSub) {
				t.Fatalf("ReadPR(%s) = %v, want ForgeErrorRefused containing %q", tc.name, err, tc.wantSub)
			}
		})
	}
	if _, _, err := core.FetchAttachment(t.Context(), RepoReference{Forge: "github", Host: "unconfigured.corp", Namespace: "o", Repo: "r"}, "https://unconfigured.corp/user-attachments/assets/1", 1024); err == nil {
		t.Fatal("FetchAttachment on unconfigured host succeeded")
	}
	if tokenReads.Load() != 0 {
		t.Fatalf("rejected references triggered %d token reads, want 0", tokenReads.Load())
	}

	// Warm a client via real hosts.yml, then log out (remove host) and verify
	// subsequent ReadPR refuses with ForgeErrorRefused and zero further HTTP hits.
	ghDir := t.TempDir()
	hostsFile := filepath.Join(ghDir, "hosts.yml")
	writeTestConfigFile(t, hostsFile, "github.acme.corp:\n  oauth_token: a\n", 0o600)

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		switch r.URL.Path {
		case "/github/rest/meta":
			_, _ = w.Write([]byte(`{"installed_version":"3.23.0"}`))
		case "/github/graphql":
			_, _ = w.Write([]byte(githubTickJSON(t, githubMergeRepo(nil), githubMergePull(nil))))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	isoSvc, err := forgeapi.New(forgeapi.Options{Version: "test", Isolated: &forgeapi.Isolated{BaseURL: srv.URL, Token: "test-token"}})
	if err != nil {
		t.Fatal(err)
	}
	defer isoSvc.Close()

	warmCore := NewCore(
		WithForgeAPI(isoSvc),
		withCLIForgeHostsEnv(testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GH_CONFIG_DIR": ghDir})),
	)
	ref := PRReference{Forge: "github", Host: "github.acme.corp", Namespace: "o", Repo: "r", Number: 7}
	if _, err := warmCore.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil); err != nil {
		t.Fatalf("warm ReadPR: %v", err)
	}
	hitsAfterWarm := httpHits.Load()

	if err := os.Remove(hostsFile); err != nil {
		t.Fatal(err)
	}
	warmCore.InvalidateAllForgeCache()
	_, err = warmCore.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil)
	var actionErr *ForgeActionError
	if !errors.As(err, &actionErr) || actionErr.Kind != ForgeErrorRefused {
		t.Fatalf("ReadPR after logout = %v, want ForgeErrorRefused", err)
	}
	if httpHits.Load() != hitsAfterWarm {
		t.Fatalf("ReadPR after logout made %d extra HTTP calls, want 0", httpHits.Load()-hitsAfterWarm)
	}

	// Verify logout also zeroed the cached credential in forgeapi.Service: a
	// fresh catalog lookup on a Service with a counting TokenSource triggers
	// ZeroToken so re-adding the host forces a fresh credential read.
	var reauthReads atomic.Int32
	reauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer reauthSrv.Close()
	reauthSvc, err := forgeapi.New(forgeapi.Options{
		Version: "test",
		TokenSource: &countingTokenSource{
			count: &reauthReads,
			token: []byte("tok-v1"),
			info:  forgeapi.SourceInfo{Header: forgeapi.AuthPrivateToken, APIProtocol: "http", APIHost: strings.TrimPrefix(reauthSrv.URL, "http://")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reauthSvc.Close()
	glDir := t.TempDir()
	glCfg := filepath.Join(glDir, "config.yml")
	writeTestConfigFile(t, glCfg, "hosts:\n  gl.zero.corp:\n    token: tok\n", 0o600)
	zeroCore := NewCore(
		WithForgeAPI(reauthSvc),
		withCLIForgeHostsEnv(testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GLAB_CONFIG_DIR": glDir})),
	)
	cl, err := zeroCore.gitlabAPI("gl.zero.corp")
	if err != nil {
		t.Fatalf("gitlabAPI before logout: %v", err)
	}
	if _, err := cl.Do(t.Context(), forgeapi.Request{Path: "user"}); err != nil {
		t.Fatalf("warm Do: %v", err)
	}
	if reauthReads.Load() != 1 {
		t.Fatalf("token reads before logout = %d, want 1", reauthReads.Load())
	}
	if err := os.Remove(glCfg); err != nil {
		t.Fatal(err)
	}
	zeroCore.InvalidateAllForgeCache()
	if _, err := zeroCore.gitlabAPI("gl.zero.corp"); err == nil {
		t.Fatal("gitlabAPI after logout succeeded")
	}
	// Re-adding the host must re-read credentials because logout zeroed the cached token.
	writeTestConfigFile(t, glCfg, "hosts:\n  gl.zero.corp:\n    token: tok2\n", 0o600)
	zeroCore.InvalidateAllForgeCache()
	cl2, err := zeroCore.gitlabAPI("gl.zero.corp")
	if err != nil {
		t.Fatalf("gitlabAPI after re-login: %v", err)
	}
	if _, err := cl2.Do(t.Context(), forgeapi.Request{Path: "user"}); err != nil {
		t.Fatalf("Do after re-login: %v", err)
	}
	if reauthReads.Load() != 2 {
		t.Fatalf("token reads after logout+re-login = %d, want 2 (cached token was not zeroed)", reauthReads.Load())
	}
}

// An in-flight GitLab branch lookup that completes after the host switched to
// GitHub must not cache or publish the GitLab MR under GitHub (including when
// the subsequent GitHub lookup fails).
func TestInFlightPRLookupDiscardedWhenHostSwitchesForge(t *testing.T) {
	t.Parallel()
	repo := initGitRepo(t)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://forge.corp/o/r.git")
	testutil.RunGit(t, repo, "checkout", "-b", "feat")
	testutil.RunGit(t, repo, "update-ref", "refs/remotes/origin/feat", "HEAD")

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	svc, _ := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
		switch {
		case call.Method == http.MethodGet && strings.Contains(call.Path, "merge_requests"):
			once.Do(func() {
				close(entered)
				<-release
			})
			return forgeAPIAnswer{Body: `[{"iid":9,"title":"GitLab MR","state":"opened","web_url":"https://forge.corp/o/r/-/merge_requests/9","source_branch":"feat","target_branch":"main","source_project_id":1,"project_id":1}]`}
		case call.Method == http.MethodGet && call.Path == "projects/o%2Fr":
			return forgeAPIAnswer{Body: `{"id":1,"path_with_namespace":"o/r"}`}
		case call.Method == http.MethodGet && call.Path == "meta":
			return forgeAPIAnswer{Status: http.StatusBadGateway}
		default:
			return forgeAPIAnswer{Status: http.StatusNotFound}
		}
	})
	core := NewCore(WithForgeAPI(svc), WithStaticForgeHosts(map[string]string{"forge.corp": "gitlab"}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = core.Status(t.Context(), repo)
	}()

	<-entered
	// Switch host from GitLab to GitHub while the GitLab lookup is in flight.
	core.SetIsolatedForgeHosts(map[string]string{"forge.corp": "github"})
	close(release)
	<-done

	fast, err := core.StatusFast(repo)
	if err != nil {
		t.Fatalf("StatusFast: %v", err)
	}
	if fast.Forge != "github" || fast.OpenPRURL != "" || fast.OpenPRNumber != 0 {
		t.Fatalf("StatusFast after forge switch = %+v, want github with no stale GitLab MR", fast)
	}
	// Even when the first GitHub lookup fails (GET meta 502), sticky fallback must not resurrect the GitLab MR.
	afterFail, err := core.Status(t.Context(), repo)
	if err != nil {
		t.Fatalf("Status after switch: %v", err)
	}
	if afterFail.Forge != "github" || afterFail.OpenPRURL != "" || afterFail.OpenPRNumber != 0 {
		t.Fatalf("Status after failed GitHub lookup = %+v, want no GitLab MR", afterFail)
	}
}

type countingTokenSource struct {
	count *atomic.Int32
	token []byte
	info  forgeapi.SourceInfo
	err   error
}

func (c *countingTokenSource) Token(_ context.Context, _, _ string) ([]byte, forgeapi.SourceInfo, error) {
	c.count.Add(1)
	if c.err != nil {
		return nil, forgeapi.SourceInfo{}, c.err
	}
	return append([]byte(nil), c.token...), c.info, nil
}
