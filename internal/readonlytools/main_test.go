package readonlytools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/providerpath"
)

func TestMain(m *testing.M) { os.Exit(providerpath.Run(m)) }

// writeFile creates name under dir with its parent directories.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// git runs a setup command in dir with the developer's config shut out.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func openRoot(t *testing.T, dir string) Root {
	t.Helper()
	root, err := OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// newRepo is a repository with one commit, a gitignored file, an
// untracked file and a nested directory.
func newRepo(t *testing.T) (string, Root) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	writeFile(t, dir, ".gitignore", "ignored.txt\n")
	writeFile(t, dir, "main.go", "package main\n\nfunc main() {\n\tprintln(\"Hello\")\n}\n")
	writeFile(t, dir, "internal/util/util.go", "package util\n\n// Hello greets.\nfunc Hello() string { return \"hello\" }\n")
	writeFile(t, dir, "docs/guide.md", "# Guide\n\nSay hello.\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "initial")
	writeFile(t, dir, "ignored.txt", "hello from an ignored file\n")
	writeFile(t, dir, "notes/untracked.txt", "hello untracked\n")
	return dir, openRoot(t, dir)
}

// envs are the grep modes to test: the Go fallback always, rg when this
// machine has it.
func envs(t *testing.T) map[string]toolEnv {
	t.Helper()
	out := map[string]toolEnv{"go": {}}
	if rg, err := exec.LookPath("rg"); err == nil {
		out["rg"] = toolEnv{rg: rg}
	} else {
		t.Log("rg is not installed; only the Go fallback runs")
	}
	return out
}

func callTool(t *testing.T, env toolEnv, root Root, name string, args any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return call(context.Background(), env, root, name, raw)
}

func mustCall(t *testing.T, env toolEnv, root Root, name string, args any) string {
	t.Helper()
	out, err := callTool(t, env, root, name, args)
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return out
}
