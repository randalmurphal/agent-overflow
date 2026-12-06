package treecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// TestNoLocalWaitForPredicates will join TestEveryGoFile in the treecheck consolidation.
func TestNoLocalWaitForPredicates(t *testing.T) {
	fset := token.NewFileSet()
	for _, path := range reporoot.GoFiles(t) {
		if !strings.HasPrefix(path, "internal/") || !strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := reporoot.ParseGoFile(t, fset, path, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != "waitFor" || (fn.Type.Results != nil && len(fn.Type.Results.List) > 0) {
				continue
			}
			for _, field := range fn.Type.Params.List {
				pred, ok := field.Type.(*ast.FuncType)
				if !ok || len(pred.Params.List) != 0 || pred.Results == nil || len(pred.Results.List) != 1 {
					continue
				}
				result, ok := pred.Results.List[0].Type.(*ast.Ident)
				if ok && result.Name == "bool" {
					t.Errorf("%s: use waitfor.Until instead of a local predicate helper", fset.Position(fn.Pos()))
				}
			}
		}
	}
}
