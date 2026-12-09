package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"time"
)

// headSchemaSQL is what the migration chain leaves on a new database,
// as statements: every schema object in the order the chain created it,
// the rows it seeded, each right after its table, and the
// migration_versions rows of every migration it ran. It is generated
// from the chain (TestHeadSchemaIsTheChainsOutput) and proven equal to
// it (TestHeadSchemaBuildsTheChainsDatabase).
//
//go:embed schema_head.sql
var headSchemaSQL string

// createHeadSchema gives a database without an applied migration the
// chain's schema in one transaction, instead of replaying every
// migration, and returns the version it recorded. A migration added
// after headSchemaSQL was generated is pending above that version, so
// the chain applies it next.
func createHeadSchema(ctx context.Context, db *sql.DB) (version int, err error) {
	started := time.Now()
	defer func() { logDuration("schema creation", fmt.Sprintf("reached v%d", version), started, err) }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin creating the schema: %w", err)
	}
	// A cancelled statement has already rolled the transaction back.
	rollback := func(err error) error {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			return errors.Join(err, fmt.Errorf("roll back creating the schema: %w", rollbackErr))
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, headSchemaSQL); err != nil {
		return 0, rollback(fmt.Errorf("create the schema: %w", err))
	}
	var head sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(version) FROM migration_versions`).Scan(&head); err != nil {
		return 0, rollback(fmt.Errorf("read the created schema's version: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit the schema: %w", err)
	}
	return int(head.Int64), nil
}

// WriteDatabaseThrough creates a database file at path, migrated by the
// chain through version, and leaves it closed. It is for a fixture that
// needs a database with migrations pending: an open of a new database
// creates the latest schema without running them. path must not exist.
func WriteDatabaseThrough(ctx context.Context, path string, version int) (err error) {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("store: %s already exists", path)
	}
	db, err := sql.Open("sqlite", poolDSN(path, writerConnPragmas))
	if err != nil {
		return fmt.Errorf("store: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("store: close %s: %w", path, closeErr))
		}
	}()
	if err := configureDatabase(db, writerConnPragmas); err != nil {
		return err
	}
	if err := ensureMigrationTable(db); err != nil {
		return err
	}
	for _, m := range migrations {
		if m.Version > version {
			break
		}
		if m.Rebuild {
			err = applyRebuildMigrationSteps(ctx, db, m, nil)
		} else {
			err = applyMigrationContext(ctx, db, m)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
