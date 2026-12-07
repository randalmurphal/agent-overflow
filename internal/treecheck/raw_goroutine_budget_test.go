package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// rawGoroutineExempt are the concurrency primitives themselves, which own
// the goroutines and WaitGroups the rest of the tree reaches through them.
var rawGoroutineExempt = []string{
	"internal/coalescer/",
	"internal/serialqueue/",
	"internal/workgroup/",
}

// rawGoroutineBudgetCheck freezes the hand-rolled goroutine joins in
// production code under internal/: every go statement and every struct
// field typed sync.WaitGroup. A WaitGroup's Go method starts a goroutine
// without a go statement, so the field is counted too. Each file may hold
// at most its budget; a file below its budget must lower it. New work
// joined by its owner starts through workgroup.Group.
func rawGoroutineBudgetCheck() goFileCheck {
	counts := map[string][]int{} // path -> line of each site
	return goFileCheck{
		name: "RawGoroutinesDoNotGrow",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if !strings.HasPrefix(path, "internal/") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/testdata/") {
				return
			}
			if slices.ContainsFunc(rawGoroutineExempt, func(prefix string) bool { return strings.HasPrefix(path, prefix) }) {
				return
			}
			for _, site := range rawGoroutineSites(file) {
				counts[path] = append(counts[path], fset.Position(site).Line)
			}
		},
		report: func(t *testing.T) {
			for path, lines := range counts {
				budget := rawGoroutineBudgets[path]
				if len(lines) > budget {
					sites := make([]string, len(lines))
					for i, line := range lines {
						sites[i] = fmt.Sprintf("%s:%d", path, line)
					}
					t.Errorf("%s: %d raw goroutine or sync.WaitGroup field sites exceed budget %d (%s). "+
						"Start work its owner joins through internal/workgroup.Group, serialized jobs through "+
						"internal/serialqueue.Queue, and per-key flights through internal/coalescer.Group. "+
						"A site moved here from another file brings that file's budget with it",
						path, len(lines), budget, strings.Join(sites, ", "))
				}
				if len(lines) < budget {
					t.Errorf("%s: %d raw goroutine or sync.WaitGroup field sites below budget %d; lower or remove the entry",
						path, len(lines), budget)
				}
			}
			for path, budget := range rawGoroutineBudgets {
				if _, ok := counts[path]; !ok {
					t.Errorf("%s: no raw goroutine site left (budget %d); remove the entry", path, budget)
				}
			}
		},
	}
}

// rawGoroutineSites returns the position of every go statement in file and
// of every struct field whose type is sync.WaitGroup or *sync.WaitGroup.
func rawGoroutineSites(file *ast.File) []token.Pos {
	syncName := ""
	for _, spec := range file.Imports {
		if path, _ := strconv.Unquote(spec.Path.Value); path == "sync" {
			syncName = "sync"
			if spec.Name != nil {
				syncName = spec.Name.Name
			}
		}
	}
	var sites []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt:
			sites = append(sites, n.Pos())
		case *ast.StructType:
			for _, field := range n.Fields.List {
				if isSyncWaitGroup(field.Type, syncName) {
					sites = append(sites, field.Pos())
				}
			}
		}
		return true
	})
	return sites
}

func isSyncWaitGroup(expr ast.Expr, syncName string) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "WaitGroup" || syncName == "" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == syncName
}

func TestCountRawGoroutinesAndWaitGroupFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"go func literal", `package p; func f() { go func() {}() }`, 1},
		{"parenthesized literal", `package p; func f() { go (func() {})() }`, 1},
		{"named helper", `package p; type s struct{}; func (s) run() {}; func f(x s) { go x.run() }`, 1},
		{"wait group field", `package p; import "sync"; type s struct { wg sync.WaitGroup }`, 1},
		{"pointer wait group field", `package p; import "sync"; type s struct { wg *sync.WaitGroup }`, 1},
		{"embedded wait group", `package p; import "sync"; type s struct { sync.WaitGroup }`, 1},
		{"aliased sync", `package p; import gosync "sync"; type s struct { wg gosync.WaitGroup }`, 1},
		{"anonymous struct field", `package p; import "sync"; var v struct { wg sync.WaitGroup }`, 1},
		{"local wait group", `package p; import "sync"; func f() { var wg sync.WaitGroup; wg.Wait() }`, 0},
		{"other sync type", `package p; import "sync"; type s struct { mu sync.Mutex }`, 0},
		{"wait group of another package", `package p; import "other/sync"; type s struct { wg sync.WaitGroup }`, 0},
		{"shadowed alias", `package p; import gosync "sync"; type s struct { wg sync.WaitGroup }`, 0},
		{"both", `package p; import "sync"; type s struct { wg sync.WaitGroup }; func f() { go func() {}(); go f() }`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(rawGoroutineSites(file)); got != tc.want {
				t.Fatalf("rawGoroutineSites = %d, want %d", got, tc.want)
			}
		})
	}
}
