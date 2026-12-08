package readonlytools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/mockexec"
)

// fakeRG is an rg that records each run's arguments and prints out to
// stdout and stderr to stderr, then exits with code; files out.N, err.N
// and code.N replace them for run N, counting from 1. CI has no rg, so
// these tests are what checks grepRG there.
type fakeRG struct {
	env toolEnv
	dir string
}

func newFakeRG(t *testing.T, out, stderr string, code int) fakeRG {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{"out": out, "err": stderr, "code": strconv.Itoa(code)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`d='%s'
for a in "$@"; do printf '%%s\000' "$a"; done >> "$d/runs"
printf '\n' >> "$d/runs"
n=$(wc -l < "$d/runs" | tr -d ' ')
pick() { if [ -f "$d/$1.$n" ]; then echo "$d/$1.$n"; else echo "$d/$1"; fi; }
cat "$(pick out)"
cat "$(pick err)" >&2
exit "$(cat "$(pick code)")"
`, dir)
	return fakeRG{env: toolEnv{rg: mockexec.Write(t, filepath.Join(dir, "rg"), script)}, dir: dir}
}

// set replaces the file name in the fake's directory.
func (f fakeRG) set(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runs is each run's arguments.
func (f fakeRG) runs(t *testing.T) [][]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		out = append(out, strings.Split(strings.TrimSuffix(line, "\x00"), "\x00"))
	}
	return out
}

// files is what a run was given after `--`.
func files(argv []string) []string {
	i := slices.Index(argv, "--")
	if i < 0 {
		return nil
	}
	return argv[i+1:]
}

// Searching a directory with no glob, rg walks it with the flags that keep
// it inside the workspace and its output in the Go search's format.
func TestGrepRGWalksADirectory(t *testing.T) {
	t.Parallel()
	_, repo := newRepo(t)
	plain := openRoot(t, t.TempDir())
	for _, tc := range []struct {
		root  Root
		args  map[string]any
		files []string
	}{
		{repo, map[string]any{"pattern": "x"}, []string{}},
		{repo, map[string]any{"pattern": "x", "path": "internal"}, []string{"internal"}},
		{plain, map[string]any{"pattern": "x", "ignore_case": true, "fixed_strings": true, "context": 2}, []string{}},
	} {
		rg := newFakeRG(t, "", "", 1)
		if got := mustCall(t, rg.env, tc.root, "grep", tc.args); !strings.HasPrefix(got, "0 ") {
			t.Fatalf("grep %v: %q", tc.args, got)
		}
		runs := rg.runs(t)
		if len(runs) != 1 {
			t.Fatalf("grep %v: %d runs", tc.args, len(runs))
		}
		argv := runs[0]
		for _, want := range []string{"--no-config", "--with-filename", "--hidden", "--crlf", "--glob=!.git", "--max-filesize=1M", "--regexp=x"} {
			if !slices.Contains(argv, want) {
				t.Errorf("grep %v: argv %q lacks %s", tc.args, argv, want)
			}
		}
		if slices.ContainsFunc(argv, func(a string) bool { return strings.HasPrefix(a, "--sort") || a == "--null" || a == "--follow" }) {
			t.Errorf("grep %v: argv %q", tc.args, argv)
		}
		if got := files(argv); !slices.Equal(got, tc.files) {
			t.Errorf("grep %v: files %q, want %q", tc.args, got, tc.files)
		}
		// Outside a repository rg skips what the walk skips; in one,
		// .gitignore alone decides.
		if skips := slices.Contains(argv, "--glob=!build/"); skips != (tc.root == plain) {
			t.Errorf("grep %v: argv %q", tc.args, argv)
		}
		if tc.root == plain && !slices.Contains(argv, "--ignore-case") || tc.root == plain && !slices.Contains(argv, "--context=2") {
			t.Errorf("grep %v: argv %q", tc.args, argv)
		}
	}
}

// With a glob, or a file named outright, rg is given exactly the files the
// Go search would read: .gitignore applied to a listing, not overridden by
// the glob; a named file even when ignored; never a symlink, a binary or a
// large file.
func TestGrepRGIsGivenTheFilesToRead(t *testing.T) {
	t.Parallel()
	dir, root := newRepo(t)
	writeFile(t, dir, "bin.go", "x\x00y\n")
	writeFile(t, dir, "big.go", strings.Repeat("a", grepFileMax+1))
	if err := os.Symlink("main.go", filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  map[string]any
		files []string
	}{
		{map[string]any{"pattern": "x", "glob": "*.go"}, []string{"internal/util/util.go", "main.go"}},
		{map[string]any{"pattern": "x", "glob": "*.txt"}, []string{"notes/untracked.txt"}},
		{map[string]any{"pattern": "x", "path": "ignored.txt"}, []string{"ignored.txt"}},
		{map[string]any{"pattern": "x", "path": "main.go", "glob": "*.go"}, []string{"main.go"}},
		{map[string]any{"pattern": "x", "path": "main.go", "glob": "*.md"}, nil},
		{map[string]any{"pattern": "x", "path": "big.go"}, nil},
		{map[string]any{"pattern": "x", "path": "bin.go"}, nil},
	} {
		rg := newFakeRG(t, "", "", 1)
		if got := mustCall(t, rg.env, root, "grep", tc.args); got != "0 matches" {
			t.Fatalf("grep %v: %q", tc.args, got)
		}
		if tc.files == nil {
			if _, err := os.Stat(filepath.Join(rg.dir, "runs")); err == nil {
				t.Errorf("grep %v: rg ran with no file to read: %q", tc.args, rg.runs(t))
			}
			continue
		}
		runs := rg.runs(t)
		if len(runs) != 1 {
			t.Fatalf("grep %v: %d runs", tc.args, len(runs))
		}
		got := files(runs[0])
		slices.Sort(got)
		if !slices.Equal(got, tc.files) {
			t.Errorf("grep %v: files %q, want %q", tc.args, got, tc.files)
		}
	}
}

