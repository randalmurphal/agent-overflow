package readonlytools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/testutil/mockexec"
)

// Every flag that writes, runs a program, reads or writes a file outside
// the repository, or redirects git is refused, as is every unique prefix
// git would expand to one of them. The table is the allow-list's review
// surface: widening it is a deliberate diff here.
func TestGitReadRefusesEverythingOffTheAllowList(t *testing.T) {
	t.Parallel()
	root := openRoot(t, t.TempDir())
	for _, tc := range []struct {
		command string
		args    []string
	}{
		{"push", nil},
		{"config", nil},
		{"checkout", []string{"main"}},
		{"", nil},
		{"diff", []string{"-c", "core.pager=sh"}},
		{"diff", []string{"--config-env=core.pager=X"}},
		{"log", []string{"--git-dir=/tmp/x"}},
		{"log", []string{"--work-tree=/tmp"}},
		{"log", []string{"--exec-path=/tmp"}},
		{"status", []string{"-C", "/tmp"}},
		{"diff", []string{"--ext-diff"}},
		{"diff", []string{"--ext"}},
		{"diff", []string{"--textconv"}},
		{"show", []string{"--textconv"}},
		{"diff", []string{"--output=/tmp/x"}},
		{"diff", []string{"--out=/tmp/x"}},
		{"diff", []string{"--output", "/tmp/x"}},
		{"log", []string{"-o", "/tmp/x"}},
		{"diff", []string{"--no-index", "/etc/passwd", "x"}},
		{"diff", []string{"--no-ind"}},
		{"blame", []string{"--contents", "/etc/passwd", "--", "x"}},
		{"log", []string{"--pathspec-from-file=/etc/passwd"}},
		{"ls-files", []string{"--exclude-from=/etc/passwd"}},
		{"ls-files", []string{"-X", "/etc/passwd"}},
		{"log", []string{"--stdin"}},
		{"log", []string{"--show-signature"}},
		{"log", []string{"--format=%G?"}},
		{"show", []string{"--pretty=format:%GS"}},
		{"log", []string{"--format", "%h %GK"}},
		{"branch", []string{"-d", "main"}},
		{"branch", []string{"-D", "main"}},
		{"branch", []string{"--delete", "main"}},
		{"branch", []string{"-m", "a", "b"}},
		{"branch", []string{"-M", "b"}},
		{"branch", []string{"-c", "b"}},
		{"branch", []string{"--set-upstream-to=origin/main"}},
		{"branch", []string{"-u", "origin/main"}},
		{"branch", []string{"--edit-description"}},
		{"branch", []string{"-f", "x"}},
		{"branch", []string{"--show-current", "x"}},
		{"status", []string{"--short=x"}},
		{"status", []string{"-sb"}},
		{"log", []string{"-"}},
		{"log", []string{"--end-of-options", "x"}},
		{"show", []string{"../outside"}},
		{"show", []string{"/etc/passwd"}},
		{"log", []string{"--", "../outside"}},
		{"log", []string{"--", "/etc/passwd"}},
		{"log", []string{"--", ""}},
		{"log", []string{"-n"}},
		{"log", []string{"HEAD\nx"}},
	} {
		argv, err := gitReadArgv(root, tc.command, tc.args)
		if err == nil {
			t.Errorf("git_read %s %q allowed: %q", tc.command, tc.args, argv)
			continue
		}
		if _, _, ok := errorsx.PublicDetails(err); !ok {
			t.Errorf("git_read %s %q: refusal %v is not public", tc.command, tc.args, err)
		}
	}
}

