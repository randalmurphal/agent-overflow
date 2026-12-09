package store

import (
	"database/sql"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// intentionalIndexTwins are explicit indexes the prefix rule reports but
// the schema keeps on purpose, with the reason. An entry the rule no longer
// reports fails the test, so the list cannot outlive its index.
var intentionalIndexTwins = map[string]string{
	"idx_thread_import_chunks_newest": "v137: same columns as idx_thread_import_chunks_turns with max_turn_index DESC, so a limited newest-first imported arm visits chunks in read order (chunkRefsIndex)",
}

// schemaIndex is one index as the prefix rule reads it: its key columns
// as column and collation, sort direction ignored.
type schemaIndex struct {
	name     string
	explicit bool // CREATE INDEX, not a UNIQUE or PRIMARY KEY constraint
	unique   bool
	keys     []string
}

// prefixRedundantIndexes reports every explicit, non-unique, non-partial
// index on plain columns whose key (column, collation) list is a prefix of
// another non-partial plain-column index on the same table. Every lookup
// and range the reported index serves, the other serves too, so it only
// costs writes. Sort direction is ignored: SQLite walks an index either
// way, so a direction difference matters only where a query needs it,
// which is what intentionalIndexTwins records. Of two exact twins the one
// whose name sorts first is reported. Partial and expression indexes have
// selectivity a plain prefix does not, so they are neither reported nor
// counted as covering.
func prefixRedundantIndexes(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	tables := queryStrings(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	redundant := map[string]string{}
	for _, table := range tables {
		indexes := plainIndexes(t, db, table)
		for _, candidate := range indexes {
			if !candidate.explicit || candidate.unique {
				continue
			}
			for _, other := range indexes {
				if other.name == candidate.name || len(other.keys) < len(candidate.keys) ||
					!slices.Equal(other.keys[:len(candidate.keys)], candidate.keys) {
					continue
				}
				twin := len(other.keys) == len(candidate.keys) && other.explicit && !other.unique
				if twin && candidate.name > other.name {
					continue
				}
				redundant[candidate.name] = other.name
				break
			}
		}
	}
	return redundant
}

func plainIndexes(t *testing.T, db *sql.DB, table string) []schemaIndex {
	t.Helper()
	rows, err := db.Query(`SELECT name, "unique", origin FROM pragma_index_list(?1) WHERE partial = 0`, table)
	if err != nil {
		t.Fatalf("list indexes of %s: %v", table, err)
	}
	var indexes []schemaIndex
	for rows.Next() {
		var idx schemaIndex
		var origin string
		if err := rows.Scan(&idx.name, &idx.unique, &origin); err != nil {
			t.Fatalf("scan index of %s: %v", table, err)
		}
		idx.explicit = origin == "c"
		indexes = append(indexes, idx)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list indexes of %s: %v", table, err)
	}
	_ = rows.Close()
	plain := indexes[:0]
	for _, idx := range indexes {
		cols, err := db.Query(`SELECT cid, coalesce(name, ''), coll FROM pragma_index_xinfo(?1) WHERE key = 1 ORDER BY seqno`, idx.name)
		if err != nil {
			t.Fatalf("read columns of %s: %v", idx.name, err)
		}
		expression := false
		for cols.Next() {
			var cid int
			var name, coll string
			if err := cols.Scan(&cid, &name, &coll); err != nil {
				t.Fatalf("scan column of %s: %v", idx.name, err)
			}
			expression = expression || cid < 0
			// SQLite resolves collation names case-insensitively, but the
			// pragma keeps the declared spelling.
			idx.keys = append(idx.keys, name+" COLLATE "+strings.ToUpper(coll))
		}
		if err := cols.Err(); err != nil {
			t.Fatalf("read columns of %s: %v", idx.name, err)
		}
		_ = cols.Close()
		if !expression {
			plain = append(plain, idx)
		}
	}
	return plain
}

func queryStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// No migration leaves an index that another index makes redundant.
func TestNoIndexIsAPrefixOfAnother(t *testing.T) {
	s := newTestStore(t)
	redundant := prefixRedundantIndexes(t, s.db)
	for name, coveredBy := range redundant {
		if _, ok := intentionalIndexTwins[name]; ok {
			continue
		}
		t.Errorf("index %s is a prefix of %s: drop it in a migration, or record why both are needed in intentionalIndexTwins", name, coveredBy)
	}
	for name := range intentionalIndexTwins {
		if _, ok := redundant[name]; !ok {
			t.Errorf("intentionalIndexTwins names %s, which is no longer a prefix of another index: remove the entry", name)
		}
	}
}

// The rule compares collations by what SQLite resolves them to: a
// differently spelled equivalent collation is still a prefix, a different
// collation is not.
func TestPrefixRuleComparesCollationsCaseInsensitively(t *testing.T) {
	db, err := sql.Open("sqlite", poolDSN(filepath.Join(t.TempDir(), "collate.db"), writerConnPragmas))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mustExec(t, db, `CREATE TABLE g (project TEXT, name TEXT)`)
	mustExec(t, db, `CREATE UNIQUE INDEX g_project_name ON g(project, name COLLATE NOCASE)`)
	mustExec(t, db, `CREATE INDEX g_project_name_lower ON g(project, name COLLATE nocase)`)
	mustExec(t, db, `CREATE INDEX g_project_name_binary ON g(project, name)`)
	got := prefixRedundantIndexes(t, db)
	want := map[string]string{"g_project_name_lower": "g_project_name"}
	if !maps.Equal(got, want) {
		t.Fatalf("redundant indexes = %v, want %v", got, want)
	}
}

// The rule finds the redundant indexes v184 dropped in the schema before it.
func TestPrefixRuleFindsTheIndexesV184Dropped(t *testing.T) {
	db := migrateThrough(t, redundantSchemaDropMigrationVersion-1)
	var got []string
	for name := range prefixRedundantIndexes(t, db) {
		got = append(got, name)
	}
	slices.Sort(got)
	want := []string{
		"idx_import_history_items_timeline",
		"idx_proposed_plans_thread_version",
		"idx_thread_groups_project",
		"idx_thread_import_chunks_newest",
		"turns_thread_index",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("redundant indexes before v184 = %s, want %s", strings.Join(got, ", "), strings.Join(want, ", "))
	}
}
