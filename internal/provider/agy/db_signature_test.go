package agy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ageConversationDB backdates dbPath and its WAL past dbSignatureSettle, as
// for a DB agy last wrote a while ago, so lookups may reuse cached answers.
func ageConversationDB(t *testing.T, dbPath string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		if err := os.Chtimes(p, old, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func pinMtimes(t *testing.T, at time.Time, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Chtimes(p, at, at); err != nil {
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

// resolveAfterSameTickCommit caches a prompt-step miss, commits the prompt's
// step through commit inside the mtime tick the files were last written in,
// keeping every file's size, and requires the next lookup to resolve it.
func resolveAfterSameTickCommit(t *testing.T, f *Flavor, tick time.Time, sid, content string, idx int, commit func(testStepRow), files ...string) {
	t.Helper()
	pinMtimes(t, tick, files...)
	if got := f.ResolvePromptStepAnchor(context.Background(), sid, content, 1); got != "" {
		t.Fatalf("ResolvePromptStepAnchor(%q) before its step = %q, want empty", content, got)
	}
	sizes := make([]int64, len(files))
	for i, p := range files {
		sizes[i] = fileSize(t, p)
	}
	hash := fmt.Sprintf("hash%d", idx)
	commit(testStepRow{idx: idx, stepType: cortexStepTypeUserInput, payload: encodeTestUserInputStep(content, hash, int64(idx)*1000, false, false)})
	pinMtimes(t, tick, files...)
	for i, p := range files {
		if got := fileSize(t, p); got != sizes[i] {
			t.Fatalf("%s grew from %d to %d bytes; the commit must keep its size", p, sizes[i], got)
		}
	}
	want := fmt.Sprintf("agy-step:%d:%s", idx, hash)
	if got := f.ResolvePromptStepAnchor(context.Background(), sid, content, 1); got != want {
		t.Fatalf("ResolvePromptStepAnchor(%q) after a same-size commit in the same mtime tick = %q, want %q", content, got, want)
	}
}

func TestConversationDBSignatureSeesSameSizeSameTickCommits(t *testing.T) {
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
		f := NewFlavor(appDataDir)
		tick := time.Now()
		commit := func(r testStepRow) { appendTestStepRows(t, dbPath, []testStepRow{r}) }
		resolveAfterSameTickCommit(t, f, tick, sid, "steered one", 2, commit, dbPath)
		resolveAfterSameTickCommit(t, f, tick, sid, "steered two", 3, commit, dbPath)
	})

	t.Run("wal", func(t *testing.T) {
		t.Parallel()
		appDataDir := t.TempDir()
		sid := "sess-sig-wal"
		dbPath := seedRichConversationDB(t, appDataDir, sid, seed)
		// One open writer keeps -wal in place, as agy's server does.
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
		f := NewFlavor(appDataDir)
		tick := time.Now()
		files := []string{dbPath, dbPath + "-wal"}
		// The first commit resets the WAL; the second appends to it.
		resolveAfterSameTickCommit(t, f, tick, sid, "steered one", 2, commit, files...)
		resolveAfterSameTickCommit(t, f, tick, sid, "steered two", 3, commit, files...)
	})
}

// A file the signature cannot stat, other than a missing one, makes the
// signature one no cached lookup answers for.
func TestConversationDBSignatureStatErrorReusesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop.db")
	if err := os.Symlink(filepath.Base(loop), loop); err != nil {
		t.Fatal(err)
	}
	if sig, ok := statConversationDB(loop); !ok || sig.settled {
		t.Fatalf("statConversationDB(unstattable DB) = (%+v, %v), want an unsettled signature", sig, ok)
	}

	appDataDir := t.TempDir()
	dbPath := seedRichConversationDB(t, appDataDir, "sess-sig-stat-error", nil)
	ageConversationDB(t, dbPath)
	if sig, ok := statConversationDB(dbPath); !ok || !sig.settled {
		t.Fatalf("statConversationDB(aged DB) = (%+v, %v), want a settled signature", sig, ok)
	}
	if err := os.Symlink(filepath.Base(dbPath)+"-wal", dbPath+"-wal"); err != nil {
		t.Fatal(err)
	}
	if sig, ok := statConversationDB(dbPath); !ok || sig.settled {
		t.Fatalf("statConversationDB(aged DB, unstattable WAL) = (%+v, %v), want an unsettled signature", sig, ok)
	}
}

// checkpointRestartArg makes the test binary run one RESTART checkpoint of
// the DB named by the next argument and print its busy column (TestMain).
const checkpointRestartArg = "agy-test-checkpoint-restart"

func runCheckpointRestart(dbPath string) int {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = db.Close() }()
	var busy, logFrames, checkpointed int
	if err := db.QueryRow(`PRAGMA wal_checkpoint(RESTART)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(busy)
	return 0
}

// Looking at a conversation DB keeps the WAL read lock another connection in
// this process holds on it: another process cannot restart the WAL under
// that connection's snapshot.
func TestConversationDBLookupsKeepThisProcessesWALReadLock(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	sid := "sess-sig-read-lock"
	dbPath := seedRichConversationDB(t, appDataDir, sid, []testStepRow{
		{idx: 0, stepType: cortexStepTypeUserInput, payload: encodeTestUserInputStep("first", "hash0", 1000, false, false)},
	})
	writer, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	// Frames in the WAL make the reader's snapshot one a restart must wait for.
	if _, err := writer.Exec(`INSERT INTO steps (idx, step_type, step_payload) VALUES (1, ?, X'')`, cortexStepTypePlannerResponse); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	reader, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	conn, err := reader.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM steps`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	restartBlocked := func() bool {
		t.Helper()
		out, err := exec.Command(os.Args[0], checkpointRestartArg, dbPath).Output()
		if err != nil {
			t.Fatalf("checkpoint process: %v", err)
		}
		switch busy := strings.TrimSpace(string(out)); busy {
		case "1":
			return true
		case "0":
			return false
		default:
			t.Fatalf("checkpoint process printed %q", busy)
			return false
		}
	}
	if !restartBlocked() {
		t.Fatal("another process restarted the WAL under an open read transaction")
	}

	f := NewFlavor(appDataDir)
	if !f.CanVerifyPromptStep(sid, 1) {
		t.Fatal("CanVerifyPromptStep = false for an existing DB")
	}
	if got := f.ResolvePromptStepAnchor(ctx, sid, "not there", 1); got != "" {
		t.Fatalf("ResolvePromptStepAnchor = %q, want empty", got)
	}
	f.DetectCompaction(ctx, sid, 0)
	f.LookupBackgroundCommands(ctx, sid, []string{"call_x"}, true, -1)
	if !restartBlocked() {
		t.Fatal("after the lookups another process restarted the WAL under this process's open read transaction")
	}

	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if restartBlocked() {
		t.Fatal("the restart stayed blocked after the read transaction ended")
	}
}
