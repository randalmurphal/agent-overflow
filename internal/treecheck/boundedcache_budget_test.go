package treecheck

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
)

// budgetTerm is count instances of the cache a package constant bounds:
// the constant named const in the package at dir.
type budgetTerm struct {
	dir   string
	name  string
	count int64
}

// boundedCacheBudget is what the boundedcache.New sites of one file may
// retain. bytes is the sum of the byte budgets the file's caches are built
// with and idle what they keep after their owner's idle release; a cache
// bounded only by entries lists its entry bound in entries instead and
// says in note what an entry is and who frees it. A file whose site is a
// package's own constructor lists in calls how often the package calls it,
// so a new instance is a ledger change like a new site.
type boundedCacheBudget struct {
	sites   int
	calls   []budgetTerm
	bytes   []budgetTerm
	idle    []budgetTerm
	entries []budgetTerm
	note    string
}

// boundedCacheLedger lists every file that calls boundedcache.New. A new
// cache joins it with its budget and idle floor, and the process-wide sums
// stay under the ceilings below: a cache that would raise them has to
// shrink another or justify raising the ceiling.
var boundedCacheLedger = map[string]boundedCacheBudget{
	"internal/highlight/cache.go": {
		sites: 1,
		bytes: []budgetTerm{{"internal/highlight", "defaultCacheBytes", 1}},
		idle:  []budgetTerm{{"internal/highlight", "idleCacheBytes", 1}},
		note:  "highlight results, one Cache per App; trimmed to its floor by Cache.ReleaseIdleMemory",
	},
	"internal/forgeapi/etag.go": {
		sites: 1,
		bytes: []budgetTerm{{"internal/forgeapi", "etagMaxBytes", 1}},
		idle:  []budgetTerm{{"internal/forgeapi", "etagIdleBytes", 1}},
		note:  "revalidated forge response bodies, one store per Service; trimmed by Service.ReleaseIdleMemory",
	},
	"internal/git/forge_facts_cache.go": {
		sites: 1,
		calls: []budgetTerm{
			{"internal/git", "newFactCache", 2},             // local facts, blob images
			{"internal/git", "newForgeFactCache", 2},        // github, gitlab
			{"internal/git", "newFactCacheWithMaxEntry", 2}, // newFactCache, newForgeFactCache
		},
		bytes: []budgetTerm{
			{"internal/git", "localFactCacheBytes", 1},
			{"internal/git", "blobImageCacheBytes", 1},
			{"internal/git", "forgeFactCacheBytes", 2}, // github and gitlab
		},
		// Core.ReleaseIdleMemory drops only expired facts; valid ones stay.
		idle: []budgetTerm{
			{"internal/git", "localFactCacheBytes", 1},
			{"internal/git", "blobImageCacheBytes", 1},
			{"internal/git", "forgeFactCacheBytes", 2},
		},
		note: "the Core's four fact caches, one Core per App",
	},
	"internal/tracker/jira/cache.go": {
		sites: 1,
		calls: []budgetTerm{{"internal/tracker/jira", "newCache", 12}},
		entries: []budgetTerm{
			{"internal/tracker/jira", "userCacheSize", 3}, // users, voter misses, name matches
			{"internal/tracker/jira", "boardConfigCacheSize", 2},
			{"internal/tracker/jira", "createScreenCacheSize", 1},
			{"internal/tracker/jira", "projectCacheSize", 1},
			{"internal/tracker/jira", "pokerTokenCacheSize", 1},
		},
		note: "a Jira client's twelve caches of catalog, user, board and screen records (four hold one entry), entry-bounded and lazily expired; freed with the client",
	},
	"internal/provider/claude/sessionleaf.go": {
		sites:   1,
		entries: []budgetTerm{{"internal/provider/claude", "maxLiveLeafSeenUUIDs", 1}},
		note:    "one live Claude session's recent message uuids; freed when the session closes",
	},
}

// The process-wide sums of the ledger's byte budgets and idle floors.
const (
	boundedCacheBytesCeiling = 82 << 20
	boundedCacheIdleCeiling  = 26 << 20
)

