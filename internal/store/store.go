// Package store manages SQLite persistence for threads, items, and heavy payloads.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/keyedlock"
	"agent-overflow/internal/provider/contextpolicy"

	_ "modernc.org/sqlite" // SQLite driver
)

// Store wraps SQLite and provides all persistence operations.
//
// Two pools back it. db is the single-connection writer: every write,
// migration, snapshot restore, truncating checkpoint and space reclamation
// runs there, which is what lets RestoreFrom's temporary foreign_keys toggle
// behave as if it were global. The connection-scoped PRAGMAs both pools
// depend on (foreign_keys, busy_timeout, synchronous, query_only) ride
// the DSN so they survive connection recycling — see dsn.go.
//
// read is a small read-only pool so UI reads run
// against WAL snapshots instead of queuing behind streaming flush
// transactions; its connections carry query_only(1), so a mis-routed
// write fails loudly instead of contending. read is nil when the read
// pool is unavailable (:memory: databases, where a second open would be
// a different database, and non-WAL fallback mounts, where concurrent
// readers could hit SQLITE_BUSY that the single pool never produces) —
// reader() then falls back to the writer, restoring today's serialized
// behavior exactly.
type Store struct {
	db   *sql.DB
	read *sql.DB
	// path is the database file both pools are opened against, or
	// ":memory:". ConvertToIncrementalVacuum needs it to place its
	// snapshot beside the live file and to swap the two.
	path string
	// gate holds new physical connections off while the database file
	// is being replaced. Both pools open through it; see connGate.
	gate *connGate
	// fileMu serializes the operations that own the whole database file
	// or the writer connection's local state across several statements:
	// RestoreFrom and ConvertToIncrementalVacuum. Ordinary accessors do
	// not take it.
	fileMu sync.Mutex
	// readsQuiesced routes reads back to the writer pool while an
	// operation needs the database to itself — see quiesceReads.
	readsQuiesced atomic.Bool
	// reads counts the read statements accessors have issued; see
	// ReadCount.
	reads atomic.Uint64
	// readObserver is the function ObserveReads set, or nil.
	readObserver atomic.Pointer[func()]
	// mirrorReads is each tracker mirror root's read clock
	// (BeginMirrorRead).
	mirrorReads mirrorReadClocks
	// mirrorBinds is the current bind of each open ticket's issue
	// (ActivateMirrorBind).
	mirrorBinds mirrorBinds
	// assistantsPaused keeps the due reads off the threads that live under
	// an assistant while assistants are turned off (assistants_paused.go).
	assistantsPaused atomic.Bool
	// assistantsHidden keeps those threads out of message search while the
	// setting is off (assistants_paused.go).
	assistantsHidden atomic.Bool
	// writes counts the row writes the writer connection has run; see
	// WriteCount.
	writes *atomic.Uint64
	// writerStmts and readerStmts total each pool's statement caches; see
	// PoolStats. Nil on a store a test assembled by hand.
	writerStmts, readerStmts *stmtCacheStats
	// committed counts the transactions the writer connection has
	// committed; see CommitCount.
	committed *atomic.Uint64
	// historyReads bounds the read pool connections history reads and
	// background checkpoints hold; see historyReadSnapshot.
	historyReads readSlots
	// checkpoints is the loop that copies the WAL into the database file
	// while the store is open; see checkpointer.
	checkpoints checkpointer
	// convertHooks are test-only seams inside the conversion swap.
	convertHooks convertHooks
	// idleTrimWait overrides releaseIdleMemoryWait in tests.
	idleTrimWait time.Duration
	// quiesceHooks are test-only seams in quiesceReadsAfter's drain.
	quiesceHooks quiesceHooks
	// reclaimUnavailableOnce keeps ReclaimFreeSpace's "this database
	// predates incremental auto-vacuum" report to one line per process
	// instead of one per sweep.
	reclaimUnavailableOnce sync.Once
	// Native import and transfer preparation serialize before publishing an AO
	// alias or reserving its provider identity. Entries reclaim themselves.
	nativeLocksOnce sync.Once
	nativeLocks     *keyedlock.Registry
	// deferredMu serializes the runs that advance the deferred migration
	// watermark. See DeferredMigration.
	deferredMu sync.Mutex
	// mirrorCleanup serializes FinishMirrorCleanup runs
	// (tracker_cache_cleanup.go).
	mirrorCleanup sync.Mutex
	// cards holds the subagent card accumulators between flushes
	// (subagent_card.go).
	cards subagentCards
	// groups queues the writes that may share a transaction
	// (group_commit.go).
	groups groupCommit
	// holdersReleased is the function OnHoldersReleased set, or nil.
	holdersReleased atomic.Pointer[func()]
	// threadRequestChanged is the function OnThreadRequestChanged set, or
	// nil.
	threadRequestChanged atomic.Pointer[func(ThreadRequestChange)]
	// agentRecordDeleted is the function OnAgentRecordDeleted set, or nil.
	agentRecordDeleted atomic.Pointer[func(home string)]
	// run is this open's run identity, random and never empty: an async
	// question this Store records carries it (async_questions.run_id), and
	// one whose mark differs was recorded before this run of the app
	// (AsyncQuestionGroup.AskedThisRun). Every open is a new run, as a
	// restart is; production opens one Store per process.
	run string
	// agentStopPageReadForTest, set only by tests before the store is
	// shared, runs in ListThreadAgentStopRows after each full page, so a
	// test can write a request between two of its pages.
	agentStopPageReadForTest func()
	// pairingAccessReadForTest, set only by tests before the store is
	// shared, wraps the reads of PairingAccessOf, so a test can write
	// between two of them.
	pairingAccessReadForTest func(sqlQueryer) sqlQueryer
}

