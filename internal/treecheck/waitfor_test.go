package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"
	"testing"
)

func localWaitForCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "NoLocalWaitForPredicates",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if !strings.HasPrefix(path, "internal/") || !strings.HasSuffix(path, "_test.go") {
				return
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
					if result, ok := pred.Results.List[0].Type.(*ast.Ident); ok && result.Name == "bool" {
						offenders = append(offenders, fmt.Sprintf("%s: use waitfor.Until instead of a local predicate helper", fset.Position(fn.Pos())))
					}
				}
			}
		},
		report: func(t *testing.T) {
			if len(offenders) != 0 {
				t.Errorf("%s", strings.Join(offenders, "\n"))
			}
		},
	}
}
