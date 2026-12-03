package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// libraryExitCheck forbids os.Exit in non-main production packages outside
// internal/testutil. Calling os.Exit from library code skips defers and
// App.Shutdown, stranding child processes and unflushed SQLite state.
func libraryExitCheck() goFileCheck {
	var offenders []string
	var mainExits int
	return goFileCheck{
		name: "LibraryPackagesDoNotCallOsExit",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "internal/testutil/") || strings.Contains(path, "/testdata/") {
				return
			}
			osAlias := importAlias(file, "os")
			if osAlias == "" {
				return
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Exit" {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok || ident.Name != osAlias {
					return true
				}
				if file.Name.Name == "main" {
					mainExits++
					return true
				}
				pos := fset.Position(call.Pos())
				offenders = append(offenders, fmt.Sprintf("%s:%d:%d", path, pos.Line, pos.Column))
				return true
			})
		},
		report: func(t *testing.T) {
			if mainExits == 0 {
				t.Fatal("no main-package os.Exit calls seen; scan would pass vacuously")
			}
			if len(offenders) > 0 {
				t.Fatalf("non-main library packages must return errors instead of calling os.Exit:\n  %s", strings.Join(offenders, "\n  "))
			}
		},
	}
}

func importAlias(file *ast.File, target string) string {
	for _, spec := range file.Imports {
		unquoted, err := strconv.Unquote(spec.Path.Value)
		if err != nil || unquoted != target {
			continue
		}
		if spec.Name != nil {
			return spec.Name.Name
		}
		if idx := strings.LastIndex(unquoted, "/"); idx >= 0 {
			return unquoted[idx+1:]
		}
		return unquoted
	}
	return ""
}
