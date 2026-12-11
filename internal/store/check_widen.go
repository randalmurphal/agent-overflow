package store

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// rewriteTableDDL replaces the stored DDL of each table with what rewrite
// returns for it, through SQLite's writable_schema procedure for loosening
// a constraint, and bumps schema_version once so every connection reloads
// the schema. Only a change every stored row already satisfies, such as a
// value added to a CHECK list, may go this way: no row is checked again,
// so the table is not rebuilt.
func rewriteTableDDL(tx *sql.Tx, rewrite func(table, ddl string) (string, error), tables ...string) error {
	rewritten := make([]string, len(tables))
	for i, table := range tables {
		var ddl string
		if err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl); err != nil {
			return fmt.Errorf("read the %s DDL: %w", table, err)
		}
		next, err := rewrite(table, ddl)
		if err != nil {
			return fmt.Errorf("rewrite the %s DDL: %w", table, err)
		}
		rewritten[i] = next
	}
	var version int64
	if err := tx.QueryRow(`PRAGMA schema_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	if _, err := tx.Exec(`PRAGMA writable_schema = ON`); err != nil {
		return fmt.Errorf("enable writable_schema: %w", err)
	}
	var updateErr error
	for i, table := range tables {
		if _, err := tx.Exec(`UPDATE sqlite_master SET sql = ? WHERE type = 'table' AND name = ?`, rewritten[i], table); err != nil {
			updateErr = fmt.Errorf("store the %s DDL: %w", table, err)
			break
		}
	}
	var bumpErr error
	if updateErr == nil {
		_, bumpErr = tx.Exec(fmt.Sprintf(`PRAGMA schema_version = %d`, version+1))
	}
	if _, err := tx.Exec(`PRAGMA writable_schema = OFF`); err != nil {
		return fmt.Errorf("disable writable_schema: %w", err)
	}
	if updateErr != nil {
		return updateErr
	}
	if bumpErr != nil {
		return fmt.Errorf("bump schema_version: %w", bumpErr)
	}
	return nil
}

// widenCheckListDDL returns ddl with added appended, after sep, to the
// value list of the one CHECK that opens with open. It fails unless ddl
// has exactly one such CHECK and its list is exactly before.
func widenCheckListDDL(ddl, open string, before []string, added, sep string) (string, error) {
	if n := strings.Count(ddl, open); n != 1 {
		return "", fmt.Errorf("the DDL has %d %q CHECKs, want 1", n, open)
	}
	start := strings.Index(ddl, open) + len(open)
	end := strings.Index(ddl[start:], ")")
	if end < 0 {
		return "", fmt.Errorf("the %q CHECK is not closed", open)
	}
	list := ddl[start : start+end]
	var values []string
	for _, value := range strings.Split(list, ",") {
		values = append(values, strings.TrimSpace(value))
	}
	if !slices.Equal(values, before) {
		return "", fmt.Errorf("the %q CHECK admits %v, want %v", open, values, before)
	}
	body := strings.TrimRight(list, " \t\r\n")
	return ddl[:start] + body + sep + added + list[len(body):] + ddl[start+end:], nil
}
