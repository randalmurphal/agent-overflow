package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

// The conversion swap replaces the database file under both pools while
// the app is running. These tests pin what makes that safe: it happens
// only when nothing committed during the snapshot, it leaves no
// connection on the old file, it blocks callers for a bounded moment
// rather than failing them, and a crash at any step leaves a database
// the next open can use.

// mustSeedLegacyDatabase creates a database file that already has a
// table, so the auto_vacuum=INCREMENTAL that runMigrations sets is the
// silent no-op SQLite makes it on a non-empty file. That is exactly the
// shape of a database created before incremental auto-vacuum was
// adopted.
func mustSeedLegacyDatabase(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", poolDSN(path, writerConnPragmas))
	if err != nil {
		t.Fatalf("seed legacy database: %v", err)
	}
	defer closeT(t, db, "db")
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		t.Fatalf("seed legacy database journal mode: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE legacy_seed (x INTEGER)`); err != nil {
		t.Fatalf("seed legacy database table: %v", err)
	}
}

// newLegacyStore opens a migrated store whose file is auto_vacuum=none.
func newLegacyStore(t *testing.T) *Store {
	t.Helper()
	path := fixtureCopy(t, "legacy.sqlite", func(t *testing.T, path string) {
		mustSeedLegacyDatabase(t, path)
		s, err := New(path)
		if err != nil {
			t.Fatalf("migrate the legacy database: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close the legacy database: %v", err)
		}
	})
	s, err := New(path)
	if err != nil {
		t.Fatalf("new legacy store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close legacy store: %v", err)
		}
	})
	if mode, err := s.AutoVacuumMode(); err != nil || mode != AutoVacuumNone {
		t.Fatalf("seeded store auto_vacuum = %v (%v), want none", mode, err)
	}
	if _, err := s.CreateProject(Project{
		ID: defaultTestProjectID, Path: "/tmp/test", Name: "Default Test Project",
		CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return s
}

func TestConvertToIncrementalVacuumSwapsFileWithoutFailingCallers(t *testing.T) {
	s := newLegacyStore(t)
	if err := s.SetUIState("client:test", map[string]string{"k": "before"}); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	fileBefore, err := os.Stat(s.path)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}

	// The swap blocks callers only for work that does not grow with the
	// database: the snapshot is built and verified before the window,
	// and the outgoing file is unlinked after it. Callers started inside
	// the window are the ones the swap has to keep correct: they block on
	// a connection the swap is about to retire and must come back on the
	// new file once the gate opens, while the outgoing file still exists.
	tmp := s.path + incrementalTmpSuffix
	var (
		wg           sync.WaitGroup
		writeErr     error
		readErr      error
		readValue    string
		writeLatency time.Duration
		readLatency  time.Duration
		snapshot     os.FileInfo
		windowSeen   bool
		afterSeen    bool
	)
	// The swap runs on its own goroutine and holds its window open until
	// the test has queued both callers behind it.
	entered, proceed := make(chan struct{}), make(chan struct{})
	s.convertHooks.insideWindow = func() {
		windowSeen = true
		var err error
		if snapshot, err = os.Stat(tmp); err != nil {
			t.Errorf("snapshot at the start of the window: %v, want it built before the window", err)
		}
		for _, suffix := range walSidecarSuffixes {
			if _, err := os.Stat(tmp + suffix); err == nil {
				t.Errorf("snapshot still has %s at the start of the window, want it prepared before the window", suffix)
			}
		}
		close(entered)
		<-proceed
	}
	s.convertHooks.afterWindow = func() {
		afterSeen = true
		callersDone := make(chan struct{})
		go func() {
			wg.Wait()
			close(callersDone)
		}()
		select {
		case <-callersDone:
		case <-time.After(10 * time.Second):
			t.Error("callers blocked by the swap did not return before the outgoing file was unlinked")
			return
		}
		if _, err := os.Stat(s.path + asideSuffix); err != nil {
			t.Errorf("outgoing database when the window closed: %v, want it unlinked after the window", err)
		}
		installed, err := os.Stat(s.path)
		if err != nil {
			t.Errorf("stat the installed database: %v", err)
		} else if snapshot != nil && !os.SameFile(snapshot, installed) {
			t.Error("the installed database is not the snapshot the window started with")
		}
	}
	defer func() {
		s.convertHooks.insideWindow = nil
		s.convertHooks.afterWindow = nil
	}()

	var (
		result     ConvertResult
		convertErr error
	)
	converted := make(chan struct{})
	go func() {
		defer close(converted)
		result, convertErr = s.ConvertToIncrementalVacuum(context.Background())
	}()
	// A failure below still waits for the swap, which uses the hooks.
	defer func() { <-converted }()
	func() {
		// A failure below still lets the swap leave its window.
		defer close(proceed)
		select {
		case <-entered:
		case <-converted:
			t.Fatalf("convert returned without entering its window: %+v, %v", result, convertErr)
		}
		// Both callers queue on the writer pool: the swap holds its only
		// connection, and reads are quiesced onto it.
		waits := s.db.Stats().WaitCount
		wg.Add(2)
		go func() {
			defer wg.Done()
			start := time.Now()
			writeErr = s.SetUIState("client:test", map[string]string{"k": "during"})
			writeLatency = time.Since(start)
		}()
		go func() {
			defer wg.Done()
			start := time.Now()
			state, err := s.GetUIState("client:test")
			readLatency = time.Since(start)
			readErr = err
			readValue = state["k"]
		}()
		waitfor.Until(t, "both callers waiting on the writer pool", func() bool { return s.db.Stats().WaitCount >= waits+2 })
	}()
	<-converted
	if convertErr != nil {
		t.Fatalf("convert: %v", convertErr)
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}

	if result.Outcome != ConvertConverted {
		t.Fatalf("outcome = %v, want converted", result.Outcome)
	}
	if !windowSeen || !afterSeen {
		t.Fatalf("hooks ran: inside the window %v, after it %v; want both", windowSeen, afterSeen)
	}
	t.Logf("swap blocked callers for %s, %d -> %d bytes", result.BlockedWindow, result.SizeBefore, result.SizeAfter)
	if writeErr != nil {
		t.Fatalf("write started during the swap failed: %v", writeErr)
	}
	if readErr != nil {
		t.Fatalf("read started during the swap failed: %v", readErr)
	}
	if readValue != "before" && readValue != "during" {
		t.Fatalf("read during the swap returned %q, want the row", readValue)
	}
	// Under busy_timeout a caller that met a held lock would wait up to
	// 5s; returning well inside that means the gate released it.
	for _, latency := range []time.Duration{writeLatency, readLatency} {
		if latency > 2*time.Second {
			t.Fatalf("caller blocked %s during the swap", latency)
		}
	}

	if mode, err := s.AutoVacuumMode(); err != nil || mode != AutoVacuumIncremental {
		t.Fatalf("auto_vacuum after convert = %v (%v), want incremental", mode, err)
	}
	// VACUUM INTO writes a fresh file in the default rollback journal
	// mode; the swapped-in file must already be WAL or the read pool
	// silently stops being usable at the next open.
	var journalMode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("journal_mode after convert: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode after convert = %s, want wal", journalMode)
	}
	fileAfter, err := os.Stat(s.path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if os.SameFile(fileBefore, fileAfter) {
		t.Fatal("the database file was not replaced")
	}
	if _, err := os.Stat(s.path + asideSuffix); err == nil {
		t.Fatal("the outgoing database was not unlinked")
	}
	if _, err := os.Stat(s.path + incrementalTmpSuffix); err == nil {
		t.Fatal("the snapshot file was left behind")
	}

	// Nothing may still be writing to the old file: close and reopen,
	// and the write that landed during the swap must be there.
	if err := s.SetUIState("client:test", map[string]string{"k": "after"}); err != nil {
		t.Fatalf("write after swap: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close after swap: %v", err)
	}
	reopened, err := New(s.path)
	if err != nil {
		t.Fatalf("reopen after swap: %v", err)
	}
	defer closeT(t, reopened, "reopened")
	state, err := reopened.GetUIState("client:test")
	if err != nil {
		t.Fatalf("read after reopen: %v", err)
	}
	if state["k"] != "after" {
		t.Fatalf("row after reopen = %q, want after: a connection to the replaced file survived", state["k"])
	}
	if mode, err := reopened.AutoVacuumMode(); err != nil || mode != AutoVacuumIncremental {
		t.Fatalf("reopened auto_vacuum = %v (%v), want incremental", mode, err)
	}
	if reopened.read == nil {
		t.Fatal("the reopened store has no read pool: the swapped-in file is not in WAL mode")
	}
}

