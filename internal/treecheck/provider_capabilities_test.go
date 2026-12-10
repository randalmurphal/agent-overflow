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

// providerKindNames are the provider kinds a comparison is counted against,
// as the internal/provider constants and as their string values.
var providerKindNames = map[string]string{
	"Claude":    "claude",
	"Codex":     "codex",
	"ClaudeTUI": "claude-tui",
	"Agy":       "agy",
}

// providerKindComparisonCheck freezes the comparisons against a provider
// kind in production code outside internal/provider: every == or != with a
// provider.Claude / Codex / ClaudeTUI / Agy operand (or its string value) and
// every switch case naming one. Each file may hold at most its budget; a file
// below its budget must lower it. A provider feature or metadata decision is
// a field or method of provider.Capabilities in
// internal/provider/capabilities.go, read through CapabilitiesForProvider.
// Protocol glue that must name its provider keeps its sites in its budget.
func providerKindComparisonCheck() goFileCheck {
	counts := map[string][]int{} // path -> line of each site
	return goFileCheck{
		name: "ProviderKindComparisonsDoNotGrow",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if strings.HasPrefix(path, "internal/provider/") || strings.HasSuffix(path, "_test.go") ||
				strings.Contains(path, "/testdata/") {
				return
			}
			for _, site := range providerKindComparisons(file) {
				counts[path] = append(counts[path], fset.Position(site).Line)
			}
		},
		report: func(t *testing.T) {
			for path, lines := range counts {
				budget := providerKindComparisonBudgets[path]
				if len(lines) > budget {
					sites := make([]string, len(lines))
					for i, line := range lines {
						sites[i] = fmt.Sprintf("%s:%d", path, line)
					}
					t.Errorf("%s: %d provider-kind comparisons exceed budget %d (%s). "+
						"Name the behavior as a provider.Capabilities field or method in "+
						"internal/provider/capabilities.go and read it through provider.CapabilitiesForProvider. "+
						"A site moved here from another file brings that file's budget with it",
						path, len(lines), budget, strings.Join(sites, ", "))
				}
				if len(lines) < budget {
					t.Errorf("%s: %d provider-kind comparisons below budget %d; lower or remove the entry",
						path, len(lines), budget)
				}
			}
			for path, budget := range providerKindComparisonBudgets {
				if _, ok := counts[path]; !ok {
					t.Errorf("%s: no provider-kind comparison left (budget %d); remove the entry", path, budget)
				}
			}
		},
	}
}

// providerKindComparisons returns the position of every provider-kind
// operand of an == or != and of every switch case expression naming a
// provider kind in file.
func providerKindComparisons(file *ast.File) []token.Pos {
	providerName := ""
	for _, spec := range file.Imports {
		if path, _ := strconv.Unquote(spec.Path.Value); path == "agent-overflow/internal/provider" {
			providerName = "provider"
			if spec.Name != nil {
				providerName = spec.Name.Name
			}
		}
	}
	var sites []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if n.Op != token.EQL && n.Op != token.NEQ {
				return true
			}
			if isProviderKind(n.X, providerName) || isProviderKind(n.Y, providerName) {
				sites = append(sites, n.Pos())
			}
		case *ast.CaseClause:
			for _, expr := range n.List {
				if isProviderKind(expr, providerName) {
					sites = append(sites, expr.Pos())
				}
			}
		}
		return true
	})
	return sites
}

// isProviderKind reports whether expr is a provider kind constant, its
// string(...) conversion, or a string literal spelling a provider kind.
func isProviderKind(expr ast.Expr, providerName string) bool {
	for {
		if paren, ok := expr.(*ast.ParenExpr); ok {
			expr = paren.X
			continue
		}
		if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 {
			if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "string" {
				expr = call.Args[0]
				continue
			}
		}
		break
	}
	switch expr := expr.(type) {
	case *ast.BasicLit:
		if expr.Kind != token.STRING {
			return false
		}
		value, err := strconv.Unquote(expr.Value)
		if err != nil {
			return false
		}
		for _, kind := range providerKindNames {
			if value == kind {
				return true
			}
		}
	case *ast.SelectorExpr:
		pkg, ok := expr.X.(*ast.Ident)
		_, known := providerKindNames[expr.Sel.Name]
		return ok && providerName != "" && pkg.Name == providerName && known
	}
	return false
}

func TestCountProviderKindComparisons(t *testing.T) {
	t.Parallel()
	const header = `package p; import "agent-overflow/internal/provider"; `
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"equal constant", header + `func f(s string) bool { return s == string(provider.Codex) }`, 1},
		{"not equal constant on the left", header + `func f(s string) bool { return string(provider.Agy) != s }`, 1},
		{"typed kind", header + `func f(k provider.ProviderKind) bool { return k == provider.ClaudeTUI }`, 1},
		{"string literal", header + `func f(s string) bool { return s == "claude" }`, 1},
		{"parenthesized", header + `func f(s string) bool { return s == (string(provider.Claude)) }`, 1},
		{"switch cases", header + `func f(s string) { switch s { case string(provider.Claude), string(provider.ClaudeTUI): case "codex": } }`, 3},
		{"two comparisons", header + `func f(s string) bool { return s == string(provider.Codex) || s == string(provider.Agy) }`, 2},
		{"renamed import", `package p; import prov "agent-overflow/internal/provider"; func f(s string) bool { return s == string(prov.Codex) }`, 1},
		{"capability read", header + `func f(s string) bool { return provider.CapabilitiesForProvider(s).SteersActiveTurn }`, 0},
		{"kind as a value", header + `func f() string { return string(provider.Codex) }`, 0},
		{"other selector", header + `func f(k provider.RuntimeMode) bool { return k == provider.RuntimeReadOnly }`, 0},
		{"other package", `package p; import provider "example.com/other"; func f(s string) bool { return s == string(provider.Codex) }`, 0},
		{"other literal", `package p; func f(s string) bool { return s == "claude.json" }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(providerKindComparisons(file)); got != tc.want {
				t.Fatalf("got %d sites, want %d", got, tc.want)
			}
		})
	}
}