// Allowed calls reach git with the fixed safe prefix, the command's own
// guards, and every value attached to its flag.
func TestGitReadArgvShapes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "src/a.go", "x")
	root := openRoot(t, dir)
	prefix := strings.Join(gitGlobal, " ")
	for _, tc := range []struct {
		command string
		args    []string
		want    string
	}{
		{"status", []string{"--short", "-b"}, "status --short -b"},
		{"diff", []string{"--stat", "HEAD~1..HEAD", "--", "src/a.go"}, "diff --no-ext-diff --no-textconv --stat HEAD~1..HEAD -- src/a.go"},
		{"log", []string{"-n", "5", "--oneline"}, "log --no-ext-diff --no-textconv -n5 --oneline"},
		{"log", []string{"-5", "--author", "-c evil"}, "log --no-ext-diff --no-textconv -5 --author=-c evil"},
		{"log", []string{"--format=%h %s", "--", "src/deleted.go"}, "log --no-ext-diff --no-textconv --format=%h %s -- src/deleted.go"},
		{"show", []string{"HEAD:src/a.go"}, "show --no-ext-diff --no-textconv HEAD:src/a.go"},
		{"blame", []string{"-L", "1,5", "--", "src/a.go"}, "blame --no-textconv -L1,5 -- src/a.go"},
		{"branch", nil, "branch --list"},
		{"branch", []string{"-vv", "newname"}, "branch --list -vv newname"},
		{"branch", []string{"--show-current"}, "branch --show-current"},
		{"rev-parse", []string{"--abbrev-ref", "HEAD"}, "rev-parse --abbrev-ref HEAD"},
		{"ls-files", []string{"--others", "--exclude-standard"}, "ls-files --others --exclude-standard"},
	} {
		argv, err := gitReadArgv(root, tc.command, tc.args)
		if err != nil {
			t.Errorf("git_read %s %q: %v", tc.command, tc.args, err)
			continue
		}
		if got := strings.Join(argv, " "); got != prefix+" "+tc.want {
			t.Errorf("git_read %s %q:\n got %s\nwant %s %s", tc.command, tc.args, got, prefix, tc.want)
		}
	}
}

// The child sees none of the app's GIT_* variables or ripgrep config, has
// its prompts closed, and stops repository discovery at the root.
func TestChildEnvIsolatesGit(t *testing.T) {
	t.Parallel()
	root := openRoot(t, t.TempDir())
	env := childEnv(root, []string{
		"PATH=/usr/bin", "HOME=/home/u", "GIT_DIR=/elsewhere/.git", "GIT_WORK_TREE=/elsewhere",
		"GIT_CONFIG_PARAMETERS='core.pager'='sh'", "GIT_EXTERNAL_DIFF=evil", "GIT_CEILING_DIRECTORIES=/", "RIPGREP_CONFIG_PATH=/x",
	})
	values := map[string][]string{}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		values[name] = append(values[name], value)
	}
	for _, gone := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_CONFIG_PARAMETERS", "GIT_EXTERNAL_DIFF", "RIPGREP_CONFIG_PATH"} {
		if _, ok := values[gone]; ok {
			t.Errorf("%s reached the child", gone)
		}
	}
	for name, want := range map[string]string{
		"PATH": "/usr/bin", "HOME": "/home/u", "GIT_TERMINAL_PROMPT": "0", "GIT_OPTIONAL_LOCKS": "0",
		"GIT_NO_LAZY_FETCH": "1", "GIT_PAGER": "cat", "GIT_CEILING_DIRECTORIES": filepath.Dir(root.Path()),
	} {
		if got := values[name]; !slices.Equal(got, []string{want}) {
			t.Errorf("%s = %q, want [%q]", name, got, want)
		}
	}
}

func TestGitReadInARepository(t *testing.T) {
	t.Parallel()
	dir, root := newRepo(t)
	writeFile(t, dir, "main.go", "package main\n\nfunc main() {}\n")

	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "status", "args": []string{"--short"}}); !strings.Contains(out, " M main.go") || !strings.HasPrefix(out, "git status: ") {
		t.Errorf("status:\n%s", out)
	}
	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "diff", "args": []string{"--", "main.go"}}); !strings.Contains(out, "-\tprintln(\"Hello\")") {
		t.Errorf("diff:\n%s", out)
	}
	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "log", "args": []string{"--oneline"}}); !strings.HasPrefix(out, "git log: 1 line\n") || !strings.Contains(out, "initial") {
		t.Errorf("log:\n%s", out)
	}
	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "blame", "args": []string{"-L", "1,2", "HEAD", "--", "main.go"}}); !strings.HasPrefix(out, "git blame: 2 lines\n") {
		t.Errorf("blame:\n%s", out)
	}
	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "show", "args": []string{"--stat", "-s", "--format=%s"}}); out != "git show: 1 line\ninitial" {
		t.Errorf("show: %q", out)
	}
	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "branch", "args": []string{"newname"}}); out != "git branch: 0 lines" {
		t.Errorf("branch pattern: %q", out)
	}
	if out := git(t, dir, "branch", "--list"); strings.Contains(out, "newname") {
		t.Errorf("git_read branch created a branch: %s", out)
	}
	if _, err := callTool(t, toolEnv{}, root, "git_read", map[string]any{"command": "show", "args": []string{"no-such-rev"}}); err == nil || !strings.Contains(err.Error(), "git show failed") {
		t.Errorf("bad revision: %v", err)
	}
	// Status never refreshes the index.
	index := filepath.Join(dir, ".git", "index")
	before, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "docs", "guide.md"), before.ModTime().Add(1e9), before.ModTime().Add(1e9)); err != nil {
		t.Fatal(err)
	}
	mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "status"})
	after, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("git_read status rewrote the index")
	}
}