// Options configures NewWithOptions.
type Options struct {
	// Context bounds the migrations. Cancelling it interrupts the running
	// migration, whose transaction rolls back, and the open fails with
	// the context's error. Nil means context.Background().
	Context context.Context
	// OnMigration, when set, is called before each pending migration runs.
	OnMigration func(MigrationStep)
	// RefusePendingMigrations fails the open of an existing database with
	// pending migrations with a MigrationsPendingError, before anything
	// writes. A database is migrated only by a trial that snapshots it
	// first (docs/specs/app-update.md, the no-live-migration rule). A new
	// database has nothing to protect and is created as usual.
	RefusePendingMigrations bool
	// checkpointInterval overrides the checkpointer's interval in tests.
	// Zero means the checkpointInterval constant.
	checkpointInterval time.Duration
	// scratch is for a database the caller deletes after use
	// (NewScratchFromTemplate): both pools open with synchronous=OFF
	// (scratchWriterConnPragmas, scratchReaderConnPragmas).
	scratch bool
	// readConns bounds the read pool. Zero means readPoolConns.
	readConns int
	// idleTrimWait overrides releaseIdleMemoryWait in tests. Zero means
	// the constant.
	idleTrimWait time.Duration
}

// New opens (or creates) the SQLite database at the given path and runs
// migrations. ":memory:" opens a private in-memory database on one
// connection, with no read pool, and creates the schema on it.
// A test that wants a migrated store clones a template instead
// (storetest.Clone, or newTestStore in this package's tests).
func New(dbPath string) (*Store, error) {
	return NewWithOptions(dbPath, Options{})
}

// NewWithOptions is New with a migration context and progress hook.
func NewWithOptions(dbPath string, opts Options) (*Store, error) {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := recoverInterruptedSwap(dbPath); err != nil {
		return nil, err
	}
	gate := &connGate{}
	commits := newCommitSignal()
	writes := new(atomic.Uint64)
	committed := new(atomic.Uint64)
	pragmas, readerPragmas := writerConnPragmas, readerConnPragmas
	if opts.scratch {
		pragmas, readerPragmas = scratchWriterConnPragmas, scratchReaderConnPragmas
	}
	writerStmts, readerStmts := new(stmtCacheStats), new(stmtCacheStats)
	db, err := openPool(writerDSN(dbPath, pragmas), gate, commits, writes, committed, writerStmts)
	if err != nil {
		return nil, fmt.Errorf("store: open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	// failed closes the writer of an open that cannot finish and joins a
	// failed close into the open's error.
	failed := func(err error) (*Store, error) {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("store: close the database after a failed open: %w", closeErr))
		}
		return nil, err
	}

	if opts.RefusePendingMigrations {
		if err := refusePendingMigrations(db); err != nil {
			return failed(err)
		}
	}
	if err := runMigrationsContext(ctx, db, pragmas, opts.OnMigration); err != nil {
		// The refusal is already the sentence the boot failure shows.
		if tooNew := (*SchemaTooNewError)(nil); errors.As(err, &tooNew) {
			return failed(err)
		}
		return failed(fmt.Errorf("store: run migrations: %w", err))
	}
	if err := ensureStoreIdentity(db); err != nil {
		return failed(err)
	}

	run, err := newRunID()
	if err != nil {
		return failed(err)
	}
	readConns := opts.readConns
	if readConns <= 0 {
		readConns = readPoolConns
	}
	s := &Store{db: db, path: dbPath, gate: gate, writes: writes, committed: committed, run: run, writerStmts: writerStmts, readerStmts: readerStmts, idleTrimWait: opts.idleTrimWait}

	// Reclaim the WAL file before anything can read from it. Every other
	// checkpoint the app runs is PASSIVE, which recycles WAL pages for
	// reuse but never shrinks the file — so a WAL that ballooned during a
	// session the process did not survive (a Windows Job Object kill, an
	// OOM, a crash) stays at its high-water mark for the rest of the
	// database's life. TRUNCATE resets it to zero bytes but needs a moment
	// with no open read transaction; boot is the one place that moment is
	// structurally free, since the read pool is not open yet and no RPC has
	// been served. Failure is logged, never fatal: an oversized WAL is a
	// disk-space problem, not a reason to refuse to start.
	checkpointed := time.Now()
	bootCheckpoint, bootErr := s.TruncateCheckpoint()
	s.logCheckpoint("boot", checkpointed, bootCheckpoint, bootErr)

	if read, err := openReadPool(db, dbPath, gate, readerPragmas, readConns, readerStmts); err != nil {
		return failed(err)
	} else {
		s.read = read
	}
	if s.read != nil {
		// The boot checkpoint copied every commit the migrations made.
		select {
		case <-commits:
		default:
		}
		interval := opts.checkpointInterval
		if interval == 0 {
			interval = checkpointInterval
		}
		s.startCheckpointer(ctx, commits, interval)
	}
	return s, nil
}

// openReadPool opens the read-only pool for a file-backed WAL database,
// or returns nil (no pool, reads fall back to the writer) when the
// database is in-memory or WAL didn't take. Never returns a non-nil
// pool that hasn't served a probe query: a read pool that cannot read
// is a config error worth failing startup over. conns bounds the pool's
// open and idle connections.
func openReadPool(db *sql.DB, dbPath string, gate *connGate, pragmas []connPragma, conns int, stmts *stmtCacheStats) (*sql.DB, error) {
	if dbPath == ":memory:" || strings.Contains(dbPath, "mode=memory") {
		return nil, nil
	}
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return nil, fmt.Errorf("store: probe journal_mode: %w", err)
	}
	if journalMode != "wal" {
		// Rollback journaling (NFS / read-only mount fallback): a
		// writer's EXCLUSIVE lock would surface as reader busy errors
		// the single pool structurally never produces. Keep serializing.
		return nil, nil
	}
	// _pragma values apply per connection (verified against
	// modernc.org/sqlite v1.56.0). journal_mode is a property of the
	// database file, so read connections inherit WAL.
	read, err := openPool(poolDSN(dbPath, pragmas), gate, nil, nil, nil, stmts)
	if err != nil {
		return nil, fmt.Errorf("store: open read pool: %w", err)
	}
	read.SetMaxOpenConns(conns)
	read.SetMaxIdleConns(conns)
	var probe int
	if err := read.QueryRow("SELECT 1").Scan(&probe); err != nil {
		return nil, errors.Join(fmt.Errorf("store: read pool probe: %w", err), closeFailedReadPool(read))
	}
	if err := verifyConnPragmas(read, pragmas); err != nil {
		return nil, errors.Join(err, closeFailedReadPool(read))
	}
	return read, nil
}

