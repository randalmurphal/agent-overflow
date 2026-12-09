package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ReleaseIdleMemory returns the SQLite memory the store holds for work that
// has gone quiet. It is for an idle moment: it holds the writer and the
// idle read connections while it trims them, which takes well under a
// millisecond per connection.
//
// Every connection is trimmed in place, never closed. Writes depend on the
// writer connection's state, and a read connection costs about 5 ms to
// open (its DSN pragmas and the schema parse) while the pool opens waiting
// connections one at a time, so a client's first reads after the read pool
// closed idle connections took about 45 ms instead of 1
// (BenchmarkReadFanOutAfterIdleTrim). Each connection's cached statements
// that have not run since the previous call are finalized
// (stmtCacheConn.releaseUnused): a statement survives one call after its
// last run, so the statements an active period uses stay compiled. Then
// PRAGMA shrink_memory on the writer frees the unpinned pages of the page
// cache. modernc.org/sqlite builds SQLite with
// SQLITE_ENABLE_MEMORY_MANAGEMENT, so all connections' pages share one
// cache and the pragma frees the read connections' unpinned pages too.
func (s *Store) ReleaseIdleMemory(ctx context.Context) error {
	// The file swap and restore own the connections while they run.
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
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
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("store: release idle memory: %w", err)
	}
	return nil
}

// releaseIdleReaders trims the read pool's idle connections. It holds them
// all at once, since the pool hands out the most recently returned
// connection and taking them one at a time would trim one connection
// repeatedly. A read that takes an idle connection between the count and
// the take leaves the pool to open one for this call, which is then trimmed
// with nothing to release.
func releaseIdleReaders(ctx context.Context, read *sql.DB) error {
	idle := read.Stats().Idle
	conns := make([]*sql.Conn, 0, idle)
	var errs []error
	for range idle {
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
