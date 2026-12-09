package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// updateHeadSchema rewrites schema_head.sql instead of checking it.
var updateHeadSchema = os.Getenv("STORE_HEAD_SCHEMA_UPDATE") == "1"

// headSchemaFile is the generated file headSchemaSQL embeds.
const headSchemaFile = "schema_head.sql"

// headSchemaCreationTimes are the seeded columns whose value is the time
// the chain created the row, by table and column, with the expression the
// migration wrote it with. Every other seeded value is a literal.
var headSchemaCreationTimes = map[string]map[string]string{
	"thread_search_build": {"started_at": "CAST(strftime('%s','now') AS INTEGER) * 1000"},
}

// chainTemplate is a new database the whole chain migrated, opened as an
// open of a new database before createHeadSchema left it: the deferred
// watermark at the latest phase and the boot's checkpoint run.
var chainTemplate = newMigratedTemplate(buildChainImage, scratchReadConns)

func buildChainImage(ctx context.Context, dir string) ([]byte, error) {
	path := filepath.Join(dir, "chain.db")
	if err := WriteDatabaseThrough(ctx, path, migrations[len(migrations)-1].Version); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", poolDSN(path, writerConnPragmas))
	if err != nil {
		return nil, err
	}
	err = writeDeferredWatermark(db, latestDeferredVersion)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	s, err := NewWithOptions(path, Options{Context: ctx, scratch: true, readConns: scratchReadConns})
	if err != nil {
		return nil, err
	}
	return closeTemplateImage(s, path, nil)
}

// openChainDatabase opens a copy of chainTemplate.
func openChainDatabase(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chain.db")
	if err := chainTemplate.write(t.Context(), path); err != nil {
		t.Fatalf("write the chain's database: %v", err)
	}
	return openTestStore(t, path)
}

// openNewDatabase opens a database at a new path, recording the
// migrations the open reports.
func openNewDatabase(t *testing.T) (*Store, []MigrationStep) {
	t.Helper()
	var steps []MigrationStep
	s, err := NewWithOptions(filepath.Join(t.TempDir(), "new.db"), Options{OnMigration: func(step MigrationStep) {
		steps = append(steps, step)
	}})
	if err != nil {
		t.Fatalf("open a new database: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close the new database: %v", err)
		}
	})
	return s, steps
}

