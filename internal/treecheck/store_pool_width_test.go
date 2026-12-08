package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// storePoolWidthCheck keeps throwaway test stores on their narrow read
// pool. Every new SQLite connection parses the whole schema, so the read
// pool's width is most of what a test store costs.
//
//   - In internal/store's production files the read pool's width comes from
//     the open (Store.readConns, openReadPool's conns), never the
//     readPoolConns constant, so a scratch store keeps its one connection.
//   - In internal/app's tests a durable open of a clone whose path nothing
//     keeps, store.New(storetest.ClonePath(t)) or
//     setupE2EAppOn(t, storetest.ClonePath(t), ...), can never be reopened:
//     it is a scratch clone opened at the full width. Those tests use
//     storetest.Clone, setupE2EApp or setupE2EAppWithStore, or
//     storetest.CloneFile when they need the path too.
func storePoolWidthCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "ScratchStoresKeepTheirReadPoolWidth",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			offenders = append(offenders, storePoolWidthOffenders(fset, path, file)...)
		},
		report: func(t *testing.T) {
			for _, offender := range offenders {
				t.Error(offender)
			}
		},
	}
}

func storePoolWidthOffenders(fset *token.FileSet, path string, file *ast.File) []string {
	isTest := strings.HasSuffix(path, "_test.go")
	storeSource := !isTest && strings.HasPrefix(path, "internal/store/") && !strings.Contains(strings.TrimPrefix(path, "internal/store/"), "/")
	appTest := isTest && strings.HasPrefix(path, "internal/app/") && !strings.Contains(strings.TrimPrefix(path, "internal/app/"), "/")
	if !storeSource && !appTest {
		return nil
	}
	var offenders []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch {
		case storeSource && isMethodCall(call, "SetMaxOpenConns", "SetMaxIdleConns") && len(call.Args) == 1 && isIdent(call.Args[0], "readPoolConns"):
			offenders = append(offenders, fmt.Sprintf(
				"%s: read pool width set from readPoolConns; use the width the open resolved (Store.readConns, openReadPool's conns)",
				fset.Position(call.Pos())))
		case appTest && (isPackageCall(call.Fun, "store", "New") || isIdent(call.Fun, "setupE2EAppOn")):
			for _, arg := range call.Args {
				if inner, ok := arg.(*ast.CallExpr); ok && isPackageCall(inner.Fun, "storetest", "ClonePath") {
					offenders = append(offenders, fmt.Sprintf(
						"%s: durable open of a clone whose path is discarded; use storetest.Clone, setupE2EApp or setupE2EAppWithStore (storetest.CloneFile when the path is needed)",
						fset.Position(call.Pos())))
				}
			}
		}
		return true
	})
	return offenders
}

func isMethodCall(call *ast.CallExpr, names ...string) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	for _, name := range names {
		if selector.Sel.Name == name {
			return true
		}
	}
	return false
}

func isPackageCall(fun ast.Expr, pkg, name string) bool {
	selector, ok := fun.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == name && isIdent(selector.X, pkg)
}

func isIdent(expr ast.Expr, name string) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == name
}

func TestStorePoolWidthCheckFindsEachShape(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, path, body string
		want             int
	}{
		{"store width from the constant", "internal/store/store.go",
			`func f() { read.SetMaxOpenConns(readPoolConns); s.read.SetMaxIdleConns(readPoolConns) }`, 2},
		{"store width from the open", "internal/store/convert.go",
			`func f() { read.SetMaxOpenConns(conns); s.read.SetMaxIdleConns(s.readConns); s.read.SetMaxIdleConns(0) }`, 0},
		{"store tests may use the constant", "internal/store/dsn_test.go",
			`func f() { read.SetMaxOpenConns(readPoolConns) }`, 0},
		{"app durable open of a discarded clone path", "internal/app/a_test.go",
			`func f() { store.New(storetest.ClonePath(t)); setupE2EAppOn(t, storetest.ClonePath(t), dir) }`, 2},
		{"app reopenable clone path", "internal/app/a_test.go",
			`func f() { p := storetest.ClonePath(t); store.New(p); setupE2EAppOn(t, p, dir) }`, 0},
		{"other packages are out of scope", "internal/workflow/engine/a_test.go",
			`func f() { store.New(storetest.ClonePath(t)) }`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, c.path, "package p\n"+c.body, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := storePoolWidthOffenders(fset, c.path, file); len(got) != c.want {
				t.Fatalf("offenders = %d %q, want %d", len(got), got, c.want)
			}
		})
	}
}