func boundedCacheBudgetCheck() goFileCheck {
	sites := map[string][]int{}                // path -> line of each boundedcache.New call
	consts := map[string]map[string]ast.Expr{} // package dir -> const name -> value
	calls := map[budgetTerm]int64{}            // {dir, constructor} -> calls; count unused
	for _, budget := range boundedCacheLedger {
		for _, term := range budget.calls {
			calls[budgetTerm{dir: term.dir, name: term.name}] = 0
		}
	}
	return goFileCheck{
		name: "BoundedCacheBudgetLedger",
		visit: func(fset *token.FileSet, file string, f *ast.File) {
			if !strings.HasPrefix(file, "internal/") || strings.HasSuffix(file, "_test.go") || strings.Contains(file, "/testdata/") {
				return
			}
			dir := path.Dir(file)
			for _, decl := range f.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							if consts[dir] == nil {
								consts[dir] = map[string]ast.Expr{}
							}
							consts[dir][name.Name] = vs.Values[i]
						}
					}
				}
			}
			alias := importAlias(f, "agent-overflow/internal/boundedcache")
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				fun := call.Fun
				if index, ok := fun.(*ast.IndexListExpr); ok {
					fun = index.X
				} else if index, ok := fun.(*ast.IndexExpr); ok {
					fun = index.X
				}
				if id, ok := fun.(*ast.Ident); ok {
					key := budgetTerm{dir: dir, name: id.Name}
					if _, counted := calls[key]; counted {
						calls[key]++
					}
				}
				if sel, ok := fun.(*ast.SelectorExpr); ok && alias != "" && sel.Sel.Name == "New" {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == alias {
						sites[file] = append(sites[file], fset.Position(call.Pos()).Line)
					}
				}
				return true
			})
		},
		report: func(t *testing.T) {
			eval := func(term budgetTerm) int64 {
				t.Helper()
				v, err := evalConst(consts[term.dir], term.name, 0)
				if err != nil {
					t.Errorf("ledger term %s.%s: %v", term.dir, term.name, err)
					return 0
				}
				n, ok := constant.Int64Val(v)
				if !ok || n <= 0 {
					t.Errorf("ledger term %s.%s = %v, want a positive integer", term.dir, term.name, v)
				}
				return n * term.count
			}
			var totalBytes, totalIdle int64
			for _, file := range slices.Sorted(maps.Keys(boundedCacheLedger)) {
				budget := boundedCacheLedger[file]
				if got := len(sites[file]); got != budget.sites {
					t.Errorf("%s: %d boundedcache.New sites (lines %v), ledger says %d; update boundedCacheLedger with the cache's budget and idle floor",
						file, got, sites[file], budget.sites)
				}
				for _, term := range budget.calls {
					if got := calls[budgetTerm{dir: term.dir, name: term.name}]; got != term.count {
						t.Errorf("%s: %s.%s is called %d times, ledger says %d; update the ledger's budget for the new instance",
							file, term.dir, term.name, got, term.count)
					}
				}
				if (len(budget.bytes) == 0) == (len(budget.entries) == 0) {
					t.Errorf("%s: ledger entry needs either byte budgets or an entry bound", file)
				}
				var fileBytes, fileIdle int64
				for _, term := range budget.bytes {
					fileBytes += eval(term)
				}
				for _, term := range budget.idle {
					fileIdle += eval(term)
				}
				for _, term := range budget.entries {
					eval(term)
				}
				if len(budget.bytes) > 0 && (len(budget.idle) == 0 || fileIdle > fileBytes) {
					t.Errorf("%s: idle floor %d must be declared and at most the budget %d", file, fileIdle, fileBytes)
				}
				if budget.note == "" {
					t.Errorf("%s: ledger entry needs a note saying what the cache holds and who releases it", file)
				}
				totalBytes += fileBytes
				totalIdle += fileIdle
			}
			for file, lines := range sites {
				if _, ok := boundedCacheLedger[file]; !ok {
					t.Errorf("%s: boundedcache.New at lines %v is not in boundedCacheLedger; add its byte budget and idle floor", file, lines)
				}
			}
			if totalBytes > boundedCacheBytesCeiling {
				t.Errorf("bounded caches may retain %d MiB together, over the %d MiB ceiling", totalBytes>>20, boundedCacheBytesCeiling>>20)
			}
			if totalIdle > boundedCacheIdleCeiling {
				t.Errorf("bounded caches keep %d MiB together once idle, over the %d MiB ceiling", totalIdle>>20, boundedCacheIdleCeiling>>20)
			}
		},
	}
}

// evalConst evaluates the untyped integer constant name declared in a
// package: literals, other constants of the package and arithmetic.
func evalConst(decls map[string]ast.Expr, name string, depth int) (constant.Value, error) {
	expr, ok := decls[name]
	if !ok {
		return nil, fmt.Errorf("no constant %s", name)
	}
	if depth > 8 {
		return nil, fmt.Errorf("constant %s nests too deep", name)
	}
	var eval func(ast.Expr) (constant.Value, error)
	eval = func(e ast.Expr) (constant.Value, error) {
		switch e := e.(type) {
		case *ast.BasicLit:
			return constant.MakeFromLiteral(e.Value, e.Kind, 0), nil
		case *ast.Ident:
			return evalConst(decls, e.Name, depth+1)
		case *ast.ParenExpr:
			return eval(e.X)
		case *ast.BinaryExpr:
			x, err := eval(e.X)
			if err != nil {
				return nil, err
			}
			y, err := eval(e.Y)
			if err != nil {
				return nil, err
			}
			if e.Op == token.SHL || e.Op == token.SHR {
				s, ok := constant.Uint64Val(y)
				if !ok {
					return nil, fmt.Errorf("shift count %v", y)
				}
				return constant.Shift(x, e.Op, uint(s)), nil
			}
			if e.Op == token.QUO {
				// Integer division, as Go evaluates an untyped integer quotient.
				return constant.BinaryOp(x, token.QUO_ASSIGN, y), nil
			}
			return constant.BinaryOp(x, e.Op, y), nil
		}
		return nil, fmt.Errorf("constant %s is not an integer expression this check evaluates", name)
	}
	return eval(expr)
}