// closeFailedReadPool closes a read pool openReadPool refused.
func closeFailedReadPool(read *sql.DB) error {
	if err := read.Close(); err != nil {
		return fmt.Errorf("store: close the refused read pool: %w", err)
	}
	return nil
}

// reader returns the pool read-only accessors run their queries on:
// the read pool when it exists and reads aren't quiesced, the writer
// otherwise. Each call independently picks its pool, which is what lets
// quiesceReads drain the read pool without coordinating with in-flight
// accessors. Most reads are single statements; the multi-statement
// reads whose parts must describe ONE WAL snapshot (SyncThreadWindow,
// ReadWorkItemTree, ThreadTitleContextItems) hold a short read-only
// BeginTx instead — quiesceReads' drain wait covers those the same way,
// with its deadline as the backstop.
func (s *Store) reader() *sql.DB {
	s.reads.Add(1)
	if observe := s.readObserver.Load(); observe != nil {
		(*observe)()
	}
	if s.read == nil || s.readsQuiesced.Load() {
		return s.db
	}
	return s.read
}

// ReadCount is how many read statements this store has issued since it
// opened, one per reader() call.
//
// It exists for the tests that pin a read path's round trips, where the
// defect is a query per turn or per thread rather than one query per
// call and no assertion on the returned rows can see it. The counter is
// an atomic add on a path that is about to touch SQLite, and nothing in
// production reads it.
func (s *Store) ReadCount() uint64 { return s.reads.Load() }

// ObserveReads runs fn on the reading goroutine at each read ReadCount
// counts, until the returned stop runs. A window of ReadCount also counts
// whatever another goroutine read meanwhile; fn sees the reading stack, so
// a test can count only the reads of the path it measures. One observer at
// a time; nothing in production sets it.
func (s *Store) ObserveReads(fn func()) (stop func()) {
	s.readObserver.Store(&fn)
	return func() { s.readObserver.CompareAndSwap(&fn, nil) }
}

// WriteCount is how many row writes the writer connection has run since
// the store opened: each INSERT, UPDATE, DELETE or REPLACE statement,
// and each executed WITH, counted once per run whether or not it changed
// a row. Migrations count too.
//
// It is ReadCount's counterpart, for the tests that pin a write path's
// statements. It counts statements, not rows, so a single statement that
// writes many rows counts once. Nothing in production reads it.
func (s *Store) WriteCount() uint64 { return s.writes.Load() }

// CommitCount is how many transactions the writer connection has
// committed since the store opened, an autocommit statement's included:
// each is a turn holding the one writer. It is WriteCount's counterpart
// for the tests that pin how many writer transactions a path takes.
// Nothing in production reads it.
func (s *Store) CommitCount() uint64 { return s.committed.Load() }

// PoolStats is a reading of the store's two connection pools.
type PoolStats struct {
	Writer ConnPoolStats
	// Reader is zero when the store has no read pool.
	Reader ConnPoolStats
}

// ConnPoolStats is one pool's connections and statement caches. Each open
// connection holds its own page cache, schema and compiled statements, so
// these are the SQLite memory owners the Go heap figures cannot see.
type ConnPoolStats struct {
	OpenConns int
	InUse     int
	// CachedStatements is how many compiled statements the pool's
	// connections hold.
	CachedStatements int64
	// StatementHits and StatementMisses count, since the store opened,
	// runs that reused a compiled statement and runs that compiled one.
	StatementHits   uint64
	StatementMisses uint64
}

// PoolStats reads both pools without taking a connection, for the harness
// perf sampler.
func (s *Store) PoolStats() PoolStats {
	return PoolStats{Writer: connPoolStats(s.db, s.writerStmts), Reader: connPoolStats(s.read, s.readerStmts)}
}

func connPoolStats(db *sql.DB, stmts *stmtCacheStats) ConnPoolStats {
	if db == nil {
		return ConnPoolStats{}
	}
	pool := db.Stats()
	out := ConnPoolStats{OpenConns: pool.OpenConnections, InUse: pool.InUse}
	if stmts != nil {
		out.CachedStatements = stmts.entries.Load()
		out.StatementHits = stmts.hits.Load()
		out.StatementMisses = stmts.misses.Load()
	}
	return out
}

// quiesceReads routes new reads to the writer pool, waits for in-flight
// read-pool queries to drain, runs fn, then restores read-pool routing.
//
// It exists for the two operations that need no open read transaction on
// the database: PRAGMA wal_checkpoint(TRUNCATE), which reports Busy and
// reclaims nothing while any reader holds a mark, and the
// ConvertToIncrementalVacuum file swap, which must leave no connection on
// the old file. Reads are not quiesced for space reclamation:
// incremental_vacuum runs as ordinary short write transactions.
//
// During fn every read queues behind the writer, so fn must be short.
// readQuiesceSettleTick is both the drain poll interval and the one-tick
// pause quiesceReads takes before its first poll. See the comment there.
const readQuiesceSettleTick = 5 * time.Millisecond

func (s *Store) quiesceReads(fn func() error) error {
	return s.quiesceReadsAfter(readQuiesceSettleTick, fn)
}

