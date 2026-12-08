package readonlytools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// grep answers the same in both modes: rg when installed, the Go search
// otherwise. rg prints files in the order its threads finish them, so
// lines are compared as sets, and a truncated reply by its summary and size.
func TestGrepModesAgree(t *testing.T) {
	t.Parallel()
	dir, root := newRepo(t)
	writeFile(t, dir, "bin.dat", "hello\x00binary\n")
	git(t, dir, "add", "bin.dat")
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"pattern": "hello"}, "3 matches\ndocs/guide.md:3:Say hello.\ninternal/util/util.go:4:func Hello() string { return \"hello\" }\nnotes/untracked.txt:1:hello untracked"},
		{map[string]any{"pattern": "HELLO", "ignore_case": true, "files_only": true}, "4 files\ndocs/guide.md\ninternal/util/util.go\nmain.go\nnotes/untracked.txt"},
		{map[string]any{"pattern": "Hello()", "fixed_strings": true}, "1 match\ninternal/util/util.go:4:func Hello() string { return \"hello\" }"},
		{map[string]any{"pattern": "Hello", "glob": "*.go"}, "3 matches\ninternal/util/util.go:3:// Hello greets.\ninternal/util/util.go:4:func Hello() string { return \"hello\" }\nmain.go:4:\tprintln(\"Hello\")"},
		{map[string]any{"pattern": "Hello", "path": "internal"}, "2 matches\ninternal/util/util.go:3:// Hello greets.\ninternal/util/util.go:4:func Hello() string { return \"hello\" }"},
		{map[string]any{"pattern": "greets", "context": 1}, "3 lines\ninternal/util/util.go-2-\ninternal/util/util.go:3:// Hello greets.\ninternal/util/util.go-4-func Hello() string { return \"hello\" }"},
		{map[string]any{"pattern": "nothing-matches-this"}, "0 matches"},
		// A file named outright keeps its name on each line, and the glob
		// still filters it.
		{map[string]any{"pattern": "Hello", "path": "internal/util/util.go"}, "2 matches\ninternal/util/util.go:3:// Hello greets.\ninternal/util/util.go:4:func Hello() string { return \"hello\" }"},
		{map[string]any{"pattern": "Hello", "path": "internal/util/util.go", "glob": "*.go", "files_only": true}, "1 file\ninternal/util/util.go"},
		{map[string]any{"pattern": "Hello", "path": "internal/util/util.go", "glob": "*.md"}, "0 matches"},
		{map[string]any{"pattern": "Hello", "path": "internal/util/util.go", "glob": "!*.go"}, "0 matches"},
		// A file named outright is searched even when .gitignore lists it,
		// and skipped when it is binary, as a walk skips it.
		{map[string]any{"pattern": "hello", "path": "ignored.txt"}, "1 match\nignored.txt:1:hello from an ignored file"},
		{map[string]any{"pattern": "hello", "path": "ignored.txt", "glob": "*.md"}, "0 matches"},
		{map[string]any{"pattern": "hello", "path": "bin.dat"}, "0 matches"},
		{map[string]any{"pattern": "hello", "glob": "*.dat"}, "0 matches"},
		// Brace alternatives mean the same in both modes.
		{map[string]any{"pattern": "hello", "ignore_case": true, "glob": "*.{md,txt}"}, "2 matches\ndocs/guide.md:3:Say hello.\nnotes/untracked.txt:1:hello untracked"},
		{map[string]any{"pattern": "hello", "ignore_case": true, "context": 1, "glob": "*.{md,txt}"}, "4 lines\ndocs/guide.md-2-\ndocs/guide.md:3:Say hello.\n--\nnotes/untracked.txt:1:hello untracked"},
		{map[string]any{"pattern": "hello", "ignore_case": true, "glob": "{docs,notes}/**"}, "2 matches\ndocs/guide.md:3:Say hello.\nnotes/untracked.txt:1:hello untracked"},
		{map[string]any{"pattern": "hello", "ignore_case": true, "max_results": 2}, "2 matches (truncated)\ndocs/guide.md:3:Say hello.\ninternal/util/util.go:3:// Hello greets."},
	}
	for mode, env := range envs(t) {
		for _, tc := range cases {
			if got := mustCall(t, env, root, "grep", tc.args); !sameReply(got, tc.want) {
				t.Errorf("%s grep %v:\n got %q\nwant %q", mode, tc.args, got, tc.want)
			}
		}
	}
}

