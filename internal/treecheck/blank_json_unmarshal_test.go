package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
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
			for _, site := range discardedErrorSites(file) {
				offenders = append(offenders, fmt.Sprintf("%s: discarded error from JSON unmarshal or sensitive file chmod", fset.Position(site)))
			}
		},
		report: func(t *testing.T) {
			if len(offenders) != 0 {
				t.Errorf("%s", strings.Join(offenders, "\n"))
			}
		},
	}
}

// discardedErrorSites returns each statement of file that discards the
// error of encoding/json's Unmarshal, as a bare call or into a blank
// identifier, or of chmodSensitiveFile into a blank identifier.
func discardedErrorSites(file *ast.File) []token.Pos {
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
	var sites []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		if stmt, ok := n.(*ast.ExprStmt); ok && isJSONUnmarshalCall(stmt.X, jsonNames) {
			sites = append(sites, stmt.Pos())
			return true
		}
		a, ok := n.(*ast.AssignStmt)
		if !ok || len(a.Lhs) != len(a.Rhs) {
			return true
		}
		for i, lhs := range a.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Name != "_" {
				continue
			}
			if isJSONUnmarshalCall(a.Rhs[i], jsonNames) {
				sites = append(sites, a.Pos())
				continue
			}
			if call, ok := ast.Unparen(a.Rhs[i]).(*ast.CallExpr); ok {
				if fn, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && fn.Name == "chmodSensitiveFile" {
					sites = append(sites, a.Pos())
				}
			}
		}
		return true
	})
	return sites
}

// isJSONUnmarshalCall reports whether expr calls encoding/json's Unmarshal
// through one of the names the file imports it by.
func isJSONUnmarshalCall(expr ast.Expr, jsonNames map[string]bool) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fn := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		return fn.Name == "Unmarshal" && jsonNames["."]
	case *ast.SelectorExpr:
		pkg, ok := fn.X.(*ast.Ident)
		return ok && jsonNames[pkg.Name] && fn.Sel.Name == "Unmarshal"
	}
	return false
}

func TestDiscardedErrorSites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"bare unmarshal", `package p; import "encoding/json"; func f(b []byte, v any) { json.Unmarshal(b, v) }`, 1},
		{"blank unmarshal", `package p; import "encoding/json"; func f(b []byte, v any) { _ = json.Unmarshal(b, v) }`, 1},
		{"aliased bare unmarshal", `package p; import stdjson "encoding/json"; func f(b []byte, v any) { stdjson.Unmarshal(b, v) }`, 1},
		{"dot-imported bare unmarshal", `package p; import . "encoding/json"; func f(b []byte, v any) { Unmarshal(b, v) }`, 1},
		{"checked unmarshal", `package p; import "encoding/json"; func f(b []byte, v any) error { if err := json.Unmarshal(b, v); err != nil { return err }; return nil }`, 0},
		{"unmarshal in a condition", `package p; import "encoding/json"; func f(b []byte, v any) bool { return json.Unmarshal(b, v) == nil }`, 0},
		{"another package's unmarshal", `package p; import "other/json"; func f(b []byte, v any) { json.Unmarshal(b, v) }`, 0},
		{"blank sensitive chmod", `package p; func chmodSensitiveFile(string) error { return nil }; func f() { _ = chmodSensitiveFile("x") }`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(discardedErrorSites(file)); got != tc.want {
				t.Fatalf("discardedErrorSites = %d, want %d", got, tc.want)
			}
		})
	}
}
