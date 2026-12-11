package store

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
)

func tableDDL(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl); err != nil {
		t.Fatalf("read the %s DDL: %v", table, err)
	}
	return ddl
}

// v185 admits 'persistent' and nothing else new, in place: each DDL is
// v184's with one effort added, the rows and every schema object are
// intact, and an effort outside the set is still refused.
func TestPersistentEffortMigrationWidensTheEffortChecks(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, persistentEffortMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, model, workspace_path, reasoning_effort, created_at, updated_at)
		VALUES ('t-codex', 'p', 'Codex', 'codex', 'gpt-6.2-astra', '/p', 'ultra', 1, 1),
		       ('t-claude', 'p', 'Claude', 'claude', 'claude-opus-5-5', '/p', 'max', 1, 1)`)
	mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, model, workspace_path, forked_from_thread_id, created_at, updated_at)
		VALUES ('t-fork', 'p', 'Fork', 'codex', 'gpt-6.2-astra', '/p', 't-codex', 2, 2)`)
	mustExec(t, db, `INSERT INTO chat_model_profiles (provider, model, reasoning_effort, updated_at)
		VALUES ('codex', 'gpt-6.2-astra', 'ultra', 1)`)

	persistentThread := `INSERT INTO threads (id, project_id, title, provider, model, workspace_path, reasoning_effort, created_at, updated_at)
		VALUES ('t-persistent', 'p', 'Persistent', 'codex', 'gpt-6.3-astra', '/p', 'persistent', 3, 3)`
	persistentProfile := `INSERT INTO chat_model_profiles (provider, model, reasoning_effort, updated_at)
		VALUES ('codex', 'gpt-6.3-astra', 'persistent', 3)`
	for _, insert := range []string{persistentThread, persistentProfile} {
		if _, err := db.Exec(insert); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("v184 took a persistent row: %v", err)
		}
	}
	tables := []string{"threads", "chat_model_profiles"}
	beforeObjects := snapshotSchemaObjectNames(t, db)
	beforeDDL := map[string]string{}
	beforeCols := map[string][]string{}
	for _, table := range tables {
		beforeDDL[table] = tableDDL(t, db, table)
		beforeCols[table] = tableColumnNames(t, db, table)
	}

	if err := applyMigration(db, migrationByVersion(t, persistentEffortMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", persistentEffortMigrationVersion, err)
	}

	for _, table := range tables {
		after := tableDDL(t, db, table)
		want, err := widenReasoningEffortCheckDDL(beforeDDL[table])
		if err != nil {
			t.Fatal(err)
		}
		if after != want || !strings.Contains(after, "'ultra','persistent'))") || strings.Count(after, "'persistent'") != 1 {
			t.Fatalf("%s DDL after v185:\n%s\nwant:\n%s", table, after, want)
		}
		if cols := tableColumnNames(t, db, table); !slices.Equal(cols, beforeCols[table]) {
			t.Fatalf("%s columns changed across v185:\nbefore=%v\nafter =%v", table, beforeCols[table], cols)
		}
	}
	if after := snapshotSchemaObjectNames(t, db); !slices.Equal(after, beforeObjects) {
		t.Fatalf("schema object inventory changed across v185:\nbefore=%v\nafter =%v", beforeObjects, after)
	}

	var codexEffort, claudeEffort, profileEffort, forkedFrom string
	if err := db.QueryRow(`SELECT
		(SELECT reasoning_effort FROM threads WHERE id = 't-codex'),
		(SELECT reasoning_effort FROM threads WHERE id = 't-claude'),
		(SELECT reasoning_effort FROM chat_model_profiles WHERE provider = 'codex' AND model = 'gpt-6.2-astra'),
		(SELECT forked_from_thread_id FROM threads WHERE id = 't-fork')`).Scan(&codexEffort, &claudeEffort, &profileEffort, &forkedFrom); err != nil {
		t.Fatalf("read the kept rows: %v", err)
	}
	if codexEffort != "ultra" || claudeEffort != "max" || profileEffort != "ultra" || forkedFrom != "t-codex" {
		t.Fatalf("kept rows = (%q, %q, %q, %q)", codexEffort, claudeEffort, profileEffort, forkedFrom)
	}

	mustExec(t, db, persistentThread)
	mustExec(t, db, persistentProfile)
	mustExec(t, db, `UPDATE threads SET reasoning_effort = 'persistent' WHERE id = 't-codex'`)
	mustExec(t, db, `UPDATE chat_model_profiles SET reasoning_effort = 'persistent' WHERE model = 'gpt-6.2-astra'`)
	for _, statement := range []string{
		`INSERT INTO threads (id, project_id, title, provider, workspace_path, reasoning_effort, created_at, updated_at)
			VALUES ('t-bogus', 'p', 'Bogus', 'codex', '/p', 'eternal', 4, 4)`,
		`UPDATE threads SET reasoning_effort = 'eternal' WHERE id = 't-claude'`,
		`INSERT INTO chat_model_profiles (provider, model, reasoning_effort, updated_at) VALUES ('codex', 'x', 'eternal', 4)`,
		`UPDATE chat_model_profiles SET reasoning_effort = 'eternal' WHERE model = 'gpt-6.3-astra'`,
	} {
		if _, err := db.Exec(statement); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("v185 took an effort it does not declare (%s): %v", statement, err)
		}
	}

	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q, %v", check, err)
	}
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	violation := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if violation {
		t.Fatal("foreign_key_check reports a violation after v185")
	}
}

func TestWidenReasoningEffortCheckDDLRefusesAnUnexpectedList(t *testing.T) {
	t.Parallel()
	good := "CREATE TABLE x (reasoning_effort TEXT CHECK(reasoning_effort IN ('none','minimal','low','medium','high','xhigh','max','ultra')))"
	if widened, err := widenReasoningEffortCheckDDL(good); err != nil || !strings.Contains(widened, "'max','ultra','persistent')))") {
		t.Fatalf("widen = %q, %v", widened, err)
	}
	for name, ddl := range map[string]string{
		"already persistent": strings.Replace(good, "'ultra'", "'ultra','persistent'", 1),
		"missing effort":     strings.Replace(good, "'minimal',", "", 1),
		"no check":           "CREATE TABLE x (reasoning_effort TEXT)",
		"two checks":         good + " CHECK(reasoning_effort IN ('x'))",
	} {
		if widened, err := widenReasoningEffortCheckDDL(ddl); err == nil {
			t.Errorf("%s: widened to %q", name, widened)
		}
	}
}