// quiesceReadsAfter is quiesceReads with the pause before its first poll
// given: Close passes zero, since it quiesces a read pool it has closed.
// database/sql begins no statement on a closed pool, so a goroutine that
// took the pool from reader() fails instead of opening a read transaction,
// and the statements already running are the ones Stats().InUse counts.
func (s *Store) quiesceReadsAfter(settle time.Duration, fn func() error) error {
	if s.read == nil {
		return fn()
	}
	s.readsQuiesced.Store(true)
	defer s.readsQuiesced.Store(false)

	// One settle tick before the first poll. `readsQuiesced` routes every
	// NEW reader() call to the writer, but a goroutine that already took
	// the read pool out of reader() and has not yet issued its statement
	// is counted by neither side: it will never consult readsQuiesced
	// again, and it is not yet in Stats().InUse. Polling immediately can
	// therefore see a drained pool and hand fn the exclusive lock while
	// that statement is still on its way. The tick gives the handoff a
	// moment to become visible.
	//
	// This is DELIBERATELY a mitigation, not a fix, and the window is not
	// closed. Closing it means the pool hands out a release handle rather
	// than a bare *sql.DB, so quiescing can wait on a count it actually
	// owns — which means threading acquire/release through roughly a
	// hundred read accessors and turning reader() from a one-line selector
	// into a lifecycle. That is not worth it here, because losing the race
	// is bounded and non-corrupting: the late statement opens a read
	// transaction against the same WAL database fn is rebuilding, so
	// either it waits out fn's exclusive lock or fn waits out its read
	// mark, and whichever waits is absorbed by `busy_timeout`. Nothing
	// reads torn state, nothing is written twice, and the cost is a
	// microsecond-scale stall on a path that already runs a checkpoint.
	// The file swap does not rely on this mitigation: it verifies that
	// both pools hold zero connections before it renames anything.
	time.Sleep(settle)

	// In-flight read-pool work is short — single statements, plus the
	// few bounded read-only transactions reader()'s doc lists; poll
	// until it drains. The deadline is a backstop — if something wedges,
	// fn still runs and the writer's busy_timeout takes over, matching
	// the pre-read-pool worst case.
	deadline := time.Now().Add(5 * time.Second)
	for s.read.Stats().InUse > 0 && time.Now().Before(deadline) {
		if s.quiesceHooks.waiting != nil {
			s.quiesceHooks.waiting()
		}
		time.Sleep(readQuiesceSettleTick)
	}
	if s.quiesceHooks.drained != nil {
		s.quiesceHooks.drained()
	}
	return fn()
}

// quiesceHooks are test seams in quiesceReadsAfter. Production leaves them
// nil; the test of Close's drain sets them, because whether the drain
// waits for a read is decided only by what runs while that read is held.
type quiesceHooks struct {
	// waiting runs at each poll that finds a read pool statement running.
	waiting func()
	// drained runs once the drain ends, before fn.
	drained func()
}

// Close closes the database connections, truncating the WAL on the way
// out.
//
// Order is load-bearing. The checkpointer stops before the read pool it
// runs on closes. The read pool closes before the truncation because
// TRUNCATE cannot reset a WAL any connection still holds a read mark on,
// and the checkpoint has to run on the writer, which therefore closes last.
// A closed pool begins no statement, so the truncation waits only for the
// reads already running, without quiesceReads' settle pause. A
// failed or blocked checkpoint is logged and shutdown continues: quitting
// must not depend on reclaiming disk space, and the next boot's
// checkpoint picks up whatever this one left behind.
func (s *Store) Close() error {
	var errs []error
	// A clean shutdown leaves every subagent card in its stamps, so the
	// boot pass (RecoverSubagentCards) recomputes the values they hold.
	if err := s.FlushAllSubagentCards(); err != nil {
		errs = append(errs, fmt.Errorf("store: flush subagent cards: %w", err))
	}
	s.stopCheckpointer()
	if s.read != nil {
		if err := s.read.Close(); err != nil {
			errs = append(errs, fmt.Errorf("store: close read pool: %w", err))
		}
	}
	checkpointed := time.Now()
	closeCheckpoint, checkpointErr := s.truncateCheckpoint(0)
	s.logCheckpoint("close", checkpointed, closeCheckpoint, checkpointErr)
	if err := s.db.Close(); err != nil {
		errs = append(errs, fmt.Errorf("store: close writer: %w", err))
	}
	return errors.Join(errs...)
}

// CheckpointResult is the three-column answer PRAGMA wal_checkpoint
// returns. SQLite reports a checkpoint it could not complete as a result
// ROW, not an error, so a caller that only checks err cannot tell a
// reclaimed WAL from an abandoned one.
type CheckpointResult struct {
	// Busy is true when SQLite could not get the locks the mode needed
	// and gave up (after busy_timeout). The WAL is left alone.
	Busy bool
	// WALFrames is the number of frames left in the WAL afterwards, or
	// -1 on a database that is not in WAL mode.
	WALFrames int64
	// Checkpointed is the number of frames moved into the main database.
	Checkpointed int64
}

// TruncateCheckpoint moves the whole WAL into the main database and
// truncates the WAL file to zero bytes.
//
// This is the only checkpoint mode that shrinks the file. PASSIVE, which
// the checkpointer runs, lets SQLite reuse the WAL from its start so the
// file stops GROWING, but the file itself keeps whatever high-water mark
// a burst pushed it to.
//
// The cost is exclusivity: TRUNCATE waits for every reader to finish
// (measured: an open read transaction costs the full busy_timeout and
// then returns Busy with nothing reclaimed), so it runs inside
// quiesceReads — in-flight read-pool queries drain and new reads route
// to the writer for the duration. That makes a stalled reader a stall
// for every reader, so this runs only where quiescence is structurally
// free: after migration at boot and during Close after the read pool is
// gone. It does not belong on a user-facing path or in a periodic sweep.
func (s *Store) TruncateCheckpoint() (CheckpointResult, error) {
	return s.truncateCheckpoint(readQuiesceSettleTick)
}