func TestConvertToIncrementalVacuumRefusesWhenAWriteLandsDuringTheSnapshot(t *testing.T) {
	s := newLegacyStore(t)

	s.convertHooks.afterSnapshot = func() {
		// VACUUM INTO copies the database as of the start of its read
		// transaction, so this row is missing from the snapshot.
		if err := s.SetUIState("client:test", map[string]string{"k": "raced"}); err != nil {
			t.Errorf("racing write: %v", err)
		}
	}
	defer func() { s.convertHooks.afterSnapshot = nil }()

	result, err := s.ConvertToIncrementalVacuum(context.Background())
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if result.Outcome != ConvertNotQuiet {
		t.Fatalf("outcome = %v, want not quiet", result.Outcome)
	}
	if _, err := os.Stat(s.path + incrementalTmpSuffix); err == nil {
		t.Fatal("the refused snapshot was not removed")
	}
	if mode, err := s.AutoVacuumMode(); err != nil || mode != AutoVacuumNone {
		t.Fatalf("auto_vacuum = %v (%v), want the database untouched", mode, err)
	}
	state, err := s.GetUIState("client:test")
	if err != nil || state["k"] != "raced" {
		t.Fatalf("the racing write must survive: %q (%v)", state["k"], err)
	}
}

func TestConvertToIncrementalVacuumRefusesWhileAnotherConnectionHoldsTheFile(t *testing.T) {
	s := newLegacyStore(t)
	watcher, err := s.NewCommitWatcher(context.Background())
	if err != nil {
		t.Fatalf("commit watcher: %v", err)
	}
	defer closeT(t, watcher, "watcher")
	if _, err := watcher.DataVersion(context.Background()); err != nil {
		t.Fatalf("data_version: %v", err)
	}

	result, err := s.ConvertToIncrementalVacuum(context.Background())
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if result.Outcome != ConvertNotQuiet {
		t.Fatalf("outcome = %v, want not quiet while a connection holds the file", result.Outcome)
	}
	if _, err := os.Stat(s.path + incrementalTmpSuffix); err == nil {
		t.Fatal("the refused snapshot was not removed")
	}
	if err := s.SetUIState("client:test", map[string]string{"k": "v"}); err != nil {
		t.Fatalf("store must still work after a refused swap: %v", err)
	}
}