// Neither mode reads a file through a symlink that leads outside the
// workspace, nor a path outside it.
func TestGrepStaysInsideTheWorkspace(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writeFile(t, outside, "secret.txt", "topsecret\n")
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "nothing here\n")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leakdir")); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, dir)
	for mode, env := range envs(t) {
		for _, args := range []map[string]any{{"pattern": "topsecret"}, {"pattern": "topsecret", "glob": "*"}} {
			if got := mustCall(t, env, root, "grep", args); got != "0 matches" {
				t.Errorf("%s grep %v: followed a symlink out: %q", mode, args, got)
			}
		}
		for _, path := range []string{"leak.txt", "leakdir", "..", outside} {
			if _, err := callTool(t, env, root, "grep", map[string]any{"pattern": "topsecret", "path": path}); err == nil {
				t.Errorf("%s: path %q allowed", mode, path)
			}
		}
	}
}

// A workspace with nothing to search has no matches in either mode.
func TestGrepFindsNothingInAnEmptyWorkspace(t *testing.T) {
	t.Parallel()
	root := openRoot(t, t.TempDir())
	for mode, env := range envs(t) {
		if got := mustCall(t, env, root, "grep", map[string]any{"pattern": "x"}); got != "0 matches" {
			t.Errorf("%s: %q", mode, got)
		}
	}
}

func TestGrepRefusesBadInput(t *testing.T) {
	t.Parallel()
	_, root := newRepo(t)
	for mode, env := range envs(t) {
		for _, args := range []map[string]any{
			{},
			{"pattern": ""},
			{"pattern": "("},
			{"pattern": "x", "unknown": true},
			{"pattern": "x", "path": "missing"},
			{"pattern": "x", "glob": "*.{go"},
			{"pattern": "x", "glob": "*}.go"},
			{"pattern": "x", "glob": "{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}"},
		} {
			if _, err := callTool(t, env, root, "grep", args); err == nil {
				t.Errorf("%s grep %v succeeded", mode, args)
			}
		}
	}
}

// The output cap holds whole lines and marks the reply truncated.
func TestGrepBoundsOutputBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for i := range 200 {
		writeFile(t, dir, fmt.Sprintf("f%03d.txt", i), strings.Repeat("match "+strings.Repeat("x", 300)+"\n", 2))
	}
	root := openRoot(t, dir)
	for mode, env := range envs(t) {
		out := mustCall(t, env, root, "grep", map[string]any{"pattern": "match", "max_results": 400})
		summary, body, _ := strings.Cut(out, "\n")
		if !strings.HasSuffix(summary, "(truncated)") || len(body) > grepOutMax {
			t.Errorf("%s: summary %q, body %d bytes", mode, summary, len(body))
		}
		if !strings.HasSuffix(body, "x") {
			t.Errorf("%s: body ends mid-line", mode)
		}
	}
}

func TestFindFilesInARepository(t *testing.T) {
	t.Parallel()
	_, root := newRepo(t)
	for args, want := range map[string]string{
		`{}`:                                       "5 files\n.gitignore\ndocs/guide.md\ninternal/util/util.go\nmain.go\nnotes/untracked.txt",
		`{"pattern":"*.go"}`:                       "2 files\ninternal/util/util.go\nmain.go",
		`{"pattern":"internal/**/*.go"}`:           "1 file\ninternal/util/util.go",
		`{"pattern":"**/*.md"}`:                    "1 file\ndocs/guide.md",
		`{"pattern":"!*.go","path":"docs"}`:        "1 file\ndocs/guide.md",
		`{"path":"notes"}`:                         "1 file\nnotes/untracked.txt",
		`{"pattern":"*.go","max_results":1}`:       "1 file (truncated)\ninternal/util/util.go",
		`{"pattern":"*.{go,md}"}`:                  "3 files\ndocs/guide.md\ninternal/util/util.go\nmain.go",
		`{"pattern":"{docs,notes}/**"}`:            "2 files\ndocs/guide.md\nnotes/untracked.txt",
		`{"pattern":"!*.{go,md,txt}"}`:             "1 file\n.gitignore",
		`{"pattern":"{a,{internal/util,x}}/*.go"}`: "1 file\ninternal/util/util.go",
	} {
		if got := mustCall(t, toolEnv{}, root, "find_files", rawJSON(args)); got != want {
			t.Errorf("find_files %s:\n got %q\nwant %q", args, got, want)
		}
	}
	for _, args := range []string{`{"path":".."}`, `{"pattern":"[x"}`, `{"path":"missing"}`, `{"pattern":"*.{go"}`, `{"pattern":"*}.go"}`, `{"pattern":"{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}"}`} {
		if _, err := callTool(t, toolEnv{}, root, "find_files", rawJSON(args)); err == nil {
			t.Errorf("find_files %s succeeded", args)
		}
	}
}

