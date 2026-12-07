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
// block or call back), release a flavor handle or write to the Conn. Nor may
// it use the chunk coalescer beyond BlockOpen: the coalescer's lock comes
// before Session.mu, and it takes Session.mu under that lock.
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
				if x, ok := n.X.(*ast.SelectorExpr); ok && x.Sel.Name == "chunks" && n.Sel.Name != "BlockOpen" {
					out = append(out, fset.Position(n.Pos()).String()+": "+fn.Name.Name+" calls chunks."+n.Sel.Name)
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

func TestLockedHelpersKeepLockOrder(t *testing.T) {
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
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestLockedContractDetectsViolations(t *testing.T) {
	t.Parallel()
	const src = `package acp
func (s *Session) badLocked() {
	s.mu.Lock()
	s.emitEvent(x)
	h.Release()
	_ = s.conn
	s.chunks.CloseBlock()
	_ = s.chunks.BlockOpen()
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "bad.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := lockedViolations(fset, file); len(got) != 5 {
		t.Fatalf("lockedViolations = %q, want 5 (BlockOpen allowed)", got)
	}
}