func TestConvertToIncrementalVacuumIsANoOpOnAnIncrementalDatabase(t *testing.T) {
	s := newTestStore(t)
	result, err := s.ConvertToIncrementalVacuum(context.Background())
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if result.Outcome != ConvertAlreadyIncremental {
		t.Fatalf("outcome = %v, want already incremental", result.Outcome)
	}
}

func TestConvertToIncrementalVacuumIsUnsupportedInMemory(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer closeT(t, s, "store")
	result, err := s.ConvertToIncrementalVacuum(context.Background())
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if result.Outcome != ConvertUnsupported {
		t.Fatalf("outcome = %v, want unsupported", result.Outcome)
	}
}

// TestWaitSidecarsGone pins the rule the swap renames on: a -wal or -shm
// beside the database means a connection still holds it, in this process
// or another, and the file must not be replaced.
func TestWaitSidecarsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.sqlite")
	if err := os.WriteFile(path, []byte("db"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !waitSidecarsGone(path) {
		t.Fatal("a database with no sidecars must report clear")
	}
	for _, suffix := range walSidecarSuffixes {
		if err := os.WriteFile(path+suffix, []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", suffix, err)
		}
		if waitSidecarsGone(path) {
			t.Fatalf("a database with a %s must not be swapped", suffix)
		}
		if err := os.Remove(path + suffix); err != nil {
			t.Fatalf("remove %s: %v", suffix, err)
		}
	}
}

func TestNewRemovesLeftoverConversionSnapshot(t *testing.T) {
	path := newTestStorePath(t)
	leftover := path + incrementalTmpSuffix
	if err := os.WriteFile(leftover, []byte("stale"), 0o600); err != nil {
		t.Fatalf("seed leftover: %v", err)
	}
	s, err := New(path)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer closeT(t, s, "store")
	if _, err := os.Stat(leftover); err == nil {
		t.Fatal("a leftover snapshot must be removed at open: it is older than the live database")
	}
}

func TestNewRestoresDatabaseInterruptedBetweenRenames(t *testing.T) {
	path := newTestStorePath(t)
	// The shape a crash between the two renames leaves: the live
	// database moved aside, nothing at the live path.
	if err := os.Rename(path, path+asideSuffix); err != nil {
		t.Fatalf("simulate interrupted swap: %v", err)
	}
	if err := os.WriteFile(path+incrementalTmpSuffix, []byte("partial"), 0o600); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	s, err := New(path)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer closeT(t, s, "store")
	if _, err := os.Stat(path + asideSuffix); err == nil {
		t.Fatal("the outgoing database must be moved back, not left aside")
	}
	if _, err := os.Stat(path + incrementalTmpSuffix); err == nil {
		t.Fatal("the partial snapshot must be removed")
	}
	if _, err := s.GetUIState("client:test"); err != nil {
		t.Fatalf("restored database is not usable: %v", err)
	}
}
