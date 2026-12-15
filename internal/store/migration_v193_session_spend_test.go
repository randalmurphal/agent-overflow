package store

import (
	"slices"
	"testing"
)

// v193 adds session_seq to the settled and the pending usage rows and to
// usage_records, keeps every row with stamp 0, gives every closed session
// no figure, and adds or drops no other object.
func TestSessionSpendMigration(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, sessionSpendMigrationVersion-1)
	mustExec(t, db, `INSERT INTO usage_ledger (created_at, thread_id, turn_id, provider, model, output_tokens, cost_usd, cost_source)
		VALUES (1, 'T', 'T:0', 'codex', 'm', 1, 2, 'wire')`)
	mustExec(t, db, `INSERT INTO usage_pending (thread_id, scope, segment, model, created_at, turn_id, provider,
		input_tokens, output_tokens, cache_read_input_tokens, cache_creation_input_tokens, reasoning_output_tokens)
		VALUES ('T', 's', 'g', 'm', 1, 'T:1', 'codex', 0, 3, 0, 0, 0)`)
	beforeObjects := snapshotSchemaObjectNames(t, db)

	if err := applyMigration(db, migrationByVersion(t, sessionSpendMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", sessionSpendMigrationVersion, err)
	}
	if got := snapshotSchemaObjectNames(t, db); !slices.Equal(got, beforeObjects) {
		t.Fatalf("v193 objects = %v, want the same names as before (%v)", got, beforeObjects)
	}
	if n := countRowsDB(t, db, `SELECT count(*) FROM pragma_table_info('thread_sessions')
		WHERE "notnull" = 1 AND ((name = 'cost_usd_micros' AND dflt_value = '0') OR (name = 'cost_source' AND dflt_value = ''''''))`); n != 2 {
		t.Fatalf("thread_sessions has %d of its two figure columns, want both, not null, with no figure by default", n)
	}
	if n := countRowsDB(t, db, `SELECT count(*) FROM usage_records WHERE thread_id = 'T' AND session_seq = 0`); n != 2 {
		t.Fatalf("usage_records holds %d rows stamped 0, want the settled and the pending row", n)
	}
	mustExec(t, db, `INSERT INTO usage_ledger (created_at, thread_id, turn_id, provider, model, session_seq) VALUES (1, 'T', 'T:4', 'codex', 'm', 1)`)
	mustExec(t, db, `INSERT INTO usage_pending (thread_id, scope, segment, model, created_at, turn_id, provider,
		input_tokens, output_tokens, cache_read_input_tokens, cache_creation_input_tokens, reasoning_output_tokens, session_seq)
		VALUES ('T', 's', 'g5', 'm', 1, 'T:5', 'codex', 0, 3, 0, 0, 0, 1)`)
	if n := countRowsDB(t, db, `SELECT count(*) FROM usage_records WHERE session_seq = 1`); n != 2 {
		t.Fatalf("usage_records reads %d rows stamped 1, want the settled and the pending one", n)
	}
}
