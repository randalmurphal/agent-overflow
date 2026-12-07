package acp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// lockedViolations reports calls a function named *Locked must not make. Its
// caller holds a lock, so it may not take or drop one, emit (the consumer may
// block or call back), release a flavor handle or write to the Conn.
func lockedViolations(fset *token.FileSet, file *ast.File) []string {
	var out []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !strings.HasSuffix(fn.Name.Name, "Locked") {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if n.Sel.Name == "conn" {
					out = append(out, fset.Position(n.Pos()).String()+": "+fn.Name.Name+" reaches the Conn")
				}
			case *ast.CallExpr:
				var name string
				switch f := n.Fun.(type) {
				case *ast.SelectorExpr:
					name = f.Sel.Name
				case *ast.Ident:
					name = f.Name
				}
				switch {
				case name == "Lock" || name == "Unlock" || name == "TryLock",
					name == "Release",
					name == "onEvent",
					strings.HasPrefix(name, "emit"):
					out = append(out, fset.Position(n.Pos()).String()+": "+fn.Name.Name+" calls "+name)
				}
			}
			return true
		})
	}
	return out
}

// sessionFields reports struct fields of type Session or *Session. A
// substate that cannot name its Session cannot take Session.mu under its own
// lock, which keeps the lock order structural.
func sessionFields(fset *token.FileSet, file *ast.File) []string {
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok {
			return true
		}
		for _, field := range st.Fields.List {
			typ := field.Type
			if star, ok := typ.(*ast.StarExpr); ok {
				typ = star.X
			}
			if id, ok := typ.(*ast.Ident); ok && id.Name == "Session" {
				out = append(out, fset.Position(field.Pos()).String()+": substate holds a Session")
			}
		}
		return true
	})
	return out
}

// substateFiles hold lock-owning parts of a Session that sit outside
// Session.mu in the lock order.
var substateFiles = map[string]bool{"chunks.go": true}

func TestLockedHelpersAndSubstatesKeepLockOrder(t *testing.T) {
	t.Parallel()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var violations []string
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		violations = append(violations, lockedViolations(fset, file)...)
		if substateFiles[path] {
			violations = append(violations, sessionFields(fset, file)...)
		}
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestLockedContractDetectsViolations(t *testing.T) {
	t.Parallel()
	const src = `package acp
type sub struct{ s *Session }
func (s *Session) badLocked() {
	s.mu.Lock()
	s.emitEvent(x)
	h.Release()
	_ = s.conn
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "bad.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(lockedViolations(fset, file)); got != 4 {
		t.Fatalf("lockedViolations = %d, want 4", got)
	}
	if got := len(sessionFields(fset, file)); got != 1 {
		t.Fatalf("sessionFields = %d, want 1", got)
	}
}
