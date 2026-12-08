package store

import (
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// connPragma is one connection-scoped PRAGMA carried in a pool's DSN.
//
// Connection-scoped is the load-bearing word: unlike journal_mode (a
// property of the database file), these reset to their defaults on every
// new connection. Applying them with Exec after sql.Open only configures
// whichever connection happened to serve that call — database/sql is free
// to close and replace a pooled connection at any time (driver error
// paths, SetConnMaxLifetime, a Close during a failed transaction), and the
// replacement comes up with foreign_keys=0, busy_timeout=0 and
// synchronous=FULL. Measured against modernc.org/sqlite v1.56.0: a
// MaxOpenConns(1) pool configured by Exec reports fk=1/bt=5000/sync=1
// before a recycle and fk=0/bt=0/sync=2 after one, silently.
//
// Putting them in the DSN makes the driver re-apply them to every
// connection instance it opens, which is the only place that can hold.
type connPragma struct {
	// name is the PRAGMA name, used both to build the DSN token and to
	// read the setting back.
	name string
	// dsnValue is the argument the DSN passes, e.g. "5000" or "NORMAL".
	dsnValue string
	// want is the integer the PRAGMA reads back as once applied.
	// SQLite answers symbolic values numerically (synchronous=NORMAL
	// reads back as 1), so the verification compares integers.
	want int64
}

func (p connPragma) dsnToken() string {
	return "_pragma=" + p.name + "(" + p.dsnValue + ")"
}

// writerConnPragmas are the settings every writer connection must carry.
//
//   - busy_timeout=5000 is how long the writer waits for a lock another
//     connection holds before it fails with SQLITE_BUSY. No other
//     connection in the process writes the file: the read pool is
//     query_only, the checkpointer's PASSIVE checkpoint on it takes the
//     checkpoint lock and never the write lock, and the conversion's
//     snapshot connection only reads it (VACUUM INTO). What the writer
//     waits for is another process writing the same file, at BEGIN since
//     its transactions begin IMMEDIATE (writerDSN), and readers leaving
//     the WAL during its TRUNCATE checkpoint (TruncateCheckpoint).
//   - foreign_keys=ON enforces the schema's cascades. A connection that
//     lost it writes orphans that no later connection can explain.
//   - synchronous=NORMAL is the WAL-recommended desktop config. With WAL
//     NORMAL syncs at checkpoint/reuse boundaries instead of every commit.
//     Power-loss can lose the last few committed transactions but the
//     database cannot corrupt — and per root CLAUDE.md principle 2 the
//     provider session files are the authoritative history, so a
//     re-stream covers any lost SQLite-side writes. NORMAL meaningfully
//     shortens fsync stalls during stream bursts, which is the
//     per-block-stop freeze hot path. Execution ownership is an exception:
//     beginDurableTx holds one writer connection with EXTRA/fullfsync until
//     its transfer transaction ends, then restores this ordinary policy.
//   - recursive_triggers=0 is SQLite's default, pinned because the item
//     history triggers depend on it: each one UPDATEs `items` to stamp the
//     rows it just invalidated (history_rev_triggers.go), and only the OFF setting
//     stops that statement re-entering the trigger that issued it. Turning
//     it on would make an insert recurse through its own parent stamp.
//   - wal_autocheckpoint is walCheckpointBoundPages: the checkpointer
//     copies the WAL off the writer, and the writer checkpoints only when
//     the WAL reaches the bound.
var writerConnPragmas = []connPragma{
	{name: "busy_timeout", dsnValue: "5000", want: 5000},
	{name: "foreign_keys", dsnValue: "1", want: 1},
	{name: "synchronous", dsnValue: "NORMAL", want: 1},
	{name: "recursive_triggers", dsnValue: "0", want: 0},
	{name: "wal_autocheckpoint", dsnValue: strconv.Itoa(walCheckpointBoundPages), want: walCheckpointBoundPages},
}

// scratchWriterConnPragmas are writerConnPragmas for a database its caller
// deletes after use (Options.scratch) with synchronous=OFF: no commit or
// writer checkpoint waits for the disk. A crash can corrupt such a file,
// and nothing reads it again.
var scratchWriterConnPragmas = withSynchronousOff(writerConnPragmas)

// scratchReaderConnPragmas are readerConnPragmas for the same database
// with synchronous=OFF, so the checkpointer's PASSIVE checkpoints, which
// run on a read connection, do not wait for the disk either.
var scratchReaderConnPragmas = withSynchronousOff(readerConnPragmas)

func withSynchronousOff(pragmas []connPragma) []connPragma {
	pragmas = slices.DeleteFunc(slices.Clone(pragmas), func(p connPragma) bool { return p.name == "synchronous" })
	return append(pragmas, connPragma{name: "synchronous", dsnValue: "OFF", want: 0})
}

// readerConnPragmas are the settings every read-pool connection must
// carry.
//
//   - query_only(1) makes a mis-routed write fail loudly instead of
//     contending with the writer.
//   - cache_size gives each reader readerCacheKiB of page cache instead of
//     SQLite's 2000 KiB default. modernc.org/sqlite builds SQLite with
//     SQLITE_ENABLE_MEMORY_MANAGEMENT, so the pages of every connection
//     share one budget, the sum of their limits, which any one connection
//     can fill, and its allocator holds each 4 KiB page in an 8 KiB slot.
//     With four long threads open the store kept 18 MB of pages in 39 MiB
//     of SQLite memory at the default, and 9 MB in 22 MiB at 500 KiB. A
//     reader drops its cached pages when it begins a read after any
//     commit, and page, window and thread list reads measured no slower
//     at 500 or 128 KiB.
var readerConnPragmas = []connPragma{
	{name: "busy_timeout", dsnValue: "5000", want: 5000},
	{name: "query_only", dsnValue: "1", want: 1},
	{name: "cache_size", dsnValue: strconv.Itoa(-readerCacheKiB), want: -readerCacheKiB},
}

// readerCacheKiB is each read connection's page cache, in KiB.
const readerCacheKiB = 500

// dsnEscaper %-escapes the three characters that can cut a path short or
// corrupt the query string when it is spliced into a SQLite URI. Spaces
// pass through unescaped.
var dsnEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// poolDSN renders a database path as a SQLite URI DSN carrying pragmas.
//
// The URI form is what makes SQLITE_OPEN_URI parsing apply, and
// modernc.org/sqlite runs each _pragma value verbatim as a "PRAGMA ..."
// statement on every connection it opens (driver.go documents the apply
// order; busy_timeout goes first so nothing else can trip over a lock).
// ":memory:" renders as "file::memory:", the URI spelling of the same
// private in-memory database.
func poolDSN(dbPath string, pragmas []connPragma) string {
	tokens := make([]string, 0, len(pragmas))
	for _, p := range pragmas {
		tokens = append(tokens, p.dsnToken())
	}
	return "file:" + dsnEscaper.Replace(dbPath) + "?" + strings.Join(tokens, "&")
}

// writerDSN is poolDSN for the writer pool, whose transactions begin
// IMMEDIATE (_txlock): each takes the write lock at BEGIN, where
// busy_timeout waits out another connection's write. A deferred
// transaction that reads first holds a snapshot, and SQLite fails its
// later write at once, without the busy handler, when another connection
// holds the write lock (SQLITE_BUSY) or committed since the read
// (SQLITE_BUSY_SNAPSHOT). The pool's one connection already serializes
// the process's transactions, so taking the lock at BEGIN excludes only
// other processes' writers; WAL readers never wait for it. A transaction
// begun with sql.TxOptions.ReadOnly stays deferred.
func writerDSN(dbPath string, pragmas []connPragma) string {
	return poolDSN(dbPath, pragmas) + "&_txlock=immediate"
}

// verifyConnPragmas reads each pragma back and fails when it did not
// take.
//
// This is not belt-and-braces for a driver that might drop a setting —
// it catches the one DSN mistake the driver structurally cannot: _pragma
// values are executed verbatim and unvalidated, and SQLite silently
// ignores an unknown PRAGMA name. A DSN carrying "foreign_key(1)" opens
// without an error and runs the whole app with foreign keys off
// (measured against modernc.org/sqlite v1.56.0). One boot-time read per
// pragma turns that into a startup failure.
//
// It checks the connection the pool hands out now, which is the same
// connection every later caller gets configured the same way — the point
// is proving the DSN is spelled correctly, not surveying the pool.
func verifyConnPragmas(db *sql.DB, pragmas []connPragma) error {
	for _, p := range pragmas {
		var got int64
		if err := db.QueryRow("PRAGMA " + p.name).Scan(&got); err != nil {
			return fmt.Errorf("store: read back PRAGMA %s: %w", p.name, err)
		}
		if got != p.want {
			return fmt.Errorf(
				"store: PRAGMA %s = %d, want %d — the DSN did not apply it (check the _pragma spelling; SQLite ignores unknown pragma names silently)",
				p.name, got, p.want,
			)
		}
	}
	return nil
}
