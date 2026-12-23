package store

import (
	"slices"
	"testing"
)

// v199 adds idx_thread_requests_open_send and changes nothing else, and the
// index holds the open sends that track no run, to a thread already named,
// and no other request.
func TestOpenSendIndexMigrationIndexesTheOpenSends(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, openSendIndexMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, workspace_path, created_at, updated_at)
		VALUES ('t', 'p', 'T', 'claude', '/p', 1, 1)`)
	for _, row := range []struct {
		token, kind, target, state string
		lineage                    int
		settled, run               any
	}{
		{"second", "send", "peer", "running", 0, nil, nil},
		{"first", "send", "peer", "running", 0, nil, nil},
		{"settled", "send", "peer", "finished", 0, 5, nil},
		{"tracked", "send", "peer", "running", 0, nil, "tracked"},
		{"unnamed", "send", "", "unconfirmed", 0, nil, nil},
		{"ask", "ask", "peer", "running", 0, nil, nil},
		{"spawn", "spawn", "peer", "running", 0, nil, nil},
		{"lineage", "send", "peer", "running", 1, nil, nil},
	} {
		mustExec(t, db, `INSERT INTO thread_requests (token, caller_thread_id, kind, target_thread_id, state, lineage_only, settled_at, run_token, created_at, updated_at)
			VALUES (?, 't', ?, ?, ?, ?, ?, ?, 1, 1)`, row.token, row.kind, row.target, row.state, row.lineage, row.settled, row.run)
	}
	beforeObjects := snapshotSchemaObjectNames(t, db)
	before := countRowsDB(t, db, `SELECT count(*) FROM thread_requests`)

	if err := applyMigration(db, migrationByVersion(t, openSendIndexMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", openSendIndexMigrationVersion, err)
	}

	want := slices.Sorted(slices.Values(append(slices.Clone(beforeObjects), "index:idx_thread_requests_open_send")))
	if after := slices.Sorted(slices.Values(snapshotSchemaObjectNames(t, db))); !slices.Equal(after, want) {
		t.Fatalf("schema objects after v199 = %v, want %v", after, want)
	}
	if after := countRowsDB(t, db, `SELECT count(*) FROM thread_requests`); after != before {
		t.Fatalf("v199 left %d requests of %d", after, before)
	}
	indexed := queryStrings(t, db, `SELECT r.token FROM thread_requests r INDEXED BY idx_thread_requests_open_send
		WHERE r.caller_thread_id = 't' AND r.target_computer_id = '' AND r.target_thread_id = 'peer' AND `+openSendSQL("r")+` ORDER BY r.created_at, r.token`)
	if !slices.Equal(indexed, []string{"first", "second"}) {
		t.Fatalf("the index holds %q, want the two open sends", indexed)
	}
}
