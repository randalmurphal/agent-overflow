package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// The backend:set-changed frame is declared once, in
// internal/attachedbackends (SetChange), emitted by two desktops
// (internal/app and internal/frontendclient) and read once in the frontend
// (systems.svelte.ts BackendSetChangeEvent, whose action and reason unions
// internal/constgen generates). The test here requires every emit site to
// carry the typed frame rather than a map or a hand-spelled action, so the
// two desktops cannot emit two shapes of the same channel.

const setChangePackageDir = "internal/attachedbackends"

// setChangeEmitters are the packages whose production sources may emit
// backend:set-changed. Each must have at least one site, so the scan cannot
// pass vacuously because an emitter moved.
var setChangeEmitters = []string{"internal/app", "internal/frontendclient"}

// setChangeTypeSpellings are the ways the frame's type is written at an
// emit site: the declaring package's name, the app alias, and the
// unqualified name inside internal/attachedbackends itself.
var setChangeTypeSpellings = map[string]bool{
	"attachedbackends.SetChange": true,
	"BackendSetChange":           true,
	"SetChange":                  true,
}

// TestBackendSetChangeEmitsCarryTheTypedFrame walks the production sources
// of both emitting packages and fails on an emit of
// eventchan.BackendSetChanged whose payload is not the typed frame: a map
// literal, a struct of another type, or a SetChange whose Action is a bare
// string. Inside internal/attachedbackends the same rule holds for every
// SetChange literal, since that is where the frames are built.
func TestBackendSetChangeEmitsCarryTheTypedFrame(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	for _, dir := range append([]string{setChangePackageDir}, setChangeEmitters...) {
		sites := 0
		for _, path := range productionGoFiles(t, dir) {
			file, err := reporoot.ParseGoFile(t, fset, path, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			funcs := functionParams(file)
			ast.Inspect(file, func(n ast.Node) bool {
				if lit, ok := n.(*ast.CompositeLit); ok && setChangeTypeSpellings[types.ExprString(lit.Type)] {
					if reason := literalActionProblem(lit); reason != "" {
						t.Errorf("%s: %s", fset.Position(lit.Pos()), reason)
					}
				}
				call, ok := n.(*ast.CallExpr)
				if !ok || !eventEmitFuncNames[emitCallName(call.Fun)] {
					return true
				}
				var payload ast.Expr
				switch {
				case len(call.Args) == 1:
					withCall, ok := call.Args[0].(*ast.CallExpr)
					if !ok || len(withCall.Args) != 1 {
						return true
					}
					sel, ok := withCall.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "With" || types.ExprString(sel.X) != "attachedbackends.SetChangedChannel" {
						return true
					}
					payload = withCall.Args[0]
				case len(call.Args) >= 2 && types.ExprString(call.Args[0]) == "eventchan.BackendSetChanged":
					payload = call.Args[1]
				default:
					return true
				}
				sites++
				switch arg := payload.(type) {
				case *ast.CompositeLit:
					if !setChangeTypeSpellings[types.ExprString(arg.Type)] {
						t.Errorf("%s: backend:set-changed emitted as %s, not attachedbackends.SetChange", fset.Position(call.Pos()), types.ExprString(arg.Type))
					}
				case *ast.Ident:
					if typ := funcs.paramType(call.Pos(), arg.Name); !setChangeTypeSpellings[typ] {
						t.Errorf("%s: backend:set-changed emitted as %q, which is not a parameter of type attachedbackends.SetChange (got %q)", fset.Position(call.Pos()), arg.Name, typ)
					}
				default:
					t.Errorf("%s: backend:set-changed emitted with an untyped payload", fset.Position(call.Pos()))
				}
				return true
			})
		}
		if dir != setChangePackageDir && sites == 0 {
			t.Errorf("%s: no emit of eventchan.BackendSetChanged found; the scan would pass vacuously", dir)
		}
	}
}

// literalActionProblem names what is wrong with a SetChange literal whose
// Action (or Reason) is spelled by hand, or "" when every field names a
// constant.
func literalActionProblem(lit *ast.CompositeLit) string {
	for _, element := range lit.Elts {
		kv, ok := element.(*ast.KeyValueExpr)
		if !ok {
			return "SetChange literal uses positional fields; name them so the action is visibly a constant"
		}
		key := types.ExprString(kv.Key)
		if key != "Action" && key != "Reason" {
			continue
		}
		if _, isLiteral := kv.Value.(*ast.BasicLit); isLiteral {
			return fmt.Sprintf("SetChange.%s is a bare string; use the attachedbackends constant", key)
		}
	}
	return ""
}

// paramScopes is every function in one file with its parameter types, so
// an identifier at an emit site can be traced to the type it was declared
// with. Innermost function wins, which is what a closure's parameter is.
type paramScopes []struct {
	pos, end token.Pos
	params   map[string]string
}

func functionParams(file *ast.File) paramScopes {
	var scopes paramScopes
	record := func(n ast.Node, fields *ast.FieldList) {
		if fields == nil {
			return
		}
		params := map[string]string{}
		for _, field := range fields.List {
			for _, name := range field.Names {
				params[name.Name] = types.ExprString(field.Type)
			}
		}
		scopes = append(scopes, struct {
			pos, end token.Pos
			params   map[string]string
		}{n.Pos(), n.End(), params})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			record(fn, fn.Type.Params)
		case *ast.FuncLit:
			record(fn, fn.Type.Params)
		}
		return true
	})
	return scopes
}

func (s paramScopes) paramType(at token.Pos, name string) string {
	best := ""
	var bestPos token.Pos
	for _, scope := range s {
		if at < scope.pos || at > scope.end {
			continue
		}
		if typ, ok := scope.params[name]; ok && scope.pos >= bestPos {
			best, bestPos = typ, scope.pos
		}
	}
	return best
}

// productionGoFiles lists one package directory's non-test Go sources.
func productionGoFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	for _, path := range reporoot.Files(t, dir, "*.go") {
		if !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
	}
	return files
}
