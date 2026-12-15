package store

import (
	"slices"
	"testing"
)

// v192 adds the three boundary-turn triggers and writes no row: a closed
// session's boundary turn then takes a system row and refuses a user or
// assistant row, a row moved into it, and a turns row, while other turns
// and threads with no closed session take any row.
func TestBoundaryTurnMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, boundaryTurnMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	for _, id := range []string{"switched", "plain"} {
		mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
			VALUES (?, 'p', 'T', 'codex', '', '/p', 1, 1)`, id)
	}
	item := `INSERT INTO items (id, thread_id, turn_index, item_index, kind, role, status, summary, meta, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'completed', '', '{}', 1, 1)`
	mustExec(t, db, item, "u0", "switched", 0, 0, "user_text", "user")
	mustExec(t, db, `INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id)
		VALUES ('switched', 0, 'claude', '', 'ref', 2, 1, 'divider')`)
	beforeObjects := snapshotSchemaObjectNames(t, db)

	if err := applyMigration(db, migrationByVersion(t, boundaryTurnMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", boundaryTurnMigrationVersion, err)
	}
	added := slices.DeleteFunc(snapshotSchemaObjectNames(t, db), func(name string) bool { return slices.Contains(beforeObjects, name) })
	want := []string{"trigger:trg_items_boundary_turn_insert", "trigger:trg_items_boundary_turn_update",
		"trigger:trg_turns_boundary_turn_insert"}
	slices.Sort(added)
	if !slices.Equal(added, want) {
		t.Fatalf("v192 added %v, want %v", added, want)
	}

	mustExec(t, db, item, "divider", "switched", 1, 0, "notification", "system")
	for _, bad := range []struct{ id, kind, role string }{{"user", "user_text", "user"}, {"reply", "assistant_text", "assistant"}} {
		if _, err := db.Exec(item, bad.id, "switched", 1, 1, bad.kind, bad.role); err == nil {
			t.Errorf("v192 took a %s row in the boundary turn", bad.role)
		}
	}
	if _, err := db.Exec(`UPDATE items SET turn_index = 1, item_index = 5 WHERE id = 'u0'`); err == nil {
		t.Error("v192 took a user row moved into the boundary turn")
	}
	turn := `INSERT INTO turns (turn_id, thread_id, turn_index, started_at) VALUES (?, ?, ?, 1)`
	if _, err := db.Exec(turn, "switched:1", "switched", 1); err == nil {
		t.Error("v192 took a turns row at the boundary turn")
	}
	mustExec(t, db, turn, "switched:2", "switched", 2)
	mustExec(t, db, item, "u2", "switched", 2, 0, "user_text", "user")
	mustExec(t, db, item, "plain-u1", "plain", 1, 0, "user_text", "user")
	mustExec(t, db, turn, "plain:1", "plain", 1)
}