// A linked worktree's .git file points into the main repository outside
// the workspace; git still reads it there.
func TestGitReadInALinkedWorktree(t *testing.T) {
	t.Parallel()
	main, _ := newRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, main, "worktree", "add", "-q", "-b", "feature", wt)
	root := openRoot(t, wt)
	out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "branch", "args": []string{"--show-current"}})
	if out != "git branch: 1 line\nfeature" {
		t.Errorf("worktree branch: %q", out)
	}
	if out := mustCall(t, toolEnv{}, root, "find_files", map[string]any{"pattern": "*.go"}); out != "2 files\ninternal/util/util.go\nmain.go" {
		t.Errorf("worktree find_files:\n%s", out)
	}
}

// A workspace inside someone else's repository is not that repository:
// discovery stops at the root, so its history stays out of reach.
func TestGitReadDoesNotReachAnEnclosingRepository(t *testing.T) {
	t.Parallel()
	dir, _ := newRepo(t)
	sub := filepath.Join(dir, "docs")
	root := openRoot(t, sub)
	_, err := callTool(t, toolEnv{}, root, "git_read", map[string]any{"command": "log"})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not a git repository") {
		t.Fatalf("log in a subdirectory of a repository: %v", err)
	}
}

// Output past the cap ends the child and marks the reply truncated.
func TestGitReadTruncatesLargeOutput(t *testing.T) {
	t.Parallel()
	dir, root := newRepo(t)
	writeFile(t, dir, "big.txt", strings.Repeat("a line of text that is long enough to add up quickly\n", 5000))
	git(t, dir, "add", "big.txt")
	git(t, dir, "commit", "-q", "-m", "big")
	out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "show", "args": []string{"HEAD:big.txt"}})
	summary, body, _ := strings.Cut(out, "\n")
	if !strings.HasSuffix(summary, "(truncated)") || len(body) > gitOutMax {
		t.Fatalf("summary %q, body %d bytes", summary, len(body))
	}
	if !strings.HasSuffix(body, "quickly") {
		t.Errorf("truncated body ends mid-line: %q", body[len(body)-20:])
	}
}

// A sink that has what it needs ends the child at once, even one that
// writes nothing more and so would never meet the closed pipe.
func TestRunChildEndsTheChildWhenTheSinkIsFull(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := openRoot(t, t.TempDir())
	begin := time.Now()
	res := runChild(context.Background(), root, &lineSink{maxLines: 1, maxBytes: 1 << 10}, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", "echo one; echo two; exec sleep 60")
	})
	if !res.stopped || res.timedOut {
		t.Fatalf("result %+v", res)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Fatalf("the child ran %v after its output was complete", took)
	}
}

// Cancelling the call while the child runs ends it at once.
func TestRunChildEndsTheChildWhenTheCallIsCancelled(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := openRoot(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := &callbackWriter{fn: cancel}
	begin := time.Now()
	res := runChild(ctx, root, started, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", "echo started; exec sleep 60")
	})
	if !started.called || res.err == nil || res.stopped || res.timedOut || ctx.Err() == nil {
		t.Fatalf("result %+v, started %v", res, started.called)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Fatalf("the cancelled child ran %v", took)
	}
}

type callbackWriter struct {
	fn     func()
	called bool
}

