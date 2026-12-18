package store

import "testing"

func TestFlushRecoveryMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, 196)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, session_ref, workspace_path, created_at, updated_at)
 VALUES ('t', 'p', 'T', 'claude', '', '/p', 1, 1)`)
	mustExec(t, db, `INSERT INTO thread_drafts (thread_id, content, updated_at, has_content) VALUES ('t', 'draft', 1, 1)`)
	mustExec(t, db, `INSERT INTO flush_queue_items (id,thread_id,message,enqueued_at) VALUES ('q','t','waiting',1)`)
	if err := applyMigration(db, migrationByVersion(t, 197)); err != nil {
		t.Fatal(err)
	}
	if countRowsDB(t, db, `SELECT count(*) FROM thread_drafts d JOIN flush_queue_items q USING(thread_id)
 WHERE d.content='draft' AND d.unconfirmed_send=0 AND q.message='waiting' AND q.dispatch_item_id=''`) != 1 {
		t.Fatal("migration changed waiting work")
	}
}
