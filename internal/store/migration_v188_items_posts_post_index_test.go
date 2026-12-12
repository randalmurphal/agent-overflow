package store

import (
	"slices"
	"testing"
)

// v188 adds idx_items_posts_post and changes nothing else: every other
// schema object and every row stay, and the index holds exactly the posts
// the table held before it.
func TestItemsPostsPostIndexMigrationIndexesThePosts(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, itemsPostsPostIndexMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'claude', '/p', 1, 1)`)
	for i, row := range []migrationRow{
		{id: "ask", kind: "user_text", role: "user", summary: "the ask"},
		{id: "prose", kind: "assistant_text", summary: "thinking aloud"},
		{id: "post", kind: "assistant_text", summary: "the post"},
	} {
		row.item, row.created = i, int64(i+1)
		if err := insertMigrationRow(db, "t", row); err != nil {
			t.Fatalf("seed %s: %v", row.id, err)
		}
	}
	mustExec(t, db, `UPDATE items SET posts = 1 WHERE thread_id = 't' AND id = 'prose'`)
	mustExec(t, db, `UPDATE items SET posts = 2 WHERE thread_id = 't' AND id = 'post'`)
	beforeObjects := snapshotSchemaObjectNames(t, db)
	rowsSQL := `SELECT group_concat(id || ':' || posts || ':' || rev, ',') FROM (SELECT * FROM items ORDER BY item_index)`
	var beforeRows string
	if err := db.QueryRow(rowsSQL).Scan(&beforeRows); err != nil {
		t.Fatal(err)
	}

	if err := applyMigration(db, migrationByVersion(t, itemsPostsPostIndexMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", itemsPostsPostIndexMigrationVersion, err)
	}

	after := snapshotSchemaObjectNames(t, db)
	if want := slices.Sorted(slices.Values(append(slices.Clone(beforeObjects), "index:idx_items_posts_post"))); !slices.Equal(slices.Sorted(slices.Values(after)), want) {
		t.Fatalf("schema objects after v188 = %v, want %v", after, want)
	}
	var afterRows string
	if err := db.QueryRow(rowsSQL).Scan(&afterRows); err != nil {
		t.Fatal(err)
	}
	if afterRows != beforeRows {
		t.Fatalf("rows changed across v188:\nbefore=%s\nafter =%s", beforeRows, afterRows)
	}
	indexed := queryStrings(t, db, `SELECT id FROM items INDEXED BY idx_items_posts_post WHERE posts = 2 ORDER BY id`)
	if !slices.Equal(indexed, []string{"post"}) {
		t.Fatalf("the index holds %q, want the post alone", indexed)
	}
}