// A glob matching more names than one argv holds runs rg several times,
// each name once, and with context a `--` separates one run's output from
// the next.
func TestGrepRGRunsInBoundedChunks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const n = 700
	long := strings.Repeat("d", 200)
	for i := range n {
		writeFile(t, dir, fmt.Sprintf("%s%03d.txt", long, i), "x\n")
	}
	root := openRoot(t, dir)
	rg := newFakeRG(t, "a.txt:1:x\n", "", 0)
	got := mustCall(t, rg.env, root, "grep", map[string]any{"pattern": "x", "glob": "*.txt", "context": 1, "max_results": 400})
	runs := rg.runs(t)
	if len(runs) < 2 {
		t.Fatalf("%d runs", len(runs))
	}
	var all []string
	for _, argv := range runs {
		names := files(argv)
		size := 0
		for _, name := range names {
			size += len(name) + 1
		}
		if size >= rgArgMax+len(names[len(names)-1])+1 {
			t.Errorf("a run was given %d bytes of names", size)
		}
		all = append(all, names...)
	}
	slices.Sort(all)
	if len(all) != n || len(slices.Compact(all)) != n {
		t.Errorf("%d names over %d runs, want each of %d once", len(all), len(runs), n)
	}
	want := strings.TrimSuffix(strings.Repeat("a.txt:1:x\n--\n", len(runs)), "\n--\n")
	if wantReply := fmt.Sprintf("%d lines\n%s", 2*len(runs)-1, want); got != wantReply {
		t.Errorf("got %q, want %q", got, wantReply)
	}

	// A later run that fails with no output of its own fails the search,
	// though an earlier run printed matches.
	rg = newFakeRG(t, "a.txt:1:x\n", "", 0)
	rg.set(t, "out.2", "")
	rg.set(t, "err.2", "boom")
	rg.set(t, "code.2", "2")
	if got, err := callTool(t, rg.env, root, "grep", map[string]any{"pattern": "x", "glob": "*.txt"}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("a failed second run: %q, %v", got, err)
	}
}

// With files_only rg names each file with a NUL after it, which the reply
// turns into a name per line.
func TestGrepRGFilesOnly(t *testing.T) {
	t.Parallel()
	_, root := newRepo(t)
	rg := newFakeRG(t, "a.go\x00b.go\x00", "", 0)
	if got, want := mustCall(t, rg.env, root, "grep", map[string]any{"pattern": "x", "files_only": true}), "2 files\na.go\nb.go"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if argv := rg.runs(t)[0]; !slices.Contains(argv, "--files-with-matches") || !slices.Contains(argv, "--null") {
		t.Errorf("argv %q", argv)
	}
}

// rg's exit status: 1 is no match; 2 is an error, which still answers when
// rg printed matches or found nothing to search, and fails otherwise with
// rg's message. A full sink ends the search truncated.
func TestGrepRGExitStatus(t *testing.T) {
	t.Parallel()
	_, root := newRepo(t)
	many := strings.Repeat("a.txt:1:x\n", 50)
	for _, tc := range []struct {
		name, out, stderr string
		code              int
		want, wantErr     string
	}{
		{"match", "a.txt:1:x\n", "", 0, "1 match\na.txt:1:x", ""},
		{"no match", "", "", 1, "0 matches", ""},
		{"error among matches", "a.txt:1:x\n", "b.txt: Permission denied", 2, "1 match\na.txt:1:x", ""},
		{"nothing to search", "", "No files were searched, which means ripgrep probably applied a filter you didn't expect.", 2, "0 matches", ""},
		{"error", "", "regex parse error: boom", 2, "", "regex parse error: boom"},
		{"truncated", many, "", 0, "2 matches (truncated)\na.txt:1:x\na.txt:1:x", ""},
	} {
		for _, glob := range []string{"", "*.go"} {
			rg := newFakeRG(t, tc.out, tc.stderr, tc.code)
			got, err := callTool(t, rg.env, root, "grep", map[string]any{"pattern": "x", "glob": glob, "max_results": 2})
			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("%s glob %q: %q, %v", tc.name, glob, got, err)
				}
			case err != nil || got != tc.want:
				t.Errorf("%s glob %q: %q, %v, want %q", tc.name, glob, got, err, tc.want)
			}
		}
	}
}
