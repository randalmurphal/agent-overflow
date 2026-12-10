package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// rollbackTx rolls back a transaction its function is leaving and joins a
// rollback that failed to that function's error. It is deferred after Begin
// with the function's named error; after a commit it does nothing.
func rollbackTx(tx *sql.Tx, action string, result *error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		*result = errors.Join(*result, fmt.Errorf("%s: rollback: %w", action, err))
	}
}

// closeRows closes a read's rows and joins a close that failed to that
// read's error. It is deferred after Query with the function's named error.
func closeRows(rows *sql.Rows, action string, result *error) {
	if err := rows.Close(); err != nil {
		*result = errors.Join(*result, fmt.Errorf("%s: close rows: %w", action, err))
	}
}

// closeStmt closes a prepared statement and joins a close that failed to
// its function's error. It is deferred after Prepare with the function's
// named error.
func closeStmt(stmt *sql.Stmt, action string, result *error) {
	if err := stmt.Close(); err != nil {
		*result = errors.Join(*result, fmt.Errorf("%s: close statement: %w", action, err))
	}
}
