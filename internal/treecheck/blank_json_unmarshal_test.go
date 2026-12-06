package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

func noDiscardedJSONOrSensitiveChmodCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "NoDiscardedJSONOrSensitiveChmodErrors",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if (!strings.HasPrefix(path, "internal/") && !strings.HasPrefix(path, "cmd/")) || strings.HasSuffix(path, "_test.go") {
				return
			}
			jsonNames := map[string]bool{}
			for _, imp := range file.Imports {
				name, err := strconv.Unquote(imp.Path.Value)
				if err != nil || name != "encoding/json" {
					continue
				}
				alias := "json"
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				jsonNames[alias] = true
			}
			ast.Inspect(file, func(n ast.Node) bool {
				a, ok := n.(*ast.AssignStmt)
				if !ok || len(a.Lhs) != len(a.Rhs) {
					return true
				}
				for i, lhs := range a.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name != "_" {
						continue
					}
					call, ok := ast.Unparen(a.Rhs[i]).(*ast.CallExpr)
					if !ok {
						continue
					}
					forbidden := false
					switch fn := ast.Unparen(call.Fun).(type) {
					case *ast.Ident:
						forbidden = fn.Name == "chmodSensitiveFile" || (fn.Name == "Unmarshal" && jsonNames["."])
					case *ast.SelectorExpr:
						pkg, ok := fn.X.(*ast.Ident)
						forbidden = ok && jsonNames[pkg.Name] && fn.Sel.Name == "Unmarshal"
					}
					if forbidden {
						offenders = append(offenders, fmt.Sprintf("%s: discarded error from JSON unmarshal or sensitive file chmod", fset.Position(a.Pos())))
					}
				}
				return true
			})
		},
		report: func(t *testing.T) {
			if len(offenders) != 0 {
				t.Errorf("%s", strings.Join(offenders, "\n"))
			}
		},
	}
}
