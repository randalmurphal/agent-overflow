package agy

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
)

// failingRows is a database whose every query yields rows, then fails: the
// read error SQLite reports mid-scan for a busy, locked or damaged file.
type failingRows struct {
	columns []string
	rows    [][]driver.Value
	err     error
}

func (f failingRows) Connect(context.Context) (driver.Conn, error) { return failingConn{f}, nil }
func (f failingRows) Driver() driver.Driver                        { return failingDriver{f} }

type failingDriver struct{ f failingRows }

func (d failingDriver) Open(string) (driver.Conn, error) { return failingConn(d), nil }

type failingConn struct{ f failingRows }

func (failingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unsupported")
}
func (failingConn) Close() error              { return nil }
func (failingConn) Begin() (driver.Tx, error) { return nil, errors.New("begin unsupported") }
func (c failingConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &failingCursor{f: c.f}, nil
}

type failingCursor struct {
	f    failingRows
	next int
}

func (c *failingCursor) Columns() []string { return c.f.columns }
func (c *failingCursor) Close() error      { return nil }
func (c *failingCursor) Next(dest []driver.Value) error {
	if c.next < len(c.f.rows) {
		copy(dest, c.f.rows[c.next])
		c.next++
		return nil
	}
	if c.f.err != nil {
		return c.f.err
	}
	return io.EOF
}

var errDiskRead = errors.New("disk I/O error")

// tableInfo is PRAGMA table_info output naming columns, then a read error.
func tableInfo(t *testing.T, columns ...string) *sql.DB {
	t.Helper()
	rows := make([][]driver.Value, 0, len(columns))
	for i, name := range columns {
		rows = append(rows, []driver.Value{int64(i), name, "INTEGER", int64(0), nil, int64(0)})
	}
	db := sql.OpenDB(failingRows{
		columns: []string{"cid", "name", "type", "notnull", "dflt_value", "pk"},
		rows:    rows,
		err:     errDiskRead,
	})
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// A schema read that fails after listing every required column is not a
// verified schema.
func TestVerifyConversationSchemaReportsAFailedRead(t *testing.T) {
	db := tableInfo(t, "trajectory_id", "cascade_id", "idx", "step_type")
	if err := verifyConversationSchema(db); !errors.Is(err, errDiskRead) {
		t.Fatalf("verifyConversationSchema = %v, want the read error", err)
	}
}

// A column read that fails before reaching metadata is an error, not
// "no metadata column", which would choose the other query shape.
func TestStepsHasMetadataColumnReportsAFailedRead(t *testing.T) {
	has, err := stepsHasMetadataColumn(tableInfo(t, "idx", "step_type"))
	if !errors.Is(err, errDiskRead) || has {
		t.Fatalf("stepsHasMetadataColumn = %v, %v, want the read error", has, err)
	}
	has, err = stepsHasMetadataColumn(tableInfo(t, "idx", "metadata"))
	if err != nil || !has {
		t.Fatalf("stepsHasMetadataColumn with metadata = %v, %v, want true", has, err)
	}
}
