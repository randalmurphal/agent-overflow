package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"modernc.org/libc"
	"modernc.org/memory"
	sqlite3 "modernc.org/sqlite/lib"
)

// ReleaseIdleMemory returns the SQLite memory the store holds for work that
// has gone quiet. It is for an idle moment: it holds the writer and the
// idle read connections while it trims them, which takes well under a
// millisecond per connection. Its waits for connections end at ctx's
// deadline, or after releaseIdleMemoryWait when ctx has none, so a read
// that takes the last idle connection while the call holds the others
// cannot keep them held.
//
// Every connection is trimmed in place, never closed: writes depend on the
// writer connection's state, and opening read connections costs a client's
// next reads far more than recompiling their statements (Connections in
// docs/architecture/sqlite-store.md). Each connection's cached statements
// that have not run since the previous call are finalized
// (stmtCacheConn.releaseUnused), so a call keeps the statements of the
// activity since the previous one, and a second call with no activity
// between finalizes them too. Then PRAGMA shrink_memory on the writer frees
// the unpinned pages of the page cache, and trimSQLiteAllocator trims
// modernc.org/memory's retained empty regions back to the OS process-wide
// under modernc.org/libc's allocator lock. modernc.org/sqlite builds SQLite
// with SQLITE_ENABLE_MEMORY_MANAGEMENT, so all connections' pages share one
// cache and the pragma frees the read connections' unpinned pages too.
//
// A store whose file a restore or the incremental-vacuum conversion owns is
// not idle; the call then trims nothing and returns nil.
func (s *Store) ReleaseIdleMemory(ctx context.Context) error {
	if !s.fileMu.TryLock() {
		return nil
	}
	defer s.fileMu.Unlock()
	if _, ok := ctx.Deadline(); !ok {
		wait := s.idleTrimWait
		if wait <= 0 {
			wait = releaseIdleMemoryWait
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	var errs []error
	if s.read != nil {
		if err := releaseIdleReaders(ctx, s.read); err != nil {
			errs = append(errs, err)
		}
	}
	writer, err := s.db.Conn(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("take the writer: %w", err))
	} else {
		if err := trimConn(ctx, writer, true); err != nil {
			errs = append(errs, fmt.Errorf("writer: %w", err))
		}
		if err := writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("return the writer: %w", err))
		}
		trimSQLiteAllocator()
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("store: release idle memory: %w", err)
	}
	return nil
}

// releaseIdleMemoryWait bounds ReleaseIdleMemory's waits for connections
// when its caller's context has no deadline.
const releaseIdleMemoryWait = 5 * time.Second

// releaseIdleReaders trims the read pool's idle connections. It holds them
// all at once, since the pool hands out the most recently returned
// connection and taking them one at a time would trim one connection
// repeatedly. It counts the idle connections again before each take. A read
// that takes the last one between the count and the take makes the take
// open a connection below the pool's bound, or wait for one to be returned
// at it, for as long as ctx allows.
func releaseIdleReaders(ctx context.Context, read *sql.DB) error {
	idle := read.Stats().Idle
	conns := make([]*sql.Conn, 0, idle)
	var errs []error
	for len(conns) < idle && read.Stats().Idle > 0 {
		conn, err := read.Conn(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("take a read connection: %w", err))
			break
		}
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		if err := trimConn(ctx, conn, false); err != nil {
			errs = append(errs, fmt.Errorf("read connection: %w", err))
		}
		if err := conn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("return a read connection: %w", err))
		}
	}
	return errors.Join(errs...)
}

// trimSQLiteAllocator asks modernc.org/memory to trim its retained empty
// regions once the next region release runs under modernc.org/libc's
// allocator lock, then triggers a single dedicated-page (>16 KiB) allocation
// and free through SQLite so the trim executes synchronously and race-free.
func trimSQLiteAllocator() {
	tls := libc.NewTLS()
	defer tls.Close()
	p := sqlite3.Xsqlite3_malloc64(tls, 32<<10)
	memory.RequestIdleTrim()
	if p != 0 {
		sqlite3.Xsqlite3_free(tls, p)
	}
}

// trimConn finalizes conn's statements unused since the previous trim and,
// when shrink is set, frees the unpinned pages of the page cache.
func trimConn(ctx context.Context, conn *sql.Conn, shrink bool) error {
	return conn.Raw(func(dc any) error {
		cache, ok := dc.(*stmtCacheConn)
		if !ok {
			return fmt.Errorf("driver connection %T has no statement cache", dc)
		}
		_, err := cache.releaseUnused()
		if shrink {
			if _, shrinkErr := cache.sqliteConn.ExecContext(ctx, "PRAGMA shrink_memory", nil); shrinkErr != nil {
				err = errors.Join(err, fmt.Errorf("shrink the page cache: %w", shrinkErr))
			}
		}
		return err
	})
}
