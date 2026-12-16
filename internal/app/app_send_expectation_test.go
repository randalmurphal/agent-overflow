package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOneConstructorBuildsEveryExpectation keeps providerSendIdentity the
// one place the package builds a send's registry expectation, so every
// registration reads the row's meta: the members its delivery names and
// the session opening it carries (usermessage.SendOfRow). A registration
// whose expectation another expression builds could carry the opening
// block unmarked, and the opening would go again with the next message.
// So a triage.PendingSendExpectation literal appears only in
// providerSendIdentity, no code sets an expectation's OpensSession, and
// each registration's expectation is a variable the same function
// assigned from providerSendIdentity.
func TestOneConstructorBuildsEveryExpectation(t *testing.T) {
	t.Parallel()
	const constructor = "providerSendIdentity"
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	registrations := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			derived := map[string]bool{}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				assign, ok := node.(*ast.AssignStmt)
				if !ok || len(assign.Rhs) != 1 || !callsFunc(assign.Rhs[0], constructor) {
					return true
				}
				for _, lhs := range assign.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						derived[id.Name] = true
					}
				}
				return true
			})
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "OpensSession" {
							t.Errorf("%s: %s sets the opening a send carries; only the row's meta says it", fset.Position(n.Pos()), fn.Name.Name)
						}
					}
				case *ast.CompositeLit:
					if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "PendingSendExpectation" && fn.Name.Name != constructor {
						t.Errorf("%s: %s builds a send expectation; derive it with %s", fset.Position(n.Pos()), fn.Name.Name, constructor)
					}
				case *ast.CallExpr:
					sel, ok := n.Fun.(*ast.SelectorExpr)
					if !ok || !strings.HasSuffix(sel.Sel.Name, "WithExpectation") {
						return true
					}
					registrations++
					expect, ok := n.Args[len(n.Args)-1].(*ast.Ident)
					if !ok || !derived[expect.Name] {
						t.Errorf("%s: %s registers an expectation that %s did not derive", fset.Position(n.Pos()), sel.Sel.Name, constructor)
					}
				}
				return true
			})
		}
	}
	if registrations == 0 {
		t.Fatal("found no registration: the check reads nothing")
	}
}

func callsFunc(expr ast.Expr, name string) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == name
}
