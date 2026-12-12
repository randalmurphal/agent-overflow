package store

import (
	"encoding/json"
	"testing"
)

// v186 adds work_items.model_overrides in place: an existing run reads it
// empty, a JSON object is admitted, and text that is not JSON is refused.
func TestMigrationV186AddsWorkItemModelOverrides(t *testing.T) {
	db := migrateThrough(t, workflowModelOverridesMigrationVersion-1)
	mustExec(t, db, `INSERT INTO work_items (id, project_id, goal, workflow_id, workflow_scope, state, source, created_at)
		VALUES ('before', 'p', 'g', 'w', 'project', 'running', 'manual', 1)`)

	migrateFromThrough(t, db, workflowModelOverridesMigrationVersion-1, workflowModelOverridesMigrationVersion)

	var overrides string
	if err := db.QueryRow(`SELECT model_overrides FROM work_items WHERE id = 'before'`).Scan(&overrides); err != nil {
		t.Fatal(err)
	}
	if overrides != "" {
		t.Fatalf("existing run model_overrides = %q, want empty", overrides)
	}
	mustExec(t, db, `UPDATE work_items SET model_overrides = '{"plan":{"provider":"codex","model":"gpt-6.3-astra"}}' WHERE id = 'before'`)
	if _, err := db.Exec(`UPDATE work_items SET model_overrides = 'not json' WHERE id = 'before'`); err == nil {
		t.Fatal("model_overrides admitted text that is not JSON")
	}
}

// A run's model overrides survive the create and every read of the row.
func TestWorkItemModelOverridesRoundTrip(t *testing.T) {
	s := newTestStore(t)
	item := testWorkItem("overridden", defaultTestProjectID, "running", 1)
	item.Computer = "0b9a8f43-5e2f-4f53-9f43-3a0e0c3c8a11"
	item.ModelOverrides = json.RawMessage(`{"plan":{"provider":"codex","model":"gpt-6.3-astra","effort":"high"}}`)
	if err := s.CreateWorkItem(item); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetWorkItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.ModelOverrides) != string(item.ModelOverrides) || got.Computer != item.Computer {
		t.Fatalf("read back overrides=%s computer=%q, want %s %q", got.ModelOverrides, got.Computer, item.ModelOverrides, item.Computer)
	}
	plain := testWorkItem("plain", defaultTestProjectID, "running", 2)
	if err := s.CreateWorkItem(plain); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetWorkItem(plain.ID); err != nil || len(got.ModelOverrides) != 0 {
		t.Fatalf("plain run overrides=%q err=%v, want none", got.ModelOverrides, err)
	}
}
