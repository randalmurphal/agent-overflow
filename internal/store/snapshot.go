package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// SnapshotTo writes a consistent single-file copy of the live database
// to destPath via VACUUM INTO — online-safe under WAL, no lock dance,
// and the output has no sidecar -wal/-shm files. Fails if destPath
// already exists (SQLite refuses to overwrite; callers pick fresh
// names).
//
// Built for the agent test harness (recording bundles, save/restore
// points) but provider-agnostic: it copies whatever schema version the
// live DB is on.
func (s *Store) SnapshotTo(destPath string) error {
	if destPath == "" {
		return fmt.Errorf("store: snapshot destination must be non-empty")
	}
	if _, err := s.db.Exec("VACUUM INTO ?", destPath); err != nil {
		return fmt.Errorf("store: vacuum into %s: %w", destPath, err)
	}
	return nil
}

// RestoreFrom replaces every row in the live database with the
// contents of the snapshot file at srcPath, without closing the live
// connection (the rest of the app keeps its *Store pointer; the result
// is equivalent to having booted against the snapshot).
//
// Version drift is handled by migrating a scratch copy of the snapshot
// first: the file is copied, opened through New (which runs the
// forward-only migration chain), closed, and only then attached as the
// copy source. A snapshot newer than this binary's schema fails inside
// that migration step, which is the correct outcome.
//
// The copy itself runs in one transaction with foreign keys disabled
// (connection-scoped pragma; the store holds exactly one connection):
// delete all rows from every table, then INSERT ... SELECT from the
// attached snapshot per table. sqlite_sequence is reset so AUTOINCREMENT
// counters of copied tables match the snapshot.
// It returns the post-restore Identity so the caller MUST decide where
// to publish it — the App caches identity for the bootstrap manifest,
// and a restore that skipped re-publishing would keep serving the dead
// generation for the life of the process, leaving every attached
// client's replica invalidation circuit open (the exact failure the
// generation exists to prevent).
func (s *Store) RestoreFrom(srcPath string) (_ Identity, err error) {
	// The copy below toggles foreign_keys and attaches a second database
	// on one pinned writer connection. fileMu keeps the conversion swap,
	// which retires connections, from running underneath it.
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	if _, err := os.Stat(srcPath); err != nil {
		return Identity{}, fmt.Errorf("store: snapshot source: %w", err)
	}

	// Migrate a scratch copy up to this binary's schema version.
	scratch, err := migratedScratchCopy(srcPath)
	if err != nil {
		return Identity{}, err
	}
	defer func() { err = errors.Join(err, removeRestoreScratch(scratch)) }()

	// Scope the pinned writer connection inside restoreFromScratch so DETACH,
	// PRAGMA foreign_keys=ON verification, and conn.Close() complete before
	// post-commit callbacks acquire other store mutexes (such as
	// forgetMirrorReads -> mirrorReads.mu, which BeginMirrorRead holds while
	// waiting for the writer connection).
	identity, changedSpawns, committed, err := s.restoreFromScratch(context.Background(), scratch)
	if committed {
		// The mirror's roots went with its rows (restoreEmptiesTable), and so
		// do their read clocks. Run post-commit notifications even if cleanup
		// (DETACH / PRAGMA / conn.Close) reported an error after Commit.
		s.forgetMirrorReads()
		for _, token := range changedSpawns {
			s.noteThreadRequestChanged(ThreadRequestChange{Token: token})
		}
	}
	if err != nil {
		if committed {
			return identity, err
		}
		return Identity{}, err
	}
	return identity, nil
}

