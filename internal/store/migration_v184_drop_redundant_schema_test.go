package store

import (
	"regexp"
	"slices"
	"testing"
)

// v184 removes the redundant indexes, the retired snapshot tables and the
// dead project columns, and keeps every live project value, the
// constraints the dropped indexes duplicated, and the project cascade.
func TestMigrationV184DropsRedundantSchema(t *testing.T) {
	db := migrateThrough(t, redundantSchemaDropMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects(id, path, name, slug, color, sort_position, created_at, updated_at,
		archived, identity_error, repository_id, identity_source, workflow_queue_paused, workflow_concurrency)
		VALUES ('p', '/p', 'P', 'p-slug', 'blue', 3, 1, 2, 0, 'err', 'repo-1', 'src', 1, 4)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, workspace_path, model, created_at, updated_at, archived, mode)
		VALUES ('t', 'p', 'T', 'claude', '/p', '', 1, 1, 0, 'chat')`)
	mustExec(t, db, `INSERT INTO thread_groups (id, project_id, name, created_at, updated_at) VALUES ('g', 'p', 'G', 1, 1)`)
	mustExec(t, db, `INSERT INTO turns (turn_id, thread_id, turn_index, started_at) VALUES ('u0', 't', 0, 1), ('u1', 't', 1, 2)`)

	migrateFromThrough(t, db, redundantSchemaDropMigrationVersion-1, redundantSchemaDropMigrationVersion)

	dropped := []string{
		"idx_import_history_items_timeline", "turns_thread_index", "idx_proposed_plans_thread_version", "idx_thread_groups_project",
		"payload_snapshot_refs", "payload_snapshot_chunks", "payload_snapshot_edits", "payload_snapshots",
		"idx_payload_snapshots_source", "idx_payload_snapshots_import", "idx_payload_snapshot_refs_snapshot",
	}
	for _, name := range queryStrings(t, db, `SELECT name FROM sqlite_master`) {
		if slices.Contains(dropped, name) {
			t.Errorf("%s survived v184", name)
		}
	}
	for _, def := range queryStrings(t, db, `SELECT sql FROM sqlite_master WHERE sql IS NOT NULL`) {
		for _, name := range append(slices.Clone(dropped), "workflow_queue_paused", "workflow_concurrency", "remote_url", "root_commit") {
			if regexp.MustCompile(`\b` + name + `\b`).MatchString(def) {
				t.Errorf("schema still names %s:\n%s", name, def)
			}
		}
	}

	columns := queryStrings(t, db, `SELECT name FROM pragma_table_info('projects') ORDER BY name`)
	want := []string{
		"archived", "color", "created_at", "id", "identity_error", "identity_source", "name", "path",
		"repository_id", "slug", "sort_position", "updated_at", "worktree_setup",
	}
	if !slices.Equal(columns, want) {
		t.Fatalf("projects columns = %v, want %v", columns, want)
	}
	var (
		path, name, slug, color, identityError, repositoryID, identitySource string
		sortPosition, createdAt, updatedAt, archived                         int
	)
	if err := db.QueryRow(`SELECT path, name, slug, color, sort_position, created_at, updated_at, archived,
		identity_error, repository_id, identity_source FROM projects WHERE id = 'p'`).Scan(
		&path, &name, &slug, &color, &sortPosition, &createdAt, &updatedAt, &archived,
		&identityError, &repositoryID, &identitySource); err != nil {
		t.Fatal(err)
	}
	if path != "/p" || name != "P" || slug != "p-slug" || color != "blue" || sortPosition != 3 || createdAt != 1 ||
		updatedAt != 2 || archived != 0 || identityError != "err" || repositoryID != "repo-1" || identitySource != "src" {
		t.Fatalf("project values changed: %s %s %s %s %d %d %d %d %s %s %s", path, name, slug, color,
			sortPosition, createdAt, updatedAt, archived, identityError, repositoryID, identitySource)
	}
	if _, err := db.Exec(`INSERT INTO projects(id, path, name, slug, created_at, updated_at) VALUES ('p2', '/p', 'P2', 'p2', 1, 1)`); err == nil {
		t.Error("projects.path is no longer unique")
	}

	if _, err := db.Exec(`INSERT INTO turns (turn_id, thread_id, turn_index, started_at) VALUES ('dup', 't', 1, 3)`); err == nil {
		t.Error("UNIQUE(thread_id, turn_index) no longer holds")
	}
	if _, err := db.Exec(`INSERT INTO thread_groups (id, project_id, name, created_at, updated_at) VALUES ('g2', 'p', 'G', 1, 1)`); err == nil {
		t.Error("a project's group names are no longer unique")
	}
	if rows := queryStrings(t, db, `SELECT "table" FROM pragma_foreign_key_check`); len(rows) != 0 {
		t.Fatalf("foreign key violations after v184: %v", rows)
	}

	mustExec(t, db, `DELETE FROM projects WHERE id = 'p'`)
	var left int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM threads) + (SELECT COUNT(*) FROM thread_groups) + (SELECT COUNT(*) FROM turns)`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("deleting the project left %d thread, group or turn rows", left)
	}
}