// schema_head.sql is generated from the chain. A migration added, or an
// unshipped one amended, fails here until the file is rewritten with
// STORE_HEAD_SCHEMA_UPDATE=1.
func TestHeadSchemaIsTheChainsOutput(t *testing.T) {
	t.Parallel()
	want := renderHeadSchema(t, openChainDatabase(t).db)
	if updateHeadSchema {
		if err := os.WriteFile(headSchemaFile, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(headSchemaFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s is not the schema the chain leaves; rerun with STORE_HEAD_SCHEMA_UPDATE=1", headSchemaFile)
	}
}

// A new database opens with what the whole chain leaves on one: the same
// schema objects in the same order, columns, indexes, foreign keys, rows,
// migration versions and file settings. Only the identity is its own.
func TestHeadSchemaBuildsTheChainsDatabase(t *testing.T) {
	t.Parallel()
	before := time.Now()
	fresh, steps := openNewDatabase(t)
	if len(steps) != 0 {
		t.Fatalf("a new database reported %d migrations, want none: %+v", len(steps), steps)
	}
	assertSameDatabase(t, openChainDatabase(t).db, fresh.db, before)
}

// A migration added after the head schema was generated is pending above
// its version, so a new database still ends where the chain does. Serial:
// it replaces headSchemaSQL.
func TestAMigrationAfterTheHeadSchemaRunsOnANewDatabase(t *testing.T) {
	previous := migrations[len(migrations)-2]
	path := filepath.Join(t.TempDir(), "previous.db")
	if err := WriteDatabaseThrough(t.Context(), path, previous.Version); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", poolDSN(path, writerConnPragmas))
	if err != nil {
		t.Fatal(err)
	}
	stale := renderHeadSchema(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	current := headSchemaSQL
	headSchemaSQL = stale
	t.Cleanup(func() { headSchemaSQL = current })

	before := time.Now()
	fresh, steps := openNewDatabase(t)
	latest := migrations[len(migrations)-1]
	if len(steps) != 1 || steps[0].Version != latest.Version || steps[0].Pending != 1 {
		t.Fatalf("migrations reported = %+v, want v%d alone", steps, latest.Version)
	}
	assertSameDatabase(t, openChainDatabase(t).db, fresh.db, before)
}

// renderHeadSchema is schema_head.sql for db, a database the chain
// migrated: each schema object in sqlite_master order, the rows the chain
// seeded right after their table's statement, and the migration versions.
// It leaves out what an open makes itself: SQLite's own objects, the
// shadow tables a virtual table creates, migration_versions'
// statement (ensureMigrationTable) and the identity row
// (ensureStoreIdentity).
func renderHeadSchema(t *testing.T, db *sql.DB) string {
	t.Helper()
	version, err := currentMigrationVersion(db)
	if err != nil {
		t.Fatal(err)
	}
	shadow := tablesOfType(t, db, "shadow")
	var out strings.Builder
	fmt.Fprintf(&out, "-- Code generated by TestHeadSchemaIsTheChainsOutput from migrations v1..v%d. DO NOT EDIT.\n", version)
	out.WriteString("-- Regenerate: STORE_HEAD_SCHEMA_UPDATE=1 make go-test GO_TEST_PKGS=./internal/store GO_TEST_FLAGS='-run TestHeadSchemaIsTheChainsOutput'\n")
	for _, object := range masterObjects(t, db) {
		if strings.HasPrefix(object.name, "sqlite_") || slices.Contains(shadow, object.name) || object.name == "migration_versions" {
			continue
		}
		fmt.Fprintf(&out, "\n%s;\n", object.sql)
		if object.kind == "table" && object.name != "store_meta" {
			writeSeedRows(t, db, &out, object.name)
		}
	}
	out.WriteString("\nINSERT INTO migration_versions (version, name) VALUES")
	rows, err := db.Query(`SELECT version, quote(name) FROM migration_versions ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			t.Errorf("close rows: %v", closeErr)
		}
	}()
	separator := "\n"
	for rows.Next() {
		var v int
		var name string
		if err := rows.Scan(&v, &name); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s(%d, %s)", separator, v, name)
		separator = ",\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out.WriteString(";\n")
	return out.String()
}

// writeSeedRows writes an INSERT for each row of table.
func writeSeedRows(t *testing.T, db *sql.DB, out *strings.Builder, table string) {
	t.Helper()
	columns := storedColumns(t, db, table)
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = "quote(" + quoteIdent(c) + ")"
	}
	for _, row := range queryRows(t, db, fmt.Sprintf(`SELECT %s FROM %s ORDER BY %s`,
		strings.Join(quoted, ", "), quoteIdent(table), orderAll(len(columns)))) {
		for i, c := range columns {
			if expr, ok := headSchemaCreationTimes[table][c]; ok {
				row[i] = expr
			}
		}
		fmt.Fprintf(out, "INSERT INTO %s (%s) VALUES (%s);\n", table, strings.Join(columns, ", "), strings.Join(row, ", "))
	}
}

type masterObject struct {
	kind, name, table, sql string
}

// masterObjects is sqlite_master in its order, without root pages and
// with SQLite's own objects.
func masterObjects(t *testing.T, db *sql.DB) []masterObject {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_master ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			t.Errorf("close rows: %v", closeErr)
		}
	}()
	var out []masterObject
	for rows.Next() {
		var o masterObject
		if err := rows.Scan(&o.kind, &o.name, &o.table, &o.sql); err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// tablesOfType names the main schema's tables PRAGMA table_list gives
// kind: table, shadow, virtual or view.
func tablesOfType(t *testing.T, db *sql.DB, kind string) []string {
	t.Helper()
	var names []string
	for _, row := range queryRows(t, db, `SELECT name FROM pragma_table_list WHERE schema = 'main' AND type = '`+kind+`' ORDER BY name`) {
		names = append(names, row[0])
	}
	return names
}

// storedColumns names table's columns that hold values: not hidden or
// generated.
func storedColumns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	var names []string
	for _, row := range queryRows(t, db, `SELECT name FROM pragma_table_xinfo(`+quoteLiteral(table)+`) WHERE hidden = 0 ORDER BY cid`) {
		names = append(names, row[0])
	}
	return names
}

// queryRows runs query and returns each row's columns as text, NULL as
// "NULL".
func queryRows(t *testing.T, db *sql.DB, query string) [][]string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			t.Errorf("close rows: %v", closeErr)
		}
	}()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for rows.Next() {
		values := make([]sql.NullString, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		row := make([]string, len(columns))
		for i, v := range values {
			row[i] = "NULL"
			if v.Valid {
				row[i] = v.String
			}
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func quoteLiteral(value string) string {
	return `'` + strings.ReplaceAll(value, `'`, `''`) + `'`
}

// orderAll orders by every one of n result columns.
func orderAll(n int) string {
	terms := make([]string, n)
	for i := range terms {
		terms[i] = fmt.Sprint(i + 1)
	}
	return strings.Join(terms, ", ")
}

// assertSameDatabase fails unless got, opened after before, describes the
// same database as want, the chain's: catalogue sections are compared one
// by one so a failure names what differs.
func assertSameDatabase(t *testing.T, want, got *sql.DB, before time.Time) {
	t.Helper()
	wantCatalog := databaseCatalog(t, want, time.Time{})
	gotCatalog := databaseCatalog(t, got, before)
	sections := maps.Clone(wantCatalog)
	maps.Copy(sections, gotCatalog)
	for _, section := range slices.Sorted(maps.Keys(sections)) {
		w, g := wantCatalog[section], gotCatalog[section]
		if reflect.DeepEqual(w, g) {
			continue
		}
		i := 0
		for i < len(w) && i < len(g) && w[i] == g[i] {
			i++
		}
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		t.Errorf("%s differs at line %d (chain %d lines, new %d):\nchain: %s\nnew:   %s", section, i+1, len(w), len(g), wl, gl)
	}
}

// databaseCatalog describes db by section: its schema objects in order,
// each table's columns, indexes and foreign keys, each index's columns,
// each stored table's rows, the file settings and the integrity checks.
// Values that differ by design are replaced: the identity row's values,
// the applied times of migration_versions and the creation times in
// headSchemaCreationTimes. A creation time is checked to be no earlier
// than created, the open that made the database, when created is set.
func databaseCatalog(t *testing.T, db *sql.DB, created time.Time) map[string][]string {
	t.Helper()
	catalog := map[string][]string{}
	add := func(section string, rows [][]string) {
		lines := []string{}
		for _, row := range rows {
			lines = append(lines, strings.Join(row, " | "))
		}
		catalog[section] = lines
	}
	var objects [][]string
	for _, o := range masterObjects(t, db) {
		objects = append(objects, []string{o.kind, o.name, o.table, o.sql})
	}
	add("sqlite_master", objects)
	add("table_list", queryRows(t, db, `SELECT name, type, ncol, wr, strict FROM pragma_table_list WHERE schema = 'main' ORDER BY name`))
	for _, kind := range []string{"table", "shadow", "virtual", "view"} {
		for _, table := range tablesOfType(t, db, kind) {
			lit := quoteLiteral(table)
			add("columns "+table, queryRows(t, db, `SELECT cid, name, type, "notnull", COALESCE(dflt_value, 'NULL'), pk, hidden FROM pragma_table_xinfo(`+lit+`) ORDER BY cid`))
			add("indexes "+table, queryRows(t, db, `SELECT name, "unique", origin, partial FROM pragma_index_list(`+lit+`) ORDER BY name`))
			add("foreign keys "+table, queryRows(t, db, `SELECT id, seq, "table", "from", COALESCE("to", 'NULL'), on_update, on_delete, "match" FROM pragma_foreign_key_list(`+lit+`) ORDER BY id, seq`))
			// sqlite_schema's rows are the sqlite_master section's, but
			// with root pages, which depend on the file's history.
			if (kind == "table" || kind == "shadow") && table != "sqlite_schema" {
				add("rows "+table, tableRows(t, db, table, created))
			}
		}
	}
	for _, row := range queryRows(t, db, `SELECT name FROM sqlite_master WHERE type = 'index' ORDER BY name`) {
		add("index columns "+row[0], queryRows(t, db, `SELECT seqno, cid, COALESCE(name, 'NULL'), "desc", coll, "key" FROM pragma_index_xinfo(`+quoteLiteral(row[0])+`) ORDER BY seqno`))
	}
	var settings [][]string
	for _, pragma := range []string{"user_version", "application_id", "auto_vacuum", "page_size", "encoding", "journal_mode"} {
		for _, row := range queryRows(t, db, `PRAGMA `+pragma) {
			settings = append(settings, append([]string{pragma}, row...))
		}
	}
	add("settings", settings)
	add("quick_check", queryRows(t, db, `PRAGMA quick_check`))
	add("foreign_key_check", queryRows(t, db, `PRAGMA foreign_key_check`))
	return catalog
}

// tableRows is table's rows, with the values that differ by design
// replaced (databaseCatalog).
func tableRows(t *testing.T, db *sql.DB, table string, created time.Time) [][]string {
	t.Helper()
	columns := storedColumns(t, db, table)
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = "quote(" + quoteIdent(c) + ")"
	}
	rows := queryRows(t, db, fmt.Sprintf(`SELECT %s FROM %s ORDER BY %s`, strings.Join(quoted, ", "), quoteIdent(table), orderAll(len(columns))))
	for _, row := range rows {
		for i, c := range columns {
			switch {
			case table == "store_meta" && c != "id":
				row[i] = "<identity>"
			case table == "migration_versions" && c == "applied":
				row[i] = "<applied>"
			case headSchemaCreationTimes[table][c] != "":
				if !created.IsZero() {
					var ms int64
					if _, err := fmt.Sscan(row[i], &ms); err != nil || ms < created.Truncate(time.Second).UnixMilli() || ms > time.Now().UnixMilli() {
						t.Errorf("%s.%s = %s, want the time the open created the row", table, c, row[i])
					}
				}
				row[i] = "<created>"
			}
		}
	}
	return rows
}

// An open of a new database cancelled before its schema is created
// applies nothing, and the next open creates it.
func TestACanceledOpenOfANewDatabaseAppliesNothing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "new.db")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s, err := NewWithOptions(path, Options{Context: ctx}); err == nil {
		_ = s.Close()
		t.Fatal("a cancelled open of a new database succeeded")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("open = %v, want context.Canceled", err)
	}
	if version, err := ReadSchemaVersion(path); err != nil || version != 0 {
		t.Fatalf("version after the cancelled open = %d, %v; want 0", version, err)
	}
	s := openTestStore(t, path)
	if version, err := currentMigrationVersion(s.db); err != nil || version != migrations[len(migrations)-1].Version {
		t.Fatalf("version after the next open = %d, %v; want v%d", version, err, migrations[len(migrations)-1].Version)
	}
}
