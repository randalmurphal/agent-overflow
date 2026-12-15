package store

import (
	"slices"
	"strings"
	"testing"
)

// v191 replaces the two import-claim triggers and writes no row: an import
// that another thread's closed session already ran is refused, on insert
// and on update, with claude-tui folded onto claude as for a live ref.
// Existing claims stay, and a free ref imports as before.
func TestImportClaimsClosedSessionsMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, importClaimsClosedSessionsMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	for _, id := range []string{"ran", "before", "other"} {
		mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
			VALUES (?, 'p', 'T', 'codex', '', '/p', 1, 1)`, id)
	}
	mustExec(t, db, `INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id)
		VALUES ('ran', 0, 'codex', '', 'closed-ref', 2, 1, 'b0'), ('ran', 1, 'claude-tui', '', 'tui-ref', 4, 1, 'b1')`)
	claim := `INSERT INTO thread_import_state (thread_id, provider, source_path, source_session_id, imported_at) VALUES (?, ?, '', ?, 1)`
	// Before v191 nothing stops it, which is what the migration changes.
	mustExec(t, db, claim, "before", "codex", "closed-ref")
	beforeObjects := snapshotSchemaObjectNames(t, db)

	if err := applyMigration(db, migrationByVersion(t, importClaimsClosedSessionsMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", importClaimsClosedSessionsMigrationVersion, err)
	}
	if got := snapshotSchemaObjectNames(t, db); !slices.Equal(got, beforeObjects) {
		t.Fatalf("v191 objects = %v, want the same names as before (%v)", got, beforeObjects)
	}
	if n := countRowsDB(t, db, `SELECT count(*) FROM thread_import_state WHERE thread_id = 'before'`); n != 1 {
		t.Fatalf("v191 left %d of the existing claims, want 1", n)
	}
	// Only the closed session claims the ref from here on.
	mustExec(t, db, `DELETE FROM thread_import_state WHERE thread_id = 'before'`)

	refused := []struct{ provider, ref string }{{"codex", "closed-ref"}, {"claude", "tui-ref"}}
	for _, r := range refused {
		if _, err := db.Exec(claim, "other", r.provider, r.ref); err == nil || !strings.Contains(err.Error(), "already claimed") {
			t.Errorf("import of %s %s: %v", r.provider, r.ref, err)
		}
	}
	mustExec(t, db, claim, "other", "codex", "free-ref")
	for _, r := range refused {
		if _, err := db.Exec(`UPDATE thread_import_state SET provider = ?, source_session_id = ? WHERE thread_id = 'other'`, r.provider, r.ref); err == nil || !strings.Contains(err.Error(), "already claimed") {
			t.Errorf("a claim moved onto %s %s: %v", r.provider, r.ref, err)
		}
	}
}
