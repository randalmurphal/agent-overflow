package store

import "testing"

// v194 admits a session row in items, keeps every row it had, and still
// refuses a kind no version admits.
func TestSessionItemKindMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, sessionItemKindMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'claude', '', '/p', 1, 1)`)
	item := `INSERT INTO items (id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at)
		VALUES (?, 't', ?, 0, ?, 'system', 'completed', '', '{}', 1, 1)`
	mustExec(t, db, item, "kept", 0, "notification")
	if _, err := db.Exec(item, "early", 1, ItemKindSession); err == nil {
		t.Fatal("a session row landed before v194")
	}

	if err := applyMigration(db, migrationByVersion(t, sessionItemKindMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", sessionItemKindMigrationVersion, err)
	}
	mustExec(t, db, item, "boundary", 1, ItemKindSession)
	if _, err := db.Exec(item, "bad", 2, "sessions"); err == nil {
		t.Error("v194 admits a kind no version names")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM items WHERE thread_id = 't'`).Scan(&n); err != nil || n != 2 {
		t.Errorf("items after v194 = %d, %v; want the kept row and the session row", n, err)
	}
}