// truncateCheckpoint is TruncateCheckpoint quiescing reads with the given
// settle (quiesceReadsAfter).
func (s *Store) truncateCheckpoint(settle time.Duration) (CheckpointResult, error) {
	var res CheckpointResult
	err := s.quiesceReadsAfter(settle, func() error {
		var busy int64
		if err := s.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").
			Scan(&busy, &res.WALFrames, &res.Checkpointed); err != nil {
			return err
		}
		res.Busy = busy != 0
		return nil
	})
	if err != nil {
		return CheckpointResult{}, fmt.Errorf("store: truncate checkpoint: %w", err)
	}
	return res, nil
}

// logCheckpoint reports a TruncateCheckpoint that began at started, at a
// lifecycle moment where the caller has decided not to fail on it. Both
// failure shapes are visible: an error, and the silent one where SQLite
// answered with busy=1 and reclaimed nothing. Every outcome says how long
// it took: an update's trial waits on both.
func (s *Store) logCheckpoint(moment string, started time.Time, res CheckpointResult, err error) {
	took := time.Since(started).Round(time.Millisecond)
	switch {
	case err != nil:
		log.Printf("store: %s WAL checkpoint failed duration=%s: %v", moment, took, err)
	case res.Busy:
		log.Printf("store: %s WAL checkpoint blocked by an open read duration=%s; %d frames left in the WAL", moment, took, res.WALFrames)
	default:
		log.Printf("store: %s WAL checkpoint duration=%s frames=%d", moment, took, res.Checkpointed)
	}
}

// ThreadOrigin records the branch and commit observed when a thread was created.
// It is write-once provenance; Thread.Branch tracks the live working tree.
// Empty fields mean unknown, as for a plain directory or an unborn branch.
// Repository identity belongs to the project, never to a copied remote URL.
type ThreadOrigin struct {
	Branch     string `json:"branch,omitempty"`
	HeadCommit string `json:"headCommit,omitempty"`
}

// IsZero reports whether nothing at all was observed.
func (o ThreadOrigin) IsZero() bool {
	return o.Branch == "" && o.HeadCommit == ""
}

