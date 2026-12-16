package store

import (
	"slices"
	"testing"
)

// v196 adds thread_drafts.next_session, which stages nothing on an
// existing draft, holds only JSON, and adds or drops no other object.
func TestDraftNextSessionMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, draftNextSessionMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'claude', '', '/p', 1, 1)`)
	mustExec(t, db, `INSERT INTO thread_drafts (thread_id, content, updated_at, has_content) VALUES ('t', 'kept', 1, 1)`)
	beforeObjects := snapshotSchemaObjectNames(t, db)

	if err := applyMigration(db, migrationByVersion(t, draftNextSessionMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", draftNextSessionMigrationVersion, err)
	}
	if got := snapshotSchemaObjectNames(t, db); !slices.Equal(got, beforeObjects) {
		t.Fatalf("v196 objects = %v, want the same names as before (%v)", got, beforeObjects)
	}
	if n := countRowsDB(t, db, `SELECT count(*) FROM thread_drafts WHERE thread_id = 't' AND content = 'kept' AND next_session IS NULL`); n != 1 {
		t.Fatalf("the existing draft after v196: %d rows kept with nothing staged, want 1", n)
	}
	if _, err := db.Exec(`UPDATE thread_drafts SET next_session = 'not json' WHERE thread_id = 't'`); err == nil {
		t.Error("v196 stores a next session that is not JSON")
	}
	mustExec(t, db, `UPDATE thread_drafts SET next_session = '{"kind":"different"}' WHERE thread_id = 't'`)
}