func (c *callbackWriter) Write(p []byte) (int, error) {
	if !c.called {
		c.called = true
		c.fn()
	}
	return len(p), nil
}

// Outside a repository git would diff two paths as plain files
// (implicit --no-index) and follow a symlink out of the workspace; inside
// one a positional argument that leads out through a symlink is refused.
func TestGitReadStaysInsideTheWorkspace(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writeFile(t, outside, "secret.txt", "topsecret\n")
	plain := t.TempDir()
	writeFile(t, plain, "a.txt", "a\n")
	writeFile(t, plain, "b.txt", "b\n")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(plain, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"diff", "status", "log"} {
		for _, args := range [][]string{{"a.txt", "b.txt"}, {"a.txt", "leak.txt"}} {
			out, err := callTool(t, toolEnv{}, openRoot(t, plain), "git_read", map[string]any{"command": command, "args": args})
			if err == nil || strings.Contains(out+err.Error(), "topsecret") || !strings.Contains(err.Error(), "not a git repository") {
				t.Errorf("%s %q outside a repository: %q, %v", command, args, out, err)
			}
		}
	}

	dir, root := newRepo(t)
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leakdir")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"main.go", "leak.txt"}, {"leakdir"}, {"leakdir/secret.txt"}, {"leakdir/missing.txt"}} {
		if out, err := callTool(t, toolEnv{}, root, "git_read", map[string]any{"command": "diff", "args": args}); err == nil {
			t.Errorf("diff %q allowed: %q", args, out)
		}
	}
	// Revisions are not paths and still pass.
	for _, args := range [][]string{{"HEAD"}, {"HEAD~0..HEAD", "--stat"}, {"HEAD:main.go"}, {"main"}} {
		if _, err := callTool(t, toolEnv{}, root, "git_read", map[string]any{"command": "show", "args": args}); err != nil {
			t.Errorf("show %q: %v", args, err)
		}
	}
	// An in-workspace tracked symlink after -- keeps its own pathspec rather
	// than being rewritten to its target, while escaping symlinks stay refused.
	if err := os.Symlink("main.go", filepath.Join(dir, "alias.go")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "alias.go")
	git(t, dir, "commit", "-q", "-m", "add symlink")
	if out := mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "ls-files", "args": []string{"--", "alias.go"}}); out != "git ls-files: 1 line\nalias.go" {
		t.Errorf("ls-files -- alias.go = %q, want alias.go", out)
	}
	if _, err := callTool(t, toolEnv{}, root, "git_read", map[string]any{"command": "ls-files", "args": []string{"--", "leak.txt"}}); err == nil {
		t.Error("ls-files -- leak.txt allowed an escaping symlink")
	}
}

// A repository configured to show signatures (log.showSignature) still
// never runs its signature program from git_read.
func TestGitReadNeverRunsTheSignatureProgram(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir, root := newRepo(t)
	calls := filepath.Join(t.TempDir(), "calls")
	gpg := filepath.Join(t.TempDir(), "gpg")
	// Signs with a fake signature and records every run.
	script := "#!/bin/sh\necho run >> '" + calls + "'\ncase \"$*\" in *--verify*) exit 0 ;; esac\ncat >/dev/null\nprintf '\\n[GNUPG:] SIG_CREATED D 1 8 00 0 X\\n' >&2\nprintf -- '-----BEGIN PGP SIGNATURE-----\\n\\nfake\\n-----END PGP SIGNATURE-----\\n'\n"
	mockexec.Write(t, gpg, script)
	git(t, dir, "config", "gpg.program", gpg)
	git(t, dir, "config", "log.showSignature", "true")
	git(t, dir, "commit", "-q", "--allow-empty", "-S", "-m", "signed")
	signing, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("the fake signature program never ran to sign: %v", err)
	}
	mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "log", "args": []string{"-n", "1"}})
	mustCall(t, toolEnv{}, root, "git_read", map[string]any{"command": "show", "args": []string{"-s"}})
	if after, _ := os.ReadFile(calls); len(after) != len(signing) {
		t.Fatalf("git_read ran the signature program %d times", strings.Count(string(after), "run")-strings.Count(string(signing), "run"))
	}
}
