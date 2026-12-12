package agy

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"
)

// pinnedMtime stands in for one coarse mtime tick: every commit in these
// tests is followed by restoring it, so only content can tell commits apart.
var pinnedMtime = time.Unix(1_700_000_000, 0)

func pinMtimes(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Chtimes(p, pinnedMtime, pinnedMtime); err != nil {
			t.Fatal(err)
		}
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func newOpenCountingFlavor(appDataDir string) (*Flavor, *int) {
	f := NewFlavor(appDataDir)
	opens := new(int)
	f.promptStepOpenHook = func() { *opens++ }
	return f, opens
}

// resolveAfterSameSizeCommit caches a prompt-step miss, commits the prompt's
// step through commit without changing the size or mtime of any file in
// files, and requires the next lookup to reopen SQLite and resolve it.
func resolveAfterSameSizeCommit(t *testing.T, f *Flavor, opens *int, sid, content string, idx int, commit func(testStepRow), files ...string) {
	t.Helper()
	pinMtimes(t, files...)
	if got := f.ResolvePromptStepAnchor(context.Background(), sid, content, 1); got != "" {
		t.Fatalf("ResolvePromptStepAnchor(%q) before its step = %q, want empty", content, got)
	}
	opensBefore := *opens
	if got := f.ResolvePromptStepAnchor(context.Background(), sid, content, 1); got != "" || *opens != opensBefore {
		t.Fatalf("unchanged DB: anchor %q after %d new opens, want a cached miss", got, *opens-opensBefore)
	}
	sizes := make([]int64, len(files))
	for i, p := range files {
		sizes[i] = fileSize(t, p)
	}
	hash := fmt.Sprintf("hash%d", idx)
	commit(testStepRow{idx: idx, stepType: cortexStepTypeUserInput, payload: encodeTestUserInputStep(content, hash, int64(idx)*1000, false, false)})
	pinMtimes(t, files...)
	for i, p := range files {
		if got := fileSize(t, p); got != sizes[i] {
			t.Fatalf("%s grew from %d to %d bytes; the commit must keep its size", p, sizes[i], got)
		}
	}
	want := fmt.Sprintf("agy-step:%d:%s", idx, hash)
	if got := f.ResolvePromptStepAnchor(context.Background(), sid, content, 1); got != want {
		t.Fatalf("ResolvePromptStepAnchor(%q) after a same-size, same-mtime commit = %q, want %q", content, got, want)
	}
}

func TestConversationDBSignatureSeesSameSizeSameMtimeCommits(t *testing.T) {
	t.Parallel()
	seed := []testStepRow{
		{idx: 0, stepType: cortexStepTypeUserInput, payload: encodeTestUserInputStep("first", "hash0", 1000, false, false)},
		{idx: 1, stepType: cortexStepTypePlannerResponse, payload: []byte("reply0")},
	}

	t.Run("rollback journal", func(t *testing.T) {
		t.Parallel()
		appDataDir := t.TempDir()
		sid := "sess-sig-rollback"
		dbPath := seedRichConversationDB(t, appDataDir, sid, seed)
		f, opens := newOpenCountingFlavor(appDataDir)
		commit := func(r testStepRow) { appendTestStepRows(t, dbPath, []testStepRow{r}) }
		resolveAfterSameSizeCommit(t, f, opens, sid, "steered one", 2, commit, dbPath)
		resolveAfterSameSizeCommit(t, f, opens, sid, "steered two", 3, commit, dbPath)
	})

	t.Run("wal", func(t *testing.T) {
		t.Parallel()
		appDataDir := t.TempDir()
		sid := "sess-sig-wal"
		dbPath := seedRichConversationDB(t, appDataDir, sid, seed)
		// One open writer keeps -wal and -shm in place, as agy's server does.
		writer, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Close() }()
		writer.SetMaxOpenConns(1)
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := writer.Exec(q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		exec(`PRAGMA journal_mode=WAL`)
		for i := range 16 {
			exec(`INSERT INTO gen_metadata (idx, data) VALUES (?, ?)`, i, []byte("filler"))
		}
		// After a restart checkpoint the next commit rewrites the WAL from
		// its start, so the WAL keeps its size while its content changes.
		exec(`PRAGMA wal_checkpoint(RESTART)`)
		commit := func(r testStepRow) {
			exec(`INSERT INTO steps (idx, step_type, step_payload, metadata) VALUES (?, ?, ?, ?)`, r.idx, r.stepType, r.payload, r.meta)
		}
		f, opens := newOpenCountingFlavor(appDataDir)
		files := []string{dbPath, dbPath + "-wal"}
		// The first commit resets the WAL; the second appends to it.
		resolveAfterSameSizeCommit(t, f, opens, sid, "steered one", 2, commit, files...)
		resolveAfterSameSizeCommit(t, f, opens, sid, "steered two", 3, commit, files...)
	})
}
