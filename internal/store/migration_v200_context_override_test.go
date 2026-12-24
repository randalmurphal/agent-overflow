package store

import (
	"testing"

	"agent-overflow/internal/provider/contextpolicy"
)

func TestMigrationContextOverride(t *testing.T) {
	db := migrateThrough(t, 199)
	mustExec(t, db, `INSERT INTO chat_model_profiles (provider,model,context_window,updated_at) VALUES ('codex','gpt-6.3-astra',1000000,1),('codex','gpt-6.2-astra',272000,2)`)
	if err := applyMigration(db, migrationByVersion(t, 200)); err != nil {
		t.Fatal(err)
	}
	if countRowsDB(t, db, `SELECT COUNT(*) FROM pragma_table_info('threads') WHERE name='context_override' AND "notnull"=1`) != 1 {
		t.Fatal("missing context_override")
	}
	var data string
	if err := db.QueryRow("select value from ui_state where key='contextPreferences'").Scan(&data); err != nil || data != `{"codex/gpt-6.3-astra":{"window":"max"}}` {
		t.Fatalf("migrated choices %s, %v", data, err)
	}
	s := newTestStore(t)
	th := makeThread("context", "codex")
	th.ProjectID = newTestProject(t, s, "ctx", t.TempDir()).ID
	if err := s.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	for _, p := range []contextpolicy.Preference{{Window: "max"}, {}, {Compact: "tokens", Threshold: 100000}} {
		if _, _, err := s.UpdateContextOverride(th, p, 272000); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetThread(th.ID)
		if err != nil || got.ContextOverride != p {
			t.Fatalf("saved %+v, read %+v, %v", p, got.ContextOverride, err)
		}
	}
}

func TestMigrationContextOverridePreservesExistingThreads(t *testing.T) {
	db := migrateThrough(t, 199)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO chat_model_profiles(provider,model,context_window,auto_compact_standard_percent,updated_at)
 VALUES ('claude','claude-opus-5',200000,35,1),('codex','gpt-6.3-astra',1000000,70,1)`)
	mustExec(t, db, `INSERT INTO threads(id,project_id,title,provider,model,workspace_path,context_window,session_ref,created_at,updated_at)
 VALUES ('large','p','large','claude','claude-opus-5[1m]','/p',1000000,'a',1,1),
 ('small','p','small','codex','gpt-6.3-astra','/p',272000,'b',1,1),
 ('old','p','old','codex','gpt-5.4','/p',1000000,'c',1,1),
 ('draft','p','draft','codex','unknown','/p',1000000,'',1,1)`)
	if err := applyMigration(db, migrationByVersion(t, 200)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"large": `{"window":"tokens","size":1000000}`, "small": `{"window":"base"}`, "old": `{"window":"max"}`, "draft": ""} {
		var got string
		if err := db.QueryRow("SELECT context_override FROM threads WHERE id=?", id).Scan(&got); err != nil || got != want {
			t.Errorf("%s: got %s, want %s: %v", id, got, want, err)
		}
	}
	if countRowsDB(t, db, `SELECT count(*) FROM ui_state WHERE key='contextPreferences' AND value LIKE '%compact%'`) != 0 {
		t.Fatal("promoted a thread threshold to a model override")
	}
}