// In a repository .gitignore alone decides what is searched: a tracked
// build/ directory is listed and searched in both modes.
func TestTrackedBuildOutputIsSearched(t *testing.T) {
	t.Parallel()
	dir, root := newRepo(t)
	writeFile(t, dir, "build/gen.go", "// generated\n")
	git(t, dir, "add", "build/gen.go")
	if got := mustCall(t, toolEnv{}, root, "find_files", map[string]any{"pattern": "build/**"}); got != "1 file\nbuild/gen.go" {
		t.Errorf("find_files: %q", got)
	}
	for mode, env := range envs(t) {
		for _, args := range []map[string]any{
			{"pattern": "generated"},
			{"pattern": "generated", "glob": "*.go"},
		} {
			if got, want := mustCall(t, env, root, "grep", args), "1 match\nbuild/gen.go:1:// generated"; got != want {
				t.Errorf("%s grep %v: %q, want %q", mode, args, got, want)
			}
		}
	}
}

// Outside a repository both modes skip the ignored directory names, with
// or without a glob.
func TestGrepOutsideARepositorySkipsIgnoredDirs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "needle\n")
	writeFile(t, dir, "node_modules/c.txt", "needle\n")
	writeFile(t, dir, "sub/dist/d.txt", "needle\n")
	root := openRoot(t, dir)
	for mode, env := range envs(t) {
		for _, args := range []map[string]any{{"pattern": "needle"}, {"pattern": "needle", "glob": "*.txt"}} {
			if got, want := mustCall(t, env, root, "grep", args), "1 match\na.txt:1:needle"; got != want {
				t.Errorf("%s grep %v: %q, want %q", mode, args, got, want)
			}
		}
	}
}

// A line ending in CRLF matches `$` in both modes and is printed as it is
// in the file.
func TestGrepModesAgreeOnCRLF(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "c.txt", "say hello\r\nbye\r\n")
	root := openRoot(t, dir)
	for mode, env := range envs(t) {
		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			{map[string]any{"pattern": "hello$"}, "1 match\nc.txt:1:say hello\r"},
			{map[string]any{"pattern": "hello$", "context": 1, "glob": "*.txt"}, "2 lines\nc.txt:1:say hello\r\nc.txt-2-bye\r"},
		} {
			if got := mustCall(t, env, root, "grep", tc.args); got != tc.want {
				t.Errorf("%s grep %v: %q, want %q", mode, tc.args, got, tc.want)
			}
		}
	}
}

// A file over grepFileMax is skipped in both modes, also when it is named
// outright or matched by a glob.
func TestGrepSkipsLargeFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "big.txt", strings.Repeat("a", grepFileMax)+"\nneedle\n")
	writeFile(t, dir, "small.txt", "needle\n")
	root := openRoot(t, dir)
	for mode, env := range envs(t) {
		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			{map[string]any{"pattern": "needle"}, "1 match\nsmall.txt:1:needle"},
			{map[string]any{"pattern": "needle", "glob": "*.txt"}, "1 match\nsmall.txt:1:needle"},
			{map[string]any{"pattern": "needle", "path": "big.txt"}, "0 matches"},
		} {
			if got := mustCall(t, env, root, "grep", tc.args); got != tc.want {
				t.Errorf("%s grep %v: %q, want %q", mode, tc.args, got, tc.want)
			}
		}
	}
}

// Outside a repository the walk skips the ignored directory names and
// never descends through a symlink.
func TestFindFilesOutsideARepository(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writeFile(t, outside, "secret.go", "x")
	dir := t.TempDir()
	writeFile(t, dir, "a.go", "x")
	writeFile(t, dir, "sub/b.go", "x")
	writeFile(t, dir, "node_modules/c.go", "x")
	writeFile(t, dir, "sub/dist/d.go", "x")
	if err := os.Symlink(outside, filepath.Join(dir, "leakdir")); err != nil {
		t.Fatal(err)
	}
	root := openRoot(t, dir)
	if got := mustCall(t, toolEnv{}, root, "find_files", map[string]any{"pattern": "*.go"}); got != "2 files\na.go\nsub/b.go" {
		t.Errorf("walk: %q", got)
	}
}

// sameReply compares two replies' summaries, and their output lines as
// sets, or by count when the reply is truncated.
func sameReply(got, want string) bool {
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	if gotLines[0] != wantLines[0] || len(gotLines) != len(wantLines) {
		return false
	}
	if strings.HasSuffix(gotLines[0], "(truncated)") {
		return true
	}
	slices.Sort(gotLines[1:])
	slices.Sort(wantLines[1:])
	return slices.Equal(gotLines, wantLines)
}

func rawJSON(s string) map[string]any {
	var out map[string]any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		panic(err)
	}
	return out
}