// Thread represents a conversation thread.
//
// ID is minted by internal/entityid and is unique across BACKENDS, not
// just within this database: a client attached to more than one backend
// keys its stores, its IndexedDB replica and its deep links by this
// string alone (docs/specs/remote-access.md §10).
//
// ProjectPath is not persisted on threads — ProjectID is the FK to the
// projects table — and three per-thread composer controls
// (ReasoningEffort, FastMode, ContextWindow) are persisted so two threads
// sharing a project can diverge on these axes.
type Thread struct {
	// OwnershipEpoch comes from completed incoming handoffs, never the history
	// cache. Frontends use it to order stale catalogs from different computers.
	OwnershipEpoch int64  `json:"ownershipEpoch"`
	ID             string `json:"id"`
	ProjectID      string `json:"projectId"`
	ProjectPath    string `json:"projectPath"`
	Title          string `json:"title"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	WorkspacePath  string `json:"workspacePath"`
	WorktreePath   string `json:"worktreePath,omitempty"`
	Branch         string `json:"branch,omitempty"`
	SessionRef     string `json:"sessionRef,omitempty"`
	PendingForkRef string `json:"pendingForkRef,omitempty"`
	ForkPreparing  bool   `json:"forkPreparing,omitempty"`
	// Delete is how far a delete had gone with the thread when it was
	// read: claimed (threads.delete_claim) or committed (threads.deleting).
	// CheckThreadExecutionAccess refuses both; only a commit is the
	// thread's end (CheckThreadDeliverable). Never sent to a client.
	Delete ThreadDeleteState `json:"-"`
	// PendingForkResumeAt pins the transcript cut for a lazy Claude fork:
	// the source-session leaf uuid captured when the fork was taken. The
	// fork's first session start passes it (repaired against the CLI's
	// resume filters) as --resume-session-at alongside --fork-session so
	// the cut lands where the timeline was cut, not wherever the source
	// has grown to by first send. Empty on non-lazy forks and legacy
	// unpinned forks. Cleared with PendingForkRef by both
	// session-ref writers.
	PendingForkResumeAt        string                   `json:"pendingForkResumeAt,omitempty"`
	Mode                       string                   `json:"mode"`
	ReasoningEffort            string                   `json:"reasoningEffort"`
	FastMode                   bool                     `json:"fastMode"`
	ContextOverride            contextpolicy.Preference `json:"contextOverride,omitzero"`
	ContextWindow              int                      `json:"contextWindow"`
	AutoCompactStandardPercent int                      `json:"autoCompactStandardPercent"`
	AutoCompactExtendedPercent int                      `json:"autoCompactExtendedPercent"`
	// RuntimeMode is one of provider.RuntimeMode's three values. Kept as
	// a plain string on the struct so store/ doesn't import provider/
	// (which would create a cycle) — provider.NormalizeRuntimeMode is the
	// authoritative normalizer at the binding boundary.
	RuntimeMode        string `json:"runtimeMode"`
	ForkedFromThreadID string `json:"forkedFromThreadId,omitempty"`
	LastTokenUsage     string `json:"lastTokenUsage,omitempty"`
	CreatedAt          int64  `json:"createdAt"`
	UpdatedAt          int64  `json:"updatedAt"`
	// LatestTurnCompletedAt is the newest completed turn timestamp for
	// sidebar read-state. Unlike UpdatedAt, it ignores metadata-only changes
	// such as session refs, title/model changes, and settings edits.
	LatestTurnCompletedAt *int64 `json:"latestTurnCompletedAt,omitempty"`
	Archived              bool   `json:"archived"`
	// LastReadAt is the Unix-ms timestamp of when the user last viewed
	// the thread. New rows are seeded with a creation-time baseline so a
	// later completion can be detected as unread even if the user switched
	// away before the first turn settled. NULL (nil) means "never tracked"
	// and is treated as read by the UI so pre-migration rows don't all show
	// as unread on first launch. Set by MarkThreadReadShown and MarkThreadsRead
	// (the client marks a thread read once the person can see it), by a
	// delivered spawn answer (MarkThreadReadThrough) and a quiet posts turn
	// (KeepThreadReadPast), and stamped to zero by MarkThreadUnread.
	LastReadAt *int64 `json:"lastReadAt,omitempty"`
	// Attention is the flag raised for the user (a post's needs, SettleProse,
	// or SetThreadAttentionIfNonePending), nil when none is raised. It is
	// pending while LastReadAt is before its At, as an unread completion is,
	// so a read of the thread clears it.
	Attention *ThreadAttention `json:"attention,omitempty"`
	// PinnedAt is the Unix-ms timestamp of when the user pinned the
	// thread. NULL (nil) = unpinned. Pinned threads sort into two manual
	// attention groups above needs-attention in the sidebar. Set by
	// PinThread; cleared by UnpinThread.
	PinnedAt *int64 `json:"pinnedAt,omitempty"`
	// PinGroup is PinGroupFront or PinGroupBack while pinned. NULL keeps
	// pre-v71 pinned rows in the front-burner group without a backfill;
	// unpinned rows always store NULL. Owned by the narrow pin mutators.
	PinGroup *int `json:"pinGroup,omitempty"`
	// GroupID names the sidebar thread group this row belongs to
	// (migration v76), or "" for a top-level thread. SetThreadGroup is its
	// ONE writer. A grouped row pins like any other; a row that joins or
	// leaves a group loses its pin (SetThreadGroup, DeleteThreadGroup), and
	// DeleteThreadGroup ungroups its members before the group row goes.
	GroupID string `json:"groupId,omitempty"`
	// Placement is where the sidebar shows the row (migration v154):
	// PlacementOwned nowhere, as a worker of the thread that spawned it
	// (SpawnedByThreadID); PlacementGrouped in GroupID's group;
	// PlacementStandalone as a plain row of its project. The schema makes
	// it grouped exactly when GroupID is set. Its writers are
	// SetThreadGroup, SetThreadPlacement, the write that names a local
	// spawn's thread and a handoff; an insert derives it from GroupID, so
	// the field is ignored there.
	Placement string `json:"placement"`
	// WorktreeSetupState is the durable half of the per-project worktree
	// setup run this thread's worktree was cut with (migration v47):
	// "running", "failed", or "" for nothing to say — never ran, succeeded,
	// was cancelled, or the thread has since left that worktree. The
	// streaming panel state is in-memory and dies with the process; this is
	// what a restart still knows, and what the sidebar's "Setup failed" pill
	// falls back to.
	WorktreeSetupState string `json:"worktreeSetupState"`
	// ImportSource names the provider whose on-disk session this thread was
	// imported from (migration v50): "claude", "codex", or "" for a thread
	// AO created itself. Provenance, not a badge — it is what gates the
	// "Check for Provider Updates" affordance, which SessionRef cannot do
	// because every thread that has run a turn has one. Written once by the
	// import and deliberately absent from updateThreadSetSQL, so no
	// whole-row UpdateThread can rewrite it.
	ImportSource string `json:"importSource"`
	// CreatedByDevice names the screen that started this thread — the
	// durable per-browser-profile device id the connection carries
	// (transport.ClientIdentity), empty when the backend created the thread
	// itself or when the caller had no connection behind it.
	//
	// Provenance, not an audit trail: written once at creation and
	// deliberately absent from updateThreadSetSQL, like ImportSource above.
	// A column holds one answer, so re-stamping it on every mutation would
	// destroy the fact it exists to keep and still not record a history.
	CreatedByDevice string `json:"createdByDevice,omitempty"`
	// Origin is where this thread's workspace stood in git when the thread
	// was created. Write-once for the same reason and by the same mechanism
	// as the two fields above.
	Origin ThreadOrigin `json:"origin"`
	// AgentID names the assistant whose current thread this is, "" for
	// any other thread (docs/specs/standing-agents.md, "Standing agent").
	// PastAgentID names the assistant a handoff superseded this thread for,
	// and AgentSupersededAt is when. All three are derived from agents and
	// agent_past_threads, not persisted threads columns.
	AgentID           string `json:"agentId,omitempty"`
	PastAgentID       string `json:"pastAgentId,omitempty"`
	AgentSupersededAt *int64 `json:"agentSupersededAt,omitempty"`
	// HelperOfAgentID names the assistant this thread is a helper of: a
	// thread it spawned without a project, always owned by it
	// (agent_helpers). Read like the three above; CreateThread and a fork
	// record it from this field.
	HelperOfAgentID string `json:"helperOfAgentId,omitempty"`
	// NextOfAgentID names the assistant whose next thread this is: the
	// thread New Thread, Same Assistant opened, which the assistant moves
	// to at the person's first send in it (agents.next_thread_id). Read
	// like the four above.
	NextOfAgentID string `json:"nextOfAgentId,omitempty"`
	// AgentAllProjects and AgentProjectIDs are the projects the assistant
	// whose current thread this is serves (agents.all_projects,
	// agent_projects), for the sidebar's assistant card. Derived; empty for
	// any other thread.
	AgentAllProjects bool     `json:"agentAllProjects,omitempty"`
	AgentProjectIDs  []string `json:"agentProjectIds,omitempty"`
	// SpawnedByThreadID names the local thread whose thread_spawn made this
	// one, read from its spawn link (spawnerOfSQL), or "" when the user
	// started it or its spawner is gone; an owned thread's owner. Derived: the spawn request
	// row is the record, and it outlives the retention floor while this
	// thread exists (spawnLineageSQL).
	SpawnedByThreadID string `json:"spawnedByThreadId,omitempty"`
	// SpawnedByComputerID names the paired computer whose owned spawn made
	// this thread, read from its link (spawn_links.go), or "" for none.
	// Derived, as SpawnedByThreadID is; set whatever the placement, so a
	// linked thread given a sidebar row can be owned again.
	SpawnedByComputerID string `json:"spawnedByComputerId,omitempty"`
	// SpawnInstructions is the text a thread_spawn appended to this
	// thread's system prompt for its whole life: its profile's
	// instructions, then the spawn's own (migration v155). Every session
	// start appends it after what the app and the person append. Written
	// at creation and carried by a fork and a transfer; absent from
	// updateThreadSetSQL, so nothing rewrites it.
	SpawnInstructions string `json:"spawnInstructions,omitempty"`
	// SpawnLevel is the sub-thread level a paired computer's spawn or ask
	// carried here (migration v155): how far below a thread the person
	// talks to the thread is. Zero for every thread a local spawn, a local
	// ask or the person made, whose level its links answer
	// (SubThreadLevel), and zero again once the thread is transferred. It
	// counts only while the thread is owned or an ask copy
	// (carriedLevelSQL), so a sidebar row ends it and Remove from Sidebar
	// restores it.
	SpawnLevel int `json:"spawnLevel,omitempty"`
	// AskCopy marks the hidden copy a thread_ask runs in (a scratch thread
	// its request owns, scratch_threads.request_token): it takes no
	// message from a person and cannot be kept, and it is deleted once it
	// answers. Derived; false for a side chat and every other thread.
	AskCopy bool `json:"askCopy,omitempty"`
	// HasActionableProposedPlan is derived for sidebar boot state. It is
	// true when the latest assistant proposed plan is completed and has
	// not been implemented yet. It is not a persisted threads column.
	HasActionableProposedPlan bool `json:"hasActionableProposedPlan"`
	// HasIncompleteTurn is derived from the newest turn row: it settled
	// with stop_reason='interrupted' (an interrupt, a provider's death, or
	// a crash RecoverCrashedTurns settled at boot) after the user last read
	// the thread. An open row is never this (turn_newest.go). It is not a
	// persisted threads column.
	HasIncompleteTurn bool `json:"hasIncompleteTurn"`
	// HasOpenTurn is derived from the newest turn row: it is still in
	// flight (completed_at=NULL), a running turn until its settle
	// (turn_newest.go). The frontend learns a
	// running turn from its live events instead. It is not a persisted
	// threads column.
	HasOpenTurn bool `json:"-"`
	// HasFailedTurn is derived from the newest turn: it is true when that
	// turn settled with stop_reason='error' or when an `error` item was
	// persisted at or after its index (orphan errors have no turn row of
	// their own), and the user has not read the thread since. It is the
	// durable form of the sidebar's Failed pill: attention state, cleared
	// by reading like Interrupted, superseded by the next turn. It is not
	// a persisted threads column.
	HasFailedTurn bool `json:"hasFailedTurn"`
	// NewestTurnErrorAt is the time of the thread's newest turn error
	// (newest_turn_error_at), the time HasFailedTurn compares with the read
	// marker for an error that has no turn of its own. A pane's read
	// carries it among the times it held (MarkThreadReadShown).
	NewestTurnErrorAt *int64 `json:"newestTurnErrorAt,omitempty"`
	// TicketLink is the tracker ticket the thread is linked to
	// (thread_tickets), nil for none. Its State and ConnectionID are
	// derived by the computer that reads the row; nothing stores them from
	// a row, and a transfer's receiver derives its own.
	TicketLink *ThreadTicketLink `json:"ticketLink,omitempty"`
	// IsDraft is true when no items have been persisted for the thread.
	// Used by the sidebar to render a draft indicator and by the project
	// sort projection to exclude drafts from "last activity" so creating
	// or configuring an unsent thread does not move the project to the
	// top. It is not a persisted threads column.
	IsDraft bool `json:"isDraft"`
}

type ThreadContextSettings struct {
	Provider                   string
	Model                      string
	ProjectID                  string
	ContextWindow              int
	AutoCompactStandardPercent int
	AutoCompactExtendedPercent int
}

// ThreadWorkspaceRef is the narrow thread shape needed for workspace/worktree
// ownership checks. It deliberately includes archived threads because archived
// rows can be restored later and must not point at a removed worktree.
type ThreadWorkspaceRef struct {
	ID            string
	WorkspacePath string
	WorktreePath  string
}

// Project represents a user-defined grouping of threads rooted at a
// directory. Threads belong to a project via the project_id FK; the
// project's path is the canonical workspace root, though individual
// threads may operate in a worktree that diverges from project.path.
//
// ID carries the same cross-backend uniqueness contract as Thread.ID
// (internal/entityid). Path does not: two machines checked out at the
// same path are two projects.
type Project struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	Color        string `json:"color,omitempty"`
	SortPosition int    `json:"sortPosition"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	Archived     bool   `json:"archived"`
	// RepositoryID is the only cross-computer repository key, verified by its forge.
	RepositoryID string `json:"repositoryID,omitempty"`
	// IdentitySource invalidates a cached ID when this checkout changes origin.
	// It is backend-private and never participates in project matching.
	IdentitySource string `json:"-"`
	IdentityError  string `json:"identityError,omitempty"`
}

