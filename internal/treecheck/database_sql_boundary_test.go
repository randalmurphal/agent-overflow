package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// sqlOwnerPackages are the packages that run SQL through database/sql
// themselves. Only their files import it in production code or name
// sql.ErrNoRows; every other package checks errors.Is(err,
// store.ErrNotFound), which is sql.ErrNoRows itself.
var sqlOwnerPackages = []string{
	// The application database: schema, migrations and every accessor.
	"internal/store",
	// The sandboxed SQLite connection a dashboard metric evaluates on.
	"internal/trackerdash",
	// Hands trackerdash's sandbox *sql.Conn to store.ExportMirrorBoard.
	"internal/trackerapp",
	// Reads and forks Antigravity's own conversation database.
	"internal/provider/agy",
	// Reads Codex's own state database for rollout listings.
	"internal/provider/codex/rollout",
	// Opens and prepares the databases a comparison run captures.
	"internal/compare",
	// CallerError maps sql.ErrNoRows to not_found. transport stays
	// store-free, so it names the driver sentinel, which store.ErrNotFound
	// is, rather than importing store.
	"internal/transport",
	// Harness commands that clone, query and inspect a database file.
	"cmd/ao-harness",
	// Rebuilds the baked upgrade-corpus databases.
	"cmd/db-rebake",
	// Prints schema_head.sql from a migrated database.
	"cmd/dump-schema",
}

// sqlFixturePackages are the further packages whose tests open the
// database file with database/sql to read or plant rows the store API does
// not expose. Their tests may import it but still check not-found errors
// with store.ErrNotFound.
var sqlFixturePackages = []string{
	"internal/app",
	"internal/boot",
	"internal/codexthread",
	"internal/identity",
	"internal/sessionimport",
	"internal/supervise",
	"internal/threadapp",
	"internal/triage",
}

// databaseSQLBoundaryCheck keeps database/sql inside the packages that run
// SQL, so a package that reads the store depends on store's API rather
// than on the driver it happens to sit on.
func databaseSQLBoundaryCheck() goFileCheck {
	var offenders []string
	used := map[string]bool{}
	return goFileCheck{
		name: "DatabaseSQLBoundary",
		visit: func(fset *token.FileSet, file string, f *ast.File) {
			pkg := path.Dir(file)
			importSite, errNoRows := databaseSQLUses(f)
			if owner := listedAs(sqlOwnerPackages, pkg); owner != "" {
				used[owner] = used[owner] || importSite.IsValid()
				return
			}
			if importSite.IsValid() {
				if fixture := listedAs(sqlFixturePackages, pkg); fixture != "" && strings.HasSuffix(file, "_test.go") {
					used[fixture] = true
				} else {
					offenders = append(offenders, fmt.Sprintf("%s: imports database/sql", fset.Position(importSite)))
				}
			}
			for _, site := range errNoRows {
				offenders = append(offenders, fmt.Sprintf("%s: names sql.ErrNoRows", fset.Position(site)))
			}
		},
		report: func(t *testing.T) {
			for _, pkg := range slices.Concat(sqlOwnerPackages, sqlFixturePackages) {
				if !used[pkg] {
					offenders = append(offenders, fmt.Sprintf("%s: listed but no longer imports database/sql; remove the entry", pkg))
				}
			}
			if len(offenders) != 0 {
				t.Errorf("check errors.Is(err, store.ErrNotFound) and keep database/sql in the packages listed in sqlOwnerPackages (tests that open the database file: sqlFixturePackages):\n  %s", strings.Join(offenders, "\n  "))
			}
		},
	}
}

// listedAs returns the entry of pkgs that pkg is or sits under, or "".
func listedAs(pkgs []string, pkg string) string {
	for _, p := range pkgs {
		if pkg == p || (p != "." && strings.HasPrefix(pkg, p+"/")) {
			return p
		}
	}
	return ""
}

// databaseSQLUses returns the position of f's database/sql import, if it
// has one, and of each reference to its ErrNoRows.
func databaseSQLUses(f *ast.File) (token.Pos, []token.Pos) {
	var importSite token.Pos
	name := ""
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != "database/sql" {
			continue
		}
		importSite, name = imp.Pos(), "sql"
		if imp.Name != nil {
			name = imp.Name.Name
		}
	}
	if !importSite.IsValid() {
		return importSite, nil
	}
	var errNoRows []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok && x.Name == name && n.Sel.Name == "ErrNoRows" {
				errNoRows = append(errNoRows, n.Pos())
			}
		case *ast.Ident:
			if name == "." && n.Name == "ErrNoRows" {
				errNoRows = append(errNoRows, n.Pos())
			}
		}
		return true
	})
	return importSite, errNoRows
}

func TestDatabaseSQLUses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		src       string
		imports   bool
		errNoRows int
	}{
		{"no import", `package p; func f() {}`, false, 0},
		{"import only", `package p; import "database/sql"; var _ *sql.DB`, true, 0},
		{"ErrNoRows", `package p; import ("database/sql"; "errors"); func f(err error) bool { return errors.Is(err, sql.ErrNoRows) }`, true, 1},
		{"aliased ErrNoRows", `package p; import dbsql "database/sql"; var _ = dbsql.ErrNoRows`, true, 1},
		{"dot-imported ErrNoRows", `package p; import . "database/sql"; var _ = ErrNoRows`, true, 1},
		{"another package's ErrNoRows", `package p; import "other/sql"; var _ = sql.ErrNoRows`, false, 0},
		{"store.ErrNotFound", `package p; import "agent-overflow/internal/store"; var _ = store.ErrNotFound`, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			importSite, errNoRows := databaseSQLUses(f)
			if importSite.IsValid() != tc.imports || len(errNoRows) != tc.errNoRows {
				t.Fatalf("databaseSQLUses = import %v, %d ErrNoRows; want import %v, %d", importSite.IsValid(), len(errNoRows), tc.imports, tc.errNoRows)
			}
		})
	}
}

func TestListedAs(t *testing.T) {
	t.Parallel()
	pkgs := []string{".", "internal/store"}
	for pkg, want := range map[string]string{
		".":                        ".",
		"internal/store":           "internal/store",
		"internal/store/storetest": "internal/store",
		"internal/storex":          "",
		"internal/app":             "",
	} {
		if got := listedAs(pkgs, pkg); got != want {
			t.Errorf("listedAs(%q) = %q, want %q", pkg, got, want)
		}
	}
}
