package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// databaseShape is everything about a database New decides other than its
// identity and the migration rows' applied times.
type databaseShape struct {
	Schema     [][4]string
	Migrations [][2]string
	Pragmas    map[string]string
}

func readDatabaseShape(t *testing.T, s *Store) databaseShape {
	t.Helper()
	shape := databaseShape{Pragmas: map[string]string{}}
	rows, err := s.db.Query(`SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var entry [4]string
		if err := rows.Scan(&entry[0], &entry[1], &entry[2], &entry[3]); err != nil {
			t.Fatal(err)
		}
		shape.Schema = append(shape.Schema, entry)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	rows, err = s.db.Query(`SELECT version, name FROM migration_versions ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var entry [2]string
		if err := rows.Scan(&entry[0], &entry[1]); err != nil {
			t.Fatal(err)
		}
		shape.Migrations = append(shape.Migrations, entry)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, pragma := range []string{
		"user_version", "schema_version", "application_id", "auto_vacuum", "journal_mode",
		"page_size", "encoding", "freelist_count", "foreign_keys", "busy_timeout",
	} {
		var value string
		if err := s.db.QueryRow("PRAGMA " + pragma).Scan(&value); err != nil {
			t.Fatalf("PRAGMA %s: %v", pragma, err)
		}
		shape.Pragmas[pragma] = value
	}
	return shape
}

func closeTemplateStore(t *testing.T, s *Store) {
	t.Helper()
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
}

// A scratch database waits for no flush. Under other writers' fsyncs the
// synced build and copy took seconds, which a conversation transfer's
// preparation spent before every first validation in a process.
func TestNewScratchFromTemplateSyncsNothing(t *testing.T) {
	durable, err := New(filepath.Join(t.TempDir(), "durable.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, durable)
	scratch, err := NewScratchFromTemplate(context.Background(), filepath.Join(t.TempDir(), "scratch.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, scratch)
	for _, c := range []struct {
		name  string
		store *Store
		want  int
	}{{"durable", durable, 1}, {"scratch", scratch, 0}} {
		var synchronous int
		if err := c.store.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatal(err)
		}
		if synchronous != c.want {
			t.Fatalf("%s store: synchronous = %d, want %d", c.name, synchronous, c.want)
		}
	}
	// The checkpointer's PASSIVE checkpoints run on the read pool.
	if got := pragmaInt(t, scratch.read, "synchronous"); got != 0 {
		t.Fatalf("scratch read pool: synchronous = %d, want 0", got)
	}
	if got := pragmaInt(t, durable.read, "synchronous"); got == 0 {
		t.Fatal("durable read pool: synchronous = 0")
	}
}

// A scratch store runs no TRUNCATE checkpoint at open or Close; a durable
// one runs both. Serial: it reads the process logger.
func TestScratchStoreRunsNoTruncateCheckpoint(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	checkpoints := func() int {
		return strings.Count(logs.String(), "boot WAL checkpoint") + strings.Count(logs.String(), "close WAL checkpoint")
	}

	scratch, err := NewScratchFromTemplate(t.Context(), filepath.Join(t.TempDir(), "scratch.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scratch.CreateProject(Project{ID: "p1", Path: "/tmp/p1", Name: "P1", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := scratch.Close(); err != nil {
		t.Fatal(err)
	}
	if n := checkpoints(); n != 0 {
		t.Fatalf("a scratch store ran %d TRUNCATE checkpoints:\n%s", n, logs.String())
	}

	durable, err := New(newTestStorePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := durable.Close(); err != nil {
		t.Fatal(err)
	}
	if n := checkpoints(); n != 2 {
		t.Fatalf("a durable store ran %d TRUNCATE checkpoints, want boot and close:\n%s", n, logs.String())
	}
}

// A scratch Close does not checkpoint, so an image build checkpoints
// itself (closeTemplateImage) and fails when a reader blocks the
// checkpoint, rather than reading a file whose commits are still in the WAL.
func TestTemplateImageFailsWhenItsCheckpointIsBlocked(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "image.db")
	s, err := NewScratchFromTemplate(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	// Wait briefly for the lock the reader holds.
	if _, err := s.db.Exec("PRAGMA busy_timeout = 50"); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	snapshot, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := snapshot.QueryRow("SELECT count(*) FROM store_meta").Scan(&n); err != nil {
		t.Fatal(err)
	}
	// This write lands in the WAL after the reader's snapshot, which keeps
	// the checkpoint from passing it.
	if _, err := s.CreateProject(Project{ID: "p1", Path: "/tmp/p1", Name: "P1", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	image, err := closeTemplateImage(s, path, nil)
	if rollbackErr := snapshot.Rollback(); rollbackErr != nil {
		t.Error(rollbackErr)
	}
	if err == nil || !strings.Contains(err.Error(), "template checkpoint blocked") {
		t.Fatalf("image with a blocked checkpoint: %d bytes, %v", len(image), err)
	}
}

// WriteMigratedTemplate leaves a closed file, with no WAL, that New opens
// durably as the same database a scratch copy is, and refuses a path that
// exists.
func TestWriteMigratedTemplateWritesAClosedDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "written.db")
	if err := WriteMigratedTemplate(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, dir); !reflect.DeepEqual(names, []string{"written.db"}) {
		t.Fatalf("directory holds %v", names)
	}
	if err := WriteMigratedTemplate(t.Context(), path); err == nil {
		t.Fatal("wrote over an existing file")
	}
	written, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, written)
	// A scratch copy has a fresh migration's shape
	// (TestNewScratchFromTemplateMatchesAFreshMigration).
	scratch, err := NewScratchFromTemplate(t.Context(), filepath.Join(t.TempDir(), "scratch.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, scratch)
	if got, want := readDatabaseShape(t, written), readDatabaseShape(t, scratch); !reflect.DeepEqual(got, want) {
		t.Fatalf("written database differs from a scratch copy:\n got %+v\nwant %+v", got, want)
	}
	if got := pragmaInt(t, written.db, "synchronous"); got != 1 {
		t.Fatalf("New on the written file: synchronous = %d, want 1", got)
	}
	if id, err := written.Identity(); err != nil || id.BackendID == "" {
		t.Fatalf("written database identity: %+v %v", id, err)
	}
}

// The build replays every migration, so it is the scratch work that waited
// longest behind other writers' flushes.
func TestMigratedImageBuildSyncsNothing(t *testing.T) {
	synchronous := -1
	templateBuildOpened = func(s *Store) {
		if err := s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { templateBuildOpened = nil })
	if _, err := buildMigratedImage(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if synchronous != 0 {
		t.Fatalf("template build store: synchronous = %d, want 0", synchronous)
	}
}

func TestNewScratchFromTemplateMatchesAFreshMigration(t *testing.T) {
	fresh, err := New(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, fresh)
	dir := t.TempDir()
	first, err := NewScratchFromTemplate(context.Background(), filepath.Join(dir, "first.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, first)
	second, err := NewScratchFromTemplate(context.Background(), filepath.Join(dir, "second.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, second)

	want := readDatabaseShape(t, fresh)
	if len(want.Schema) == 0 || len(want.Migrations) == 0 {
		t.Fatalf("fresh database read as empty: %+v", want)
	}
	if got := readDatabaseShape(t, first); !reflect.DeepEqual(got, want) {
		t.Fatalf("template copy differs from a fresh migration:\n got %+v\nwant %+v", got, want)
	}
	if pending, err := first.DeferredMigrationsPending(); err != nil || pending {
		t.Fatalf("template copy has deferred phases pending: %v %v", pending, err)
	}

	identities := map[string]bool{}
	for _, s := range []*Store{fresh, first, second} {
		id, err := s.Identity()
		if err != nil {
			t.Fatal(err)
		}
		if id.BackendID == "" || id.ReplicaGeneration == "" || identities[id.BackendID] || identities[id.ReplicaGeneration] {
			t.Fatalf("each database needs its own identity; got %+v among %v", id, identities)
		}
		identities[id.BackendID], identities[id.ReplicaGeneration] = true, true
	}

	// Copies share no state: a write to one is not in the other.
	if _, err := first.CreateProject(Project{ID: "p1", Path: "/tmp/p1", Name: "P1", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if projects, err := second.ListProjects(); err != nil || len(projects) != 0 {
		t.Fatalf("second copy sees %+v (%v)", projects, err)
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"first.db", "first.db-wal"} {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s has mode %o, want 600", name, perm)
			}
		}
	}
	// The build's directory is gone.
	if entries := dirNames(t, dir); !reflect.DeepEqual(entries, []string{"first.db", "first.db-shm", "first.db-wal", "second.db", "second.db-shm", "second.db-wal"}) {
		t.Fatalf("directory holds %v", entries)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// sharedImage builds through the process template, so a test instance
// does not replay the migration chain again.
func sharedImage(ctx context.Context, dir string) ([]byte, error) {
	return processTemplate.load(ctx, dir)
}

func TestNewScratchFromTemplateBuildsOnceUnderConcurrentFirstUse(t *testing.T) {
	var builds atomic.Int32
	release := make(chan struct{})
	tmpl := newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		builds.Add(1)
		<-release
		return sharedImage(ctx, dir)
	})
	dir := t.TempDir()
	const callers = 8
	var entered, done sync.WaitGroup
	stores := make([]*Store, callers)
	errs := make([]error, callers)
	for i := range callers {
		entered.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			entered.Done()
			stores[i], errs[i] = tmpl.open(context.Background(), filepath.Join(dir, string(rune('a'+i))+".db"))
		}()
	}
	entered.Wait()
	close(release)
	done.Wait()
	for i, s := range stores {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		closeTemplateStore(t, s)
		if _, err := s.CreateProject(Project{ID: "p", Path: "/tmp/p", Name: "P", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatalf("caller %d store is not usable: %v", i, err)
		}
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("built %d times, want 1", got)
	}
}

func TestNewScratchFromTemplateRetriesAFailedBuild(t *testing.T) {
	var builds atomic.Int32
	buildErr := errors.New("disk full")
	tmpl := newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		if builds.Add(1) == 1 {
			if err := os.WriteFile(filepath.Join(dir, "partial.db"), []byte("partial"), 0o600); err != nil {
				return nil, err
			}
			return nil, buildErr
		}
		return sharedImage(ctx, dir)
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "history.db")
	if _, err := tmpl.open(context.Background(), path); !errors.Is(err, buildErr) {
		t.Fatalf("first open: %v, want the build error", err)
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("failed build left %v", names)
	}
	s, err := tmpl.open(context.Background(), path)
	if err != nil {
		t.Fatalf("second open did not rebuild: %v", err)
	}
	closeTemplateStore(t, s)
	other, err := tmpl.open(context.Background(), filepath.Join(dir, "other.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, other)
	if got := builds.Load(); got != 2 {
		t.Fatalf("built %d times, want 2 (one failure, then one kept image)", got)
	}
}

func TestNewScratchFromTemplateCancelledBuildIsNotKept(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	tmpl := newMigratedTemplate(func(_ context.Context, dir string) ([]byte, error) {
		return buildMigratedImage(ctx, dir)
	})
	if _, err := tmpl.open(context.Background(), filepath.Join(dir, "history.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("open with a cancelled build: %v", err)
	}
	if tmpl.image != nil {
		t.Fatal("a cancelled build was kept")
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("cancelled build left %v", names)
	}
}

func TestNewScratchFromTemplateWaiterHonorsItsContext(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	tmpl := newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		close(started)
		<-release
		return sharedImage(ctx, dir)
	})
	dir := t.TempDir()
	built := make(chan error, 1)
	go func() {
		s, err := tmpl.open(context.Background(), filepath.Join(dir, "builder.db"))
		if err == nil {
			err = s.Close()
		}
		built <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waited := make(chan error, 1)
	go func() {
		s, err := tmpl.open(ctx, filepath.Join(dir, "waiter.db"))
		if err == nil {
			err = errors.Join(errors.New("opened"), s.Close())
		}
		waited <- err
	}()
	select {
	case err := <-waited:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter: %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter kept waiting for the build after its context ended")
	}
	close(release)
	if err := <-built; err != nil {
		t.Fatalf("builder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "waiter.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled waiter created its database: %v", err)
	}
}

func TestNewScratchFromTemplateRefusesExistingFiles(t *testing.T) {
	for _, existing := range []string{"", "-wal", "-journal"} {
		t.Run("history.db"+existing, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "history.db")
			if err := os.WriteFile(path+existing, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			if s, err := NewScratchFromTemplate(context.Background(), path); err == nil {
				s.Close()
				t.Fatal("opened over an existing file")
			}
			if data, err := os.ReadFile(path + existing); err != nil || string(data) != "keep" {
				t.Fatalf("existing file changed: %q %v", data, err)
			}
			if existing != "" {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("created the database beside a stale %s: %v", existing, err)
				}
			}
		})
	}
}

func TestNewScratchFromTemplateRemovesADatabaseThatFailsToOpen(t *testing.T) {
	tmpl := newMigratedTemplate(func(context.Context, string) ([]byte, error) {
		return []byte("not a database, but long enough to be read as a header......................................................................"), nil
	})
	dir := t.TempDir()
	if s, err := tmpl.open(context.Background(), filepath.Join(dir, "history.db")); err == nil {
		s.Close()
		t.Fatal("opened a corrupt image")
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("failed open left %v", names)
	}
}

// Priming builds the image once and opens no clone; a later prime or open
// reuses it without building again.
func TestPrimeBuildsTheImageOnceAndLeavesNothing(t *testing.T) {
	var builds atomic.Int32
	tmpl := newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		builds.Add(1)
		return sharedImage(ctx, dir)
	})
	dir := t.TempDir()
	if err := tmpl.prime(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 || tmpl.image == nil {
		t.Fatalf("after priming: %d builds, image kept %v; want 1 build and a kept image", builds.Load(), tmpl.image != nil)
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("priming left %v", names)
	}
	// An unusable parent cannot fail a call that builds nothing.
	if err := tmpl.prime(context.Background(), filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("a primed template needed its parent directory: %v", err)
	}
	s, err := tmpl.open(context.Background(), filepath.Join(dir, "clone.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, s)
	if got := builds.Load(); got != 1 {
		t.Fatalf("built %d times, want 1", got)
	}
}

// A failed build is returned by priming and the next call builds again.
func TestPrimeReturnsAFailedBuildAndRetries(t *testing.T) {
	var builds atomic.Int32
	buildErr := errors.New("disk full")
	tmpl := newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		if builds.Add(1) == 1 {
			return nil, buildErr
		}
		return sharedImage(ctx, dir)
	})
	if err := tmpl.prime(context.Background(), t.TempDir()); !errors.Is(err, buildErr) {
		t.Fatalf("first prime = %v, want the build error", err)
	}
	if err := tmpl.prime(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("second prime: %v", err)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("built %d times, want 2", got)
	}
}

// A build in progress ends with the caller's context, which is how a stopped
// backend releases a prime that is waiting on a migration. The held build also
// ends at cleanup, so a prime that ignores its context fails within its bound
// instead of holding the package.
func TestPrimeCancelledBuildIsReleasedAndRetried(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var builds atomic.Int32
	tmpl := newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		if builds.Add(1) == 1 {
			close(started)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return nil, errors.New("held build released by test cleanup")
			}
		}
		return sharedImage(ctx, dir)
	})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- tmpl.prime(ctx, t.TempDir()) }()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("prime returned %v without running the build", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the build never started")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled prime = %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancelling the context did not release the prime")
	}
	if err := tmpl.prime(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("prime after a cancelled build: %v", err)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("built %d times, want 2", got)
	}
}

// PrimeMigratedTemplate builds the process image through the exported entry
// point. The test is serial, so every parallel test is paused while it swaps
// the process template for a fresh one with a counting builder; it restores
// the original in cleanup. The build reuses the original template's image, so
// no second migration runs.
func TestPrimeMigratedTemplateBuildsTheProcessImage(t *testing.T) {
	original := processTemplate
	var builds atomic.Int32
	processTemplate = newMigratedTemplate(func(ctx context.Context, dir string) ([]byte, error) {
		builds.Add(1)
		return original.load(ctx, dir)
	})
	t.Cleanup(func() { processTemplate = original })
	dir := t.TempDir()
	if err := PrimeMigratedTemplate(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 || processTemplate.image == nil {
		t.Fatalf("after PrimeMigratedTemplate: %d builds, image kept %v; want 1 build and a kept image", builds.Load(), processTemplate.image != nil)
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("priming left %v", names)
	}
	if err := PrimeMigratedTemplate(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("a primed template built again: %d builds", got)
	}
}