// Item represents a persisted timeline entry.
type Item struct {
	// CompletionLaunch is read-time presentation context, never an additional timeline row.
	CompletionLaunch *Item `json:"completionLaunch,omitempty"`
	// DiscardedBy is the id of the abandonment record naming this row as
	// one Claude discarded after a stalled response (discarded_rows.go).
	// Read-time, never stored: a page serves the row marked whether or not
	// it holds the record.
	DiscardedBy string `json:"discardedBy,omitempty"`
	ID          string `json:"id"`
	ThreadID    string `json:"threadId"`
	TurnIndex   int    `json:"turnIndex"`
	ItemIndex   int    `json:"itemIndex"`
	Kind        string `json:"kind"`
	Role        string `json:"role"`
	Status      string `json:"status"`
	Summary     string `json:"summary"`
	PayloadID   string `json:"payloadId,omitempty"`
	PayloadKind string `json:"payloadKind,omitempty"`
	PayloadMeta string `json:"payloadMeta,omitempty"`
	// PayloadPreviewSpans is the linked payload's preview_spans column:
	// a version-stamped highlight span blob (JSON, shape owned by the
	// app layer) covering the inline-diff preview patches in
	// PayloadMeta. Rides item list reads so cold-mounted diff cards
	// paint highlighted without an RPC; empty means "not computed" and
	// the frontend falls back to the highlight RPC path.
	PayloadPreviewSpans string `json:"payloadPreviewSpans,omitempty"`
	InputPayloadID      string `json:"inputPayloadId,omitempty"`
	ParentID            string `json:"parentId,omitempty"`
	IsBackground        bool   `json:"isBackground,omitempty"`
	CompletionOf        string `json:"completionOf,omitempty"`
	ToolName            string `json:"toolName,omitempty"`
	Decision            string `json:"decision,omitempty"`
	Meta                string `json:"meta,omitempty"`
	// Posts is the row's place in a posts turn (posts_rows.go): 0 for an
	// ordinary row, 1 for a top-level row of a posts turn, 2 for a post.
	// A write never lowers a top-level row's value, and a child row is 0
	// (itemUpdateSQL).
	Posts     int   `json:"posts,omitempty"`
	CreatedAt int64 `json:"createdAt"`
	UpdatedAt int64 `json:"updatedAt"`
	// Rev is the owning thread's history_rev at the moment this row's
	// read result last changed (docs/architecture/thread-replica-sync.md
	// §3.1). Two reads of the same (ID, Rev) are byte-identical, except
	// PayloadPreviewSpans, a derived cache the client version-checks
	// against the payload content it holds (see bumpHistoryRevForPayloadTx).
	// That is what lets a client describe a held window by its (id, rev)
	// pairs instead of shipping the rows back.
	//
	// It is stamped only by the item history triggers, never by Go: no
	// INSERT or UPDATE column list may assign it a value. Imported
	// history rows read as -1 because they live in shared immutable
	// chunks with no thread-scoped place to stamp; a window containing
	// one cannot be verified by digest (see importedItemRevExpr and
	// UnstampedItemRev, which is the same refusal for a wire row an
	// emitter altered on purpose).
	Rev int64 `json:"rev"`
	// StreamEnd is the UTF-8 byte length of the text a streaming
	// assistant_text, thinking or compaction_reasoning row has persisted:
	// the offset its next live delta starts at, and the offset its Summary
	// ends at. It is set only on those rows while they stream. A live
	// client places the deltas it holds against a read of the row by it.
	StreamEnd *int64 `json:"streamEnd,omitempty"`
	// SubagentCard is the card of the row's parent (OpenSubagentCard),
	// never read back. A write of a visible row with a parent needs it,
	// outside a bulk writer (ErrSubagentAnchor): the store feeds the row
	// to the card's accumulators once the write commits.
	SubagentCard *SubagentCard `json:"-"`
}