func (s *Store) restoreFromScratch(ctx context.Context, scratch string) (identity Identity, changedSpawns []string, committed bool, retErr error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: acquire restore connection: %w", err)
	}
	defer func() {
		if err := conn.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("store: release restore connection: %w", err)
		}
	}()

	tables, err := userTablesConn(ctx, conn)
	if err != nil {
		return Identity{}, nil, false, err
	}

	// Read the LIVE backend id before anything touches store_meta.
	// `store_meta` is an ordinary user table, so the copy loop below
	// replaces its row wholesale with the snapshot's — and the snapshot
	// was minted by whatever store produced it, which for a harness
	// recording is not this one. backend_id names THIS database for the
	// life of the file (store_meta.go); adopting a foreign one would
	// orphan every client replica keyed to the real id and, worse, make
	// two stores claim the same identity. The re-mint below writes it
	// back.
	liveBackendID, err := backendIDForRestoreQ(&connQueryer{ctx: ctx, conn: conn})
	if err != nil {
		return Identity{}, nil, false, err
	}

	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS restore_src", scratch); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: attach snapshot: %w", err)
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, "DETACH DATABASE restore_src"); err != nil && retErr == nil {
			retErr = fmt.Errorf("store: detach snapshot: %w", err)
		}
	}()

	srcTables, err := attachedTablesConn(ctx, conn)
	if err != nil {
		return Identity{}, nil, false, err
	}

	// Run refusal and snapshot-compatibility checks BEFORE disabling
	// foreign keys so a refused restore never toggles foreign_keys=OFF.
	if err := checkRestorePreconditions(ctx, conn, tables, srcTables); err != nil {
		return Identity{}, nil, false, err
	}

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: disable foreign keys: %w", err)
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
			if retErr == nil {
				retErr = fmt.Errorf("store: re-enable foreign keys: %w", err)
			}
			return
		}
		var fk int
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			if retErr == nil {
				retErr = fmt.Errorf("store: verify foreign keys enabled: %w", err)
			}
			return
		}
		if fk != 1 && retErr == nil {
			retErr = fmt.Errorf("store: foreign keys remained disabled after restore (foreign_keys=%d)", fk)
		}
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: begin restore: %w", err)
	}
	defer func() {
		if retErr != nil && !committed {
			if rbErr := tx.Rollback(); rbErr != nil {
				retErr = fmt.Errorf("%w (rollback: %v)", retErr, rbErr)
			}
		}
	}()

	// Bracket the row copy with the history triggers dropped. They exist
	// to catch writes nobody remembered to account for; a whole-database
	// replace is not one of those — the counters it must land on are the
	// snapshot's own, which the copy carries verbatim. Left installed,
	// the DELETE leg would fire one `UPDATE threads` per cleared item row
	// against rows the next statement replaces anyway, and the INSERT leg
	// would be a no-op only for as long as `items` keeps sorting before
	// `threads` in userTables' ORDER BY — a correctness argument resting
	// on a collation accident. Dropping them makes it structural.
	if _, err := tx.Exec(dropHistoryRevTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: drop history triggers: %w", err)
	}
	// The background-launch settlement triggers come off for the same
	// reason, plus one of their own: the copy replays `items` in table
	// order, so the launch and its completion sibling arrive in whatever
	// order rowids give — the triggers would re-derive, row by row, a
	// flag the snapshot already carries settled. Dropping them makes the
	// restored flag the snapshot's by construction.
	if _, err := tx.Exec(dropBackgroundSettleTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: drop background settle triggers: %w", err)
	}

	// The pointer-fork triggers guard live writes: deleting a source that
	// forks still read, or an item below a fork's cut. The clear and the
	// copy replace every row with the snapshot's, lineage included.
	if _, err := tx.Exec(dropForkTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: suspend fork triggers: %w", err)
	}

	if _, err := tx.Exec(dropAttachmentOwnerTriggersSQL + dropSharedChunkAdmissionTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: suspend attachment and chunk admission triggers: %w", err)
	}
	// The thread rows carry the snapshot's turn-error pairs; the triggers
	// would recompute them against half-copied tables.
	if _, err := tx.Exec(dropThreadTurnErrorTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: suspend turn-error triggers: %w", err)
	}
	// The copied subagent stamps describe the copied items; stamping
	// those items again would overwrite the snapshot's revisions.
	if _, err := tx.Exec(dropSubagentAggregateTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: suspend subagent stamp triggers: %w", err)
	}
	// The copied rows carry the snapshot's find text, or none for v150's
	// backfill to fill, which the snapshot's watermark runs again.
	if _, err := tx.Exec(dropFindTextTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: suspend find text triggers: %w", err)
	}
	// The copied tallies are the snapshot's; counting the copied items and
	// ledger rows into them again would double them.
	if _, err := tx.Exec(dropThreadTallyTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: suspend thread tally triggers: %w", err)
	}
	// Replacing history can change the facts an owner already read under an older revision.
	changedSpawns, err = queryStringsTx(tx, `INSERT OR REPLACE INTO main.spawn_revisions(owner_device_id, token, target, end)
		SELECT r.owner_device_id, r.token, r.target_thread_id,
		       CASE WHEN saved.id IS NULL OR saved.deleting THEN 'gone' WHEN r.spawn_link THEN '' ELSE 'released' END
		  FROM main.thread_request_receipts r
		  LEFT JOIN main.threads live ON live.id = r.target_thread_id
		  LEFT JOIN restore_src.threads saved ON saved.id = r.target_thread_id
		 WHERE r.track_spawn = 1 AND r.target_thread_id IS NOT NULL
		   AND (live.id IS NOT saved.id OR live.title IS NOT saved.title OR live.placement IS NOT saved.placement
		        OR live.archived IS NOT saved.archived OR live.deleting IS NOT saved.deleting)
		 RETURNING token`)
	if err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: revise restored spawn links: %w", err)
	}
	var copied []string
	for _, table := range tables {
		if restoreEmptiesTable(table) {
			if _, err := tx.Exec(`DELETE FROM main."` + table + `"`); err != nil {
				return Identity{}, nil, false, fmt.Errorf("store: restore: empty %s: %w", table, err)
			}
			continue
		}
		if restoreSkipsTable(table) {
			continue
		}
		copied = append(copied, table)
		if _, err := tx.Exec(`DELETE FROM main."` + table + `"`); err != nil {
			return Identity{}, nil, false, fmt.Errorf("store: restore: clear %s: %w", table, err)
		}
	}
	for _, table := range copied {
		if !srcTables[table] {
			// The migrated snapshot is on the same schema version, so a
			// missing table means real corruption, not drift.
			return Identity{}, nil, false, fmt.Errorf("store: restore: snapshot missing table %s", table)
		}
		if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO main.%q SELECT * FROM restore_src.%q`, table, table)); err != nil {
			return Identity{}, nil, false, fmt.Errorf("store: restore: copy %s: %w", table, err)
		}
	}
	if _, err := tx.Exec(deleteOrphanTimeEntriesSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: delete the time entries of connections the snapshot lacks: %w", err)
	}
	// A counter follows the table it numbers, including revisions already acknowledged.
	names, err := json.Marshal(copied)
	if err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: encode restored tables: %w", err)
	}
	const copiedSequences = ` WHERE name IN (SELECT value FROM json_each(?))`
	if _, err := tx.Exec(`DELETE FROM main.sqlite_sequence`+copiedSequences, string(names)); err != nil && !isNoSuchTable(err) {
		return Identity{}, nil, false, fmt.Errorf("store: restore: clear sqlite_sequence: %w", err)
	}
	if srcTables["sqlite_sequence"] {
		if _, err := tx.Exec(`INSERT INTO main.sqlite_sequence SELECT * FROM restore_src.sqlite_sequence`+copiedSequences, string(names)); err != nil && !isNoSuchTable(err) {
			return Identity{}, nil, false, fmt.Errorf("store: restore: copy sqlite_sequence: %w", err)
		}
	}
	// Re-install what the copy ran without, from the same var the latest
	// trigger migration installs, so the two can never describe different
	// contracts.
	if _, err := tx.Exec(historyRevTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: recreate history triggers: %w", err)
	}
	if _, err := tx.Exec(backgroundSettleTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: recreate background settle triggers: %w", err)
	}

	if _, err := tx.Exec(forkTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reinstall fork triggers: %w", err)
	}

	if _, err := tx.Exec(attachmentOwnerTriggersSQL + sharedChunkAdmissionTriggersV116SQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reinstall attachment and chunk admission triggers: %w", err)
	}
	if _, err := tx.Exec(threadTurnErrorTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reinstall turn-error triggers: %w", err)
	}
	if _, err := tx.Exec(subagentAggregateTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reinstall subagent stamp triggers: %w", err)
	}
	if _, err := tx.Exec(findTextTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reinstall find text triggers: %w", err)
	}
	if _, err := tx.Exec(threadTallyTriggersSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reinstall thread tally triggers: %w", err)
	}

	// The search index describes the history that was just replaced, and an
	// FTS5 table's shadow tables cannot be copied row by row anyway. Dropping
	// and recreating it, progress row included, leaves the background build to
	// re-derive the index from the restored corpus.
	if _, err := tx.Exec(threadSearchResetSQL); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: reset search index: %w", err)
	}

	// A restore rewinds every thread's history_rev / history_epoch to the
	// snapshot's values while attached clients may hold stamps from the
	// future that snapshot was taken before — a divergent future the
	// counters cannot express, because they only ever count up. Re-minting
	// the replica generation is what invalidates those clients wholesale
	// (docs/architecture/thread-replica-sync.md §3.3); it happens regardless of
	// what generation the snapshot carried, since the snapshot's own value
	// is just another stamp from another timeline. The live backend_id
	// read before the copy is written back in the same statement: it names
	// the store, not its continuity, and the snapshot's copy of it belongs
	// to whichever store minted the snapshot.
	if err := remintStoreIdentityTx(tx, liveBackendID, "store: restore: re-mint replica generation"); err != nil {
		return Identity{}, nil, false, err
	}
	identity, err = identityFrom(tx)
	if err != nil {
		return Identity{}, nil, false, err
	}

	// The deferred migration watermark describes the rows, so it comes from
	// the snapshot with them: a snapshot taken before a deferred phase
	// finished still needs that phase.
	var watermark int
	if err := tx.QueryRow(`PRAGMA restore_src.user_version`).Scan(&watermark); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: restore: read snapshot deferred migration watermark: %w", err)
	}
	if err := writeDeferredWatermark(tx, watermark); err != nil {
		return Identity{}, nil, false, err
	}
	if err := checkRestoreForeignKeysTx(ctx, tx); err != nil {
		return Identity{}, nil, false, err
	}
	// The subagent card accumulators describe the rows being replaced.
	s.cards.resetAll()

	if err := tx.Commit(); err != nil {
		return Identity{}, nil, false, fmt.Errorf("store: commit restore: %w", err)
	}
	return identity, changedSpawns, true, nil
}

// restoreSkipsTable reports whether the whole-database row copy leaves one
// table alone.
//
// A history restore cannot revoke a transfer commit or a remote acceptance, so
// ownership, recovery and remote-command records stay local, tombstones for
// deleted rows included. Thread requests and their receipts join them: a
// request another computer is already running, and the receipt that will
// answer it, are promises this store made outside the history the snapshot
// describes, and so are the owner operations owed to a paired computer.
// Remote workflow dispatches and the receipts that accept them are the same
// kind of promise between computers. The time draft joins them too: an entry posted or sent since the
// snapshot would be offered again, and approving it would log the time
// twice. The activity the recorder measured joins them: it is this
// computer's record of the person's day since the snapshot, which the
// snapshot cannot hold. Its entries of a connection the snapshot lacks are deleted after
// the copy (deleteOrphanTimeEntriesSQL), as the connection's cascade
// would have, since the copy runs with foreign keys off.
//
// The `thread_search*` family is skipped for the opposite reason: it is
// derived, and an FTS5 table's shadow tables have no meaning apart from the
// virtual table that owns them. RestoreFrom recreates them empty instead.
// The tracker mirror is emptied before this list is read
// (restoreEmptiesTable).
func restoreSkipsTable(table string) bool {
	switch table {
	case "thread_transfers", "thread_transfer_sessions", "remote_jobs", "remote_watches",
		"thread_requests", "thread_request_receipts", "thread_receipt_nudges", "thread_owner_ops", "spawn_revisions",
		"push_revision",
		"tracker_time_entries", "activity_spans", "thread_days",
		"workflow_remote_dispatches", "workflow_remote_receipts":
		return true
	}
	return strings.HasPrefix(table, "thread_search")
}

// restoreEmptiesTable reports a table of the tracker mirror
// (tracker_cache_*), which a restore leaves empty: it caches the trackers,
// not the snapshot, and the connections its roots belong to were just
// replaced. The next sync fills it.
func restoreEmptiesTable(table string) bool {
	return strings.HasPrefix(table, "tracker_cache_")
}

// migratedScratchCopy streams the snapshot to a temp file and runs the
// migration chain on the copy, returning the scratch path. The caller
// removes it.
func migratedScratchCopy(srcPath string) (_ string, err error) {
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("store: open snapshot: %w", err)
	}
	scratchFile, err := os.CreateTemp("", "ao-restore-*.db")
	if err != nil {
		return "", errors.Join(fmt.Errorf("store: scratch copy: %w", err), srcFile.Close())
	}
	scratch := scratchFile.Name()
	defer func() {
		if err != nil {
			err = errors.Join(err, removeRestoreScratch(scratch))
		}
	}()
	_, copyErr := io.Copy(scratchFile, srcFile)
	if err := errors.Join(copyErr, srcFile.Close(), scratchFile.Close()); err != nil {
		return "", fmt.Errorf("store: copy snapshot to scratch: %w", err)
	}
	migrated, err := New(scratch)
	if err != nil {
		return "", fmt.Errorf("store: migrate snapshot copy: %w", err)
	}
	if err := migrated.Close(); err != nil {
		return "", fmt.Errorf("store: close migrated snapshot copy: %w", err)
	}
	return scratch, nil
}

// removeRestoreScratch removes a restore's scratch copy. A copy already
// gone is not an error.
func removeRestoreScratch(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("store: remove restore scratch copy: %w", err)
	}
	return nil
}

type connQueryer struct {
	ctx  context.Context
	conn *sql.Conn
}

func (c *connQueryer) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(c.ctx, query, args...)
}

func (c *connQueryer) QueryRow(query string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(c.ctx, query, args...)
}

func checkRestorePreconditions(ctx context.Context, conn *sql.Conn, tables []string, srcTables map[string]bool) error {
	// A prepared installation and an unsealed snapshot refer to the current
	// history/projects. Rewinding them underneath a host job would invalidate
	// a promise already made to the other computer. Completed tombstones remain
	// preserved below; pending operations must settle before a history restore.
	var transferring bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_transfers WHERE phase NOT IN ('complete','canceled'))`).Scan(&transferring); err != nil {
		return err
	}
	if transferring {
		return fmt.Errorf("Finish or cancel conversation transfers before restoring history.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	var recovering bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.thread_draft_recoveries) OR EXISTS(SELECT 1 FROM restore_src.thread_draft_recoveries)`).Scan(&recovering); err != nil {
		return err
	}
	if recovering {
		return fmt.Errorf("Finish recovering edited messages before restoring history; the snapshot must also have no pending edits.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	var commandsRunning bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM remote_jobs WHERE state = 'running')`).Scan(&commandsRunning); err != nil {
		return err
	}
	if commandsRunning {
		return fmt.Errorf("Finish or cancel remote commands before restoring history.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	var missingOwnership bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.owned_threads owned
WHERE EXISTS(SELECT 1 FROM main.thread_transfers live WHERE live.thread_id = owned.id AND live.direction = 'incoming' AND live.phase = 'complete')
AND NOT EXISTS(SELECT 1 FROM restore_src.thread_transfers saved JOIN restore_src.threads history ON history.id = saved.thread_id
WHERE saved.thread_id = owned.id AND saved.direction = 'incoming' AND saved.phase = 'complete' AND saved.ownership_epoch = owned.ownership_epoch))`).Scan(&missingOwnership); err != nil {
		return err
	}
	if missingOwnership {
		return fmt.Errorf("This snapshot predates a conversation received from another computer. Choose a snapshot made after that transfer completed.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	for _, table := range tables {
		if restoreEmptiesTable(table) || restoreSkipsTable(table) {
			continue
		}
		if !srcTables[table] {
			return fmt.Errorf("store: restore: snapshot missing table %s", table)
		}
	}
	return nil
}

// checkRestoreForeignKeysTx verifies foreign-key integrity on all restored and
// skipped tables before commit, refusing and rolling back if a snapshot would
// break FK integrity. Preserved thread_requests, thread_request_receipts, and
// remote_watches references to threads are skipped because RestoreFrom
// intentionally keeps those authoritative local records across snapshots that
// predate the thread (see TestRestoreIssuesFreshRevisionsForChangedWorkerFacts
// in spawn_revisions_test.go and TestRestoreKeepsOwedOwnerOps in
// thread_owner_ops_test.go).
func checkRestoreForeignKeysTx(ctx context.Context, tx *sql.Tx) error {
	if err := compileForeignKeyCheck(ctx, tx); err != nil {
		return fmt.Errorf("store: restore: %w", err)
	}
	probes, err := foreignKeyProbes(ctx, tx)
	if err != nil {
		return fmt.Errorf("store: restore: %w", err)
	}
	checked := map[string]bool{}
	for _, probe := range probes {
		if probe.parent == "threads" && (probe.table == "thread_requests" || probe.table == "thread_request_receipts" || probe.table == "remote_watches") {
			continue
		}
		if checked[probe.table] {
			continue
		}
		if probe.query != "" {
			found, err := foreignKeyProbeFinds(ctx, tx, probe.query)
			if err != nil {
				return fmt.Errorf("store: restore: foreign key check of %q (foreign key %d): %w", probe.table, probe.id, err)
			}
			if !found {
				continue
			}
		}
		checked[probe.table] = true
		if err := reportForeignKeyViolation(ctx, tx, probe.table); err != nil {
			return fmt.Errorf("store: restore: snapshot breaks foreign key integrity of %s: %w", probe.table, err)
		}
	}
	return nil
}

// userTablesConn lists main-schema tables in a stable order, excluding
// SQLite internals. Order doesn't matter for the restore copy (FKs are
// off) but stability keeps errors reproducible.
func userTablesConn(ctx context.Context, conn *sql.Conn) (_ []string, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM main.sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list tables: %w", err)
	}
	defer closeRows(rows, "store: list tables", &err)
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("store: scan table name: %w", err)
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// attachedTablesConn reports the restore_src schema's table set (including
// sqlite_sequence when present).
func attachedTablesConn(ctx context.Context, conn *sql.Conn) (_ map[string]bool, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM restore_src.sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, fmt.Errorf("store: list snapshot tables: %w", err)
	}
	defer closeRows(rows, "store: list snapshot tables", &err)
	out := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("store: scan snapshot table name: %w", err)
		}
		out[name] = true
	}
	return out, rows.Err()
}

func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// deleteOrphanTimeEntriesSQL deletes the time entries whose connection the
// restored tracker_connections lacks.
const deleteOrphanTimeEntriesSQL = `DELETE FROM main.tracker_time_entries
 WHERE NOT EXISTS (SELECT 1 FROM main.tracker_connections c WHERE c.id = tracker_time_entries.connection_id)`
