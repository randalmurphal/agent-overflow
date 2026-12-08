package uitrace

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Append writes each non-blank line once, its line ending normalized.
func TestAppendWritesJSONLines(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"two lines", []string{`{"label":"chat.state","data":{"threadId":"thread-1"}}`, `{"label":"chat.dom"}`},
			`{"label":"chat.state","data":{"threadId":"thread-1"}}` + "\n" + `{"label":"chat.dom"}` + "\n"},
		{"blank lines skipped", []string{"", "   ", `{"a":1}`, "\r\n"}, `{"a":1}` + "\n"},
		{"trailing newline stripped", []string{`{"a":1}` + "\r\n"}, `{"a":1}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, err := New(t.TempDir())
			if err != nil {
				t.Fatalf("New returned error: %v", err)
			}
			path, err := tr.Append(tc.lines)
			if err != nil {
				t.Fatalf("Append returned error: %v", err)
			}
			if path != tr.path {
				t.Fatalf("Append path = %q, want %q", path, tr.path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read trace file: %v", err)
			}
			if string(data) != tc.want {
				t.Fatalf("content = %q, want %q", data, tc.want)
			}
		})
	}
}

func TestNewErrorsWritesSeparateFile(t *testing.T) {
	configDir := t.TempDir()
	tr, err := NewErrors(configDir)
	if err != nil {
		t.Fatalf("NewErrors returned error: %v", err)
	}

	want := filepath.Join(configDir, DirName, ErrorFileName)
	if tr.path != want {
		t.Fatalf("path = %q, want %q", tr.path, want)
	}
	if _, err := tr.Append([]string{`{"kind":"error"}`}); err != nil {
		t.Fatalf("Append returned error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(configDir, DirName, FileName)); !os.IsNotExist(err) {
		t.Fatalf("render trace file unexpectedly present (err=%v)", err)
	}
}

func TestNewErrorsRequiresConfigDir(t *testing.T) {
	if _, err := NewErrors(""); err == nil {
		t.Fatal("NewErrors(\"\") returned nil error")
	}
}

// A batch with any bad line is refused whole, before the file is created.
func TestAppendRejectsABadBatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		// json.Valid accepts newlines as inter-token whitespace, so without
		// the explicit check this single "line" would write three physical
		// lines — a forged standalone record plus dangling fragments.
		{"embedded newlines", []string{"{\"a\":\n{\"injected\":\"fake record\"}\n}"}, "embedded newlines"},
		{"invalid JSON", []string{`{"label":`}, "not valid JSON"},
		{"oversized line", []string{`{"value":"` + strings.Repeat("x", MaxLineBytes) + `"}`}, "max"},
		{"oversized batch", slices.Repeat([]string{`{"value":"` + strings.Repeat("x", 3000) + `"}`}, MaxBatchLines), "batch"},
		{"too many lines", slices.Repeat([]string{`{"x":1}`}, MaxBatchLines+1), "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, err := New(t.TempDir())
			if err != nil {
				t.Fatalf("New returned error: %v", err)
			}
			_, err = tr.Append(tc.lines)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one containing %q", err, tc.want)
			}
			if _, err := os.Stat(tr.path); !os.IsNotExist(err) {
				t.Fatalf("rejected batch still created the file (err=%v)", err)
			}
		})
	}
}

func TestAppendUsesPrivatePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not stable on Windows")
	}
	dir := t.TempDir()
	traceDir := filepath.Join(dir, DirName)
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	if _, err := tr.Append([]string{`{"label":"chat.state"}`}); err != nil {
		t.Fatalf("Append returned error: %v", err)
	}

	assertMode(t, traceDir, 0o700)
	assertMode(t, tr.path, 0o600)
}

func TestAppendEmptyBatchIsNoOp(t *testing.T) {
	tr, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	path, err := tr.Append(nil)
	if err != nil {
		t.Fatalf("Append(nil) returned error: %v", err)
	}
	if path != tr.path {
		t.Fatalf("Append(nil) path = %q, want %q", path, tr.path)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected no trace file on empty batch, stat err = %v", err)
	}
}

// The first rotation finds no predecessor; the second replaces the first.
func TestAppendRotatesAtMaxFileBytes(t *testing.T) {
	dir := t.TempDir()
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, DirName), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, fill := range []string{"a", "b"} {
		// Pre-seed the trace file at MaxFileBytes so any non-empty append
		// pushes size+pending past the cap and forces rotation.
		bulk := strings.Repeat(fill, MaxFileBytes)
		if err := os.WriteFile(tr.path, []byte(bulk), 0644); err != nil {
			t.Fatalf("seed trace file: %v", err)
		}

		if _, err := tr.Append([]string{`{"a":1}`}); err != nil {
			t.Fatalf("rotation of %q: Append returned error: %v", fill, err)
		}

		rotated, err := os.ReadFile(tr.path + ".1")
		if err != nil {
			t.Fatalf("read rotated file: %v", err)
		}
		if string(rotated) != bulk {
			t.Fatalf("rotation of %q: rotated file is %d bytes starting %.8q, want the %d-byte trace it replaced",
				fill, len(rotated), rotated, len(bulk))
		}

		current, err := os.ReadFile(tr.path)
		if err != nil {
			t.Fatalf("read current file: %v", err)
		}
		if string(current) != `{"a":1}`+"\n" {
			t.Fatalf("current file = %q, want single appended line", current)
		}
	}
}

func TestNewRequiresConfigDir(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Fatal("New(\"\") returned nil error")
	}
}

func TestPathLayout(t *testing.T) {
	dir := t.TempDir()
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	want := filepath.Join(dir, DirName, FileName)
	if tr.path != want {
		t.Fatalf("path = %q, want %q", tr.path, want)
	}
}

func TestBookmarkConcatenatesRotationAndCurrent(t *testing.T) {
	dir := t.TempDir()
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, DirName), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Pre-seed rotation + current with distinct content so the bookmark
	// concatenation order is observable (older history first).
	if err := os.WriteFile(tr.path+".1", []byte(`{"seq":1}`+"\n"), 0644); err != nil {
		t.Fatalf("seed rotation: %v", err)
	}
	if err := os.WriteFile(tr.path, []byte(`{"seq":2}`+"\n"), 0644); err != nil {
		t.Fatalf("seed current: %v", err)
	}

	bookmark, err := tr.Bookmark(time.Date(2026, 5, 19, 20, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Bookmark returned error: %v", err)
	}
	want := filepath.Join(dir, DirName, BookmarkSubdir, "bug-report-20260519T203000Z.jsonl")
	if bookmark != want {
		t.Fatalf("bookmark path = %q, want %q", bookmark, want)
	}

	data, err := os.ReadFile(bookmark)
	if err != nil {
		t.Fatalf("read bookmark: %v", err)
	}
	wantContent := `{"seq":1}` + "\n" + `{"seq":2}` + "\n"
	if string(data) != wantContent {
		t.Fatalf("bookmark content = %q, want %q", data, wantContent)
	}
}

func TestBookmarkWhenOnlyCurrentExists(t *testing.T) {
	dir := t.TempDir()
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, DirName), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(tr.path, []byte(`{"seq":1}`+"\n"), 0644); err != nil {
		t.Fatalf("seed current: %v", err)
	}

	bookmark, err := tr.Bookmark(time.Date(2026, 5, 19, 21, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Bookmark returned error: %v", err)
	}
	data, err := os.ReadFile(bookmark)
	if err != nil {
		t.Fatalf("read bookmark: %v", err)
	}
	if string(data) != `{"seq":1}`+"\n" {
		t.Fatalf("bookmark content = %q, want single line", data)
	}
}

func TestBookmarkWhenNoTraceExistsReturnsEmpty(t *testing.T) {
	dir := t.TempDir()
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	bookmark, err := tr.Bookmark(time.Date(2026, 5, 19, 22, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Bookmark returned error: %v", err)
	}
	if bookmark != "" {
		t.Fatalf("bookmark path = %q, want empty string when no trace data exists", bookmark)
	}
	// No empty file should be left behind to pollute the bookmarks dir.
	bookmarkDir := filepath.Join(dir, DirName, BookmarkSubdir)
	entries, err := os.ReadDir(bookmarkDir)
	if err != nil {
		t.Fatalf("read bookmark dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("bookmark dir has %d entries, want 0", len(entries))
	}
}

func TestPruneBookmarksOlderThan(t *testing.T) {
	dir := t.TempDir()
	bookmarkDir := filepath.Join(dir, DirName, BookmarkSubdir)
	if err := os.MkdirAll(bookmarkDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	now := time.Now()
	cutoff := now.Add(-7 * 24 * time.Hour)

	files := []struct {
		name     string
		mtime    time.Time
		wantGone bool
		describe string
	}{
		{
			name:     "bug-report-20260101T120000Z.jsonl",
			mtime:    now.Add(-30 * 24 * time.Hour),
			wantGone: true,
			describe: "old bookmark: removed",
		},
		{
			name:     "bug-report-20260520T120000Z.jsonl",
			mtime:    now.Add(-1 * time.Hour),
			wantGone: false,
			describe: "recent bookmark: kept",
		},
		{
			name:     "bug-report-edge.jsonl",
			mtime:    cutoff, // mtime equal to cutoff is NOT strictly older
			wantGone: false,
			describe: "boundary mtime: kept (strict <)",
		},
		{
			name:     "not-a-bookmark.txt",
			mtime:    now.Add(-30 * 24 * time.Hour),
			wantGone: false,
			describe: "unrelated file: ignored",
		},
		{
			name:     "bug-report-no-extension",
			mtime:    now.Add(-30 * 24 * time.Hour),
			wantGone: false,
			describe: "missing .jsonl suffix: ignored",
		},
	}

	for _, f := range files {
		path := filepath.Join(bookmarkDir, f.name)
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", f.name, err)
		}
		if err := os.Chtimes(path, f.mtime, f.mtime); err != nil {
			t.Fatalf("chtimes %s: %v", f.name, err)
		}
	}

	got, err := PruneBookmarksOlderThan(dir, cutoff)
	if err != nil {
		t.Fatalf("PruneBookmarksOlderThan: %v", err)
	}

	wantRemoved := 0
	for _, f := range files {
		if f.wantGone {
			wantRemoved++
		}
	}
	if got != wantRemoved {
		t.Fatalf("removed count = %d, want %d", got, wantRemoved)
	}
	for _, f := range files {
		_, err := os.Stat(filepath.Join(bookmarkDir, f.name))
		switch {
		case f.wantGone && err == nil:
			t.Errorf("%s (%s): still present", f.name, f.describe)
		case !f.wantGone && err != nil:
			t.Errorf("%s (%s): missing: %v", f.name, f.describe, err)
		}
	}
}

func TestPruneBookmarksOlderThanMissingDir(t *testing.T) {
	n, err := PruneBookmarksOlderThan(t.TempDir(), time.Now())
	if err != nil {
		t.Fatalf("missing dir should be (0, nil): %v", err)
	}
	if n != 0 {
		t.Fatalf("missing dir count = %d, want 0", n)
	}
}

func TestPruneBookmarksOlderThanEmptyConfigDir(t *testing.T) {
	if _, err := PruneBookmarksOlderThan("", time.Now()); err == nil {
		t.Fatal("empty configDir should return an error to match New's contract")
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode %s = %o, want %o", path, got, want)
	}
}

// A bookmark whose copy fails leaves the bookmark already at its name
// whole, and no partial file behind.
func TestBookmarkFailedCopyKeepsTheExistingBookmark(t *testing.T) {
	dir := t.TempDir()
	tr, err := New(dir)
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, DirName), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(tr.path, []byte(`{"seq":1}`+"\n"), 0o600); err != nil {
		t.Fatalf("seed current: %v", err)
	}
	at := time.Date(2026, 5, 19, 23, 0, 0, 0, time.UTC)
	first, err := tr.Bookmark(at)
	if err != nil {
		t.Fatalf("first Bookmark: %v", err)
	}
	// A rotation that cannot be read as a file fails the next copy.
	if err := os.Mkdir(tr.path+".1", 0o700); err != nil {
		t.Fatalf("mkdir rotation: %v", err)
	}
	if _, err := tr.Bookmark(at); err == nil {
		t.Fatal("Bookmark over an unreadable rotation succeeded")
	}
	data, err := os.ReadFile(first)
	if err != nil {
		t.Fatalf("read the earlier bookmark: %v", err)
	}
	if string(data) != `{"seq":1}`+"\n" {
		t.Fatalf("earlier bookmark = %q after a failed bookmark", data)
	}
	entries, err := os.ReadDir(filepath.Dir(first))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("bookmark dir = %v, want only the earlier bookmark", names)
	}
}
