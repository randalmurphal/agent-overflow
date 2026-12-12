package store

import (
	"slices"
	"strings"
	"testing"
)

// v187 adds items.posts in place: every existing row is PostsNone, the
// column takes 0, 1 and 2 and refuses NULL, the table keeps its
// rows and every other column, and the item revision trigger and the
// shown-history guard are reinstalled with posts and otherwise unchanged.
func TestItemsPostsMigrationAddsTheColumn(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, itemsPostsMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'claude', '/p', 1, 1)`)
	for i, row := range []migrationRow{
		{id: "ask", kind: "user_text", role: "user", summary: "the ask"},
		{id: "answer", kind: "assistant_text", summary: "the answer", meta: `{"posts":true}`},
		{id: "child", kind: "tool_call", tool: "Bash", parent: "answer"},
	} {
		row.item, row.created = i, int64(i+1)
		if err := insertMigrationRow(db, "t", row); err != nil {
			t.Fatalf("seed %s: %v", row.id, err)
		}
	}
	beforeCols := tableColumnNames(t, db, "items")
	beforeObjects := snapshotSchemaObjectNames(t, db)
	beforeRevUpdate := readTriggerSQL(t, db, "trg_items_rev_update")
	beforeShownUpdate := readTriggerSQL(t, db, "trg_items_shown_update")
	var beforeRows string
	rowsSQL := `SELECT group_concat(id || ':' || kind || ':' || meta || ':' || rev, ',') FROM (SELECT * FROM items ORDER BY item_index)`
	if err := db.QueryRow(rowsSQL).Scan(&beforeRows); err != nil {
		t.Fatal(err)
	}

	if err := applyMigration(db, migrationByVersion(t, itemsPostsMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", itemsPostsMigrationVersion, err)
	}

	if cols := tableColumnNames(t, db, "items"); !slices.Equal(cols, append(slices.Clip(beforeCols), "posts")) {
		t.Fatalf("items columns after v187 = %v, want %v and posts", cols, beforeCols)
	}
	if after := snapshotSchemaObjectNames(t, db); !slices.Equal(after, beforeObjects) {
		t.Fatalf("schema object inventory changed across v187:\nbefore=%v\nafter =%v", beforeObjects, after)
	}
	var afterRows string
	if err := db.QueryRow(rowsSQL).Scan(&afterRows); err != nil {
		t.Fatal(err)
	}
	if afterRows != beforeRows {
		t.Fatalf("rows changed across v187:\nbefore=%s\nafter =%s", beforeRows, afterRows)
	}
	var marked int
	if err := db.QueryRow(`SELECT COUNT(*) FROM items WHERE posts <> 0`).Scan(&marked); err != nil || marked != 0 {
		t.Fatalf("rows with posts after v187 = %d, %v; want none", marked, err)
	}

	// The triggers are the latest the store installs, and each is the
	// trigger it replaced with posts added and nothing else changed.
	revUpdate, shownUpdate := readTriggerSQL(t, db, "trg_items_rev_update"), readTriggerSQL(t, db, "trg_items_shown_update")
	if !strings.Contains(normalizeSQLText(historyRevTriggersSQL), normalizeSQLText(revUpdate)) {
		t.Errorf("trg_items_rev_update is not the trigger the store installs:\n%s", revUpdate)
	}
	if !strings.Contains(normalizeSQLText(forkTriggersSQL), normalizeSQLText(shownUpdate)) {
		t.Errorf("trg_items_shown_update is not the trigger the store installs:\n%s", shownUpdate)
	}
	if want := strings.Replace(beforeRevUpdate, "input_payload_id ON items", "input_payload_id, posts ON items", 1); revUpdate != want {
		t.Errorf("trg_items_rev_update changed beyond posts:\n got %s\nwant %s", revUpdate, want)
	}
	want := strings.Replace(beforeShownUpdate, "created_at, updated_at ON items", "created_at, updated_at, posts ON items", 1)
	want = strings.Replace(want, "OR OLD.updated_at IS NOT NEW.updated_at)", "OR OLD.updated_at IS NOT NEW.updated_at\n      OR OLD.posts IS NOT NEW.posts)", 1)
	if shownUpdate != want {
		t.Errorf("trg_items_shown_update changed beyond posts:\n got %s\nwant %s", shownUpdate, want)
	}

	for posts := range 3 {
		mustExec(t, db, `UPDATE items SET posts = ? WHERE thread_id = 't' AND id = 'answer'`, posts)
	}
	if _, err := db.Exec(`UPDATE items SET posts = NULL WHERE thread_id = 't' AND id = 'answer'`); err == nil {
		t.Error("v187 took a NULL posts")
	}
	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q, %v", check, err)
	}
}
