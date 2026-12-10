package storetest

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/fixturedir"
)

// Run runs the package's tests inside fixturedir.Guard, for packages whose
// own fixtures are fixturedir.Lazy. Clones need no guard: the template is
// the store's in-memory migrated image (store.NewScratchFromTemplate). Use
// it as the whole body of TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(storetest.Run(m)) }
func Run(m *testing.M) int { return fixturedir.Guard(m.Run) }

// Clone creates a migrated database in tb.TempDir, opens it, and closes it
// on cleanup. The clone is bare-migrated: no project, no thread, no items,
// and an identity of its own. It is a scratch store
// (store.NewScratchFromTemplate): nothing is synced to disk, and its read
// pool holds one connection. A test of durability or of concurrent reads
// opens ClonePath with store.New.
func Clone(tb testing.TB) *store.Store {
	tb.Helper()
	s, _ := CloneFile(tb)
	return s
}

// CloneFile is Clone, also returning the clone's path, for tests that put
// the file in a state no store method writes, such as the one a migration
// leaves.
func CloneFile(tb testing.TB) (*store.Store, string) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "store.sqlite")
	s, err := store.NewScratchFromTemplate(tb.Context(), path)
	if err != nil {
		tb.Fatalf("storetest: open clone: %v", err)
	}
	tb.Cleanup(func() {
		// No writer may store a meta it read back: a read serves the
		// subagent cards in the meta, and a stored copy would freeze one.
		rows, err := s.RowsStoringServedSubagentKeys(10)
		if closeErr := s.Close(); closeErr != nil {
			tb.Errorf("storetest: close clone: %v", closeErr)
		}
		if err != nil {
			// The test closed the store: check the file.
			rows, err = rowsStoringServedSubagentKeysAt(path)
		}
		if err != nil {
			tb.Errorf("storetest: check stored served subagent keys: %v", err)
		} else if len(rows) > 0 {
			tb.Errorf("storetest: stored meta holds served subagent keys: %v", rows)
		}
	})
	return s, path
}

// WithParentCard runs write with item carrying the card of its parent,
// as the store requires of a visible row with a parent written outside a
// bulk writer (store.OpenSubagentCard). A top-level row is written as it
// is. The card is closed after write, which flushes it. For fixtures that
// seed rows straight to the store.
func WithParentCard(s *store.Store, item store.Item, write func(store.Item) error) error {
	if item.ParentID == "" {
		return write(item)
	}
	return s.WithSubagentCard(item.ThreadID, item.ParentID, func(card *store.SubagentCard) error {
		item.SubagentCard = card
		return write(item)
	})
}

func rowsStoringServedSubagentKeysAt(path string) ([]string, error) {
	s, err := store.New(path)
	if err != nil {
		return nil, fmt.Errorf("reopen clone: %w", err)
	}
	rows, err := s.RowsStoringServedSubagentKeys(10)
	return rows, errors.Join(err, s.Close())
}

// ExecSQL runs query on the database file at path over a connection of its
// own, for a test that plants a state no store method writes, such as a
// trigger that refuses one write of the store under test.
func ExecSQL(tb testing.TB, path, query string, args ...any) {
	tb.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		tb.Fatalf("storetest: open %s: %v", path, err)
	}
	_, err = db.Exec(query, args...)
	if err = errors.Join(err, db.Close()); err != nil {
		tb.Fatalf("storetest: exec on %s: %v", path, err)
	}
}

// ClonePath writes a migrated database into tb.TempDir and returns its path
// without opening it, for tests that open (or reopen) the file themselves.
// store.New gives it its identity on the first open.
func ClonePath(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "store.sqlite")
	if err := store.WriteMigratedTemplate(tb.Context(), path); err != nil {
		tb.Fatalf("storetest: clone template: %v", err)
	}
	return path
}
