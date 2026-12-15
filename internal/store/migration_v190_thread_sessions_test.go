package store

import (
	"slices"
	"testing"
)

// v190 adds only the empty thread_sessions table: every thread keeps its
// row and has one session, the live one. The table refuses a session with
// no provider, no turn or no boundary row, and goes with its thread.
func TestThreadSessionsMigrationCreatesTheTable(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, threadSessionsMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'claude', 'ref', '/p', 1, 1)`)
	beforeObjects := snapshotSchemaObjectNames(t, db)

	if err := applyMigration(db, migrationByVersion(t, threadSessionsMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", threadSessionsMigrationVersion, err)
	}

	want := []string{"thread_id", "seq", "provider", "model", "session_ref", "end_turn", "ended_at", "boundary_item_id"}
	if cols := tableColumnNames(t, db, "thread_sessions"); !slices.Equal(cols, want) {
		t.Fatalf("thread_sessions columns = %v, want %v", cols, want)
	}
	added := slices.DeleteFunc(snapshotSchemaObjectNames(t, db), func(name string) bool { return slices.Contains(beforeObjects, name) })
	if !slices.Equal(added, []string{"table:thread_sessions"}) {
		t.Fatalf("v190 added %v, want only the table", added)
	}
	var provider, ref string
	if err := db.QueryRow(`SELECT provider, session_ref FROM threads WHERE id = 't'`).Scan(&provider, &ref); err != nil || provider != "claude" || ref != "ref" {
		t.Fatalf("thread after v190 = %s %s %v", provider, ref, err)
	}

	mustExec(t, db, `PRAGMA foreign_keys = ON`)
	insert := `INSERT INTO thread_sessions (thread_id, seq, provider, model, session_ref, end_turn, ended_at, boundary_item_id) VALUES (?, ?, ?, '', '', ?, 1, ?)`
	for _, bad := range []struct {
		name     string
		thread   string
		seq      int
		provider string
		end      int
		boundary string
	}{
		{"no thread", "gone", 0, "claude", 1, "b"},
		{"negative seq", "t", -1, "claude", 1, "b"},
		{"no provider", "t", 0, " ", 1, "b"},
		{"no turn", "t", 0, "claude", 0, "b"},
		{"no boundary", "t", 0, "claude", 1, ""},
	} {
		if _, err := db.Exec(insert, bad.thread, bad.seq, bad.provider, bad.end, bad.boundary); err == nil {
			t.Errorf("v190 took a session with %s", bad.name)
		}
	}
	mustExec(t, db, insert, "t", 0, "claude", 1, "b")
	if _, err := db.Exec(insert, "t", 0, "codex", 2, "c"); err == nil {
		t.Error("v190 took two sessions with one seq")
	}
	mustExec(t, db, `DELETE FROM threads WHERE id = 't'`)
	if n := countRowsDB(t, db, `SELECT count(*) FROM thread_sessions`); n != 0 {
		t.Errorf("a deleted thread left %d sessions", n)
	}
}