// Payload represents heavy content stored for on-demand loading.
type Payload struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Meta      string `json:"meta"`
	Data      []byte `json:"data,omitempty"`
	CreatedAt int64  `json:"createdAt"`
}

// PayloadMeta is the meta-only view (no data blob).
type PayloadMeta struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Meta      string `json:"meta"`
	CreatedAt int64  `json:"createdAt"`
}

// ChatBarFavorite is one starred entry in the composer model menu.
// Kind is always "model"; Value is the model slug.
type ChatBarFavorite struct {
	Kind      string `json:"kind"`
	Provider  string `json:"provider,omitempty"`
	Value     string `json:"value"`
	Label     string `json:"label"`
	CreatedAt int64  `json:"createdAt"`
}

// ChatModelProfile remembers the last selected chat-bar settings for a
// provider/model pair. New draft threads seed from the most recently
// updated profile, and model switches restore that model's profile.
type ChatModelProfile struct {
	Provider                   string `json:"provider"`
	Model                      string `json:"model"`
	ReasoningEffort            string `json:"reasoningEffort"`
	FastMode                   bool   `json:"fastMode"`
	ContextWindow              int    `json:"contextWindow"`
	AutoCompactStandardPercent int    `json:"autoCompactStandardPercent"`
	AutoCompactExtendedPercent int    `json:"autoCompactExtendedPercent"`
	RuntimeMode                string `json:"runtimeMode"`
	UpdatedAt                  int64  `json:"updatedAt"`
}

// -- helpers --

func nilIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}

// ThreadAttention is the flag an agent raises on its thread for the user:
// its kind, the short reason it gave and when it raised it.
type ThreadAttention struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// The kinds of attention an agent can flag, as threads.attention_kind
// allows them: a choice that is the user's to make, work ready for the
// user to look at, and something wrong the agent cannot fix alone.
const (
	AttentionDecision = "decision"
	AttentionReview   = "review"
	AttentionProblem  = "problem"
)

// AttentionKinds are the kinds an agent can flag, in the order a post's
// needs lists them.
func AttentionKinds() []string {
	return []string{AttentionDecision, AttentionReview, AttentionProblem}
}

// AttentionPending reports whether t's attention flag still asks for the
// user (attentionPending).
func (t Thread) AttentionPending() bool {
	return t.Attention != nil && attentionPending(t.Attention.At, t.LastReadAt)
}

// attentionPending reports whether a flag raised at at still asks for the
// user: raised after the user last read the thread. A thread never tracked
// (no read marker) has read nothing since, so its flag asks.
func attentionPending(at int64, lastReadAt *int64) bool {
	return lastReadAt == nil || at > *lastReadAt
}

// ValidAttentionKind reports whether kind is one an agent can flag.
func ValidAttentionKind(kind string) bool {
	return slices.Contains(AttentionKinds(), kind)
}
