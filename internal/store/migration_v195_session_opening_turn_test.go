package store

import (
	"slices"
	"testing"
)

// v195 adds thread_sessions.opening_turn, NULL on an existing session,
// held at or past the session's end, and adds or drops no other object.
func TestSessionOpeningTurnMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, sessionOpeningTurnMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'codex', '', '/p', 1, 1)`)
	mustExec(t, db, `INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id)
		VALUES ('t', 0, 'claude', 'm', 'r', 3, 1, 'b')`)
	beforeObjects := snapshotSchemaObjectNames(t, db)

	if err := applyMigration(db, migrationByVersion(t, sessionOpeningTurnMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", sessionOpeningTurnMigrationVersion, err)
	}
	if got := snapshotSchemaObjectNames(t, db); !slices.Equal(got, beforeObjects) {
		t.Fatalf("v195 objects = %v, want the same names as before (%v)", got, beforeObjects)
	}
	if n := countRowsDB(t, db, `SELECT count(*) FROM thread_sessions WHERE thread_id = 't' AND opening_turn IS NULL`); n != 1 {
		t.Fatalf("the existing session after v195: %d rows with no opening taken, want 1", n)
	}
	if _, err := db.Exec(`UPDATE thread_sessions SET opening_turn = 2 WHERE thread_id = 't'`); err == nil {
		t.Error("v195 stores an opening turn before the session's end")
	}
	mustExec(t, db, `UPDATE thread_sessions SET opening_turn = 3 WHERE thread_id = 't'`)
}
