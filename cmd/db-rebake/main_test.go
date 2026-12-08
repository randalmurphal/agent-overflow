package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
)

// failingCheck is a database whose foreign_key_check read fails before
// yielding any row, as SQLite does for a busy or damaged file.
type failingCheck struct{}

var errDiskRead = errors.New("disk I/O error")

func (failingCheck) Connect(context.Context) (driver.Conn, error) { return failingCheck{}, nil }
func (failingCheck) Driver() driver.Driver                        { return failingCheck{} }
func (failingCheck) Open(string) (driver.Conn, error)             { return failingCheck{}, nil }
func (failingCheck) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unsupported")
}
func (failingCheck) Close() error              { return nil }
func (failingCheck) Begin() (driver.Tx, error) { return nil, errors.New("begin unsupported") }
func (failingCheck) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return failingCheckRows{}, nil
}

type failingCheckRows struct{}

func (failingCheckRows) Columns() []string         { return []string{"table", "rowid", "parent", "fkid"} }
func (failingCheckRows) Close() error              { return nil }
func (failingCheckRows) Next([]driver.Value) error { return errDiskRead }

// A check whose read failed is not a clean check: the rebake must not
// commit on it.
func TestForeignKeyViolationsReportsAFailedRead(t *testing.T) {
	db := sql.OpenDB(failingCheck{})
	t.Cleanup(func() { _ = db.Close() })
	if violations, err := foreignKeyViolations(db); !errors.Is(err, errDiskRead) {
		t.Fatalf("foreignKeyViolations = %v, %v, want the read error", violations, err)
	}
}

func TestForeignKeyViolationsReadsAViolation(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES parent(id))`,
		`INSERT INTO child (id, parent_id) VALUES (1, 7)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	violations, err := foreignKeyViolations(db)
	if err != nil {
		t.Fatalf("foreignKeyViolations: %v", err)
	}
	if len(violations) != 1 || violations[0].Table != "child" || violations[0].Parent != "parent" {
		t.Fatalf("violations = %+v, want the orphan child row", violations)
	}
}
