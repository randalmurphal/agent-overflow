package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	pathpkg "path"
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
// provider.Claude / Codex / ClaudeTUI / Agy operand, its string value, or a
// const declared as one of those, and every switch case naming one. Each
// file may hold at most its budget; a file below its budget must lower it.
// A provider feature or metadata decision is a field or method of
// provider.Capabilities in internal/provider/capabilities.go, read through
// CapabilitiesForProvider. Protocol glue that must name its provider keeps
// its sites in its budget.
func providerKindComparisonCheck() goFileCheck {
	collector := newProviderKindCollector()
	return goFileCheck{
		name: "ProviderKindComparisonsDoNotGrow",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if strings.HasPrefix(path, "internal/provider/") || strings.HasSuffix(path, "_test.go") ||
				strings.Contains(path, "/testdata/") {
				return
			}
			collector.visit(fset, path, file)
		},
		report: func(t *testing.T) {
			counts := collector.counts()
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

// providerKindCollector gathers comparison sites file by file. A site whose
// operand names a const counts once every package is seen and that const
// turns out to spell a provider kind.
type providerKindCollector struct {
	aliases map[string]map[string]bool // package directory -> consts spelling a provider kind
	sites   []providerKindSite
}

type providerKindSite struct {
	path   string
	line   int
	direct bool
	refs   []providerKindRef
}

// providerKindRef names a const by the directory of its package.
type providerKindRef struct{ dir, name string }

func newProviderKindCollector() *providerKindCollector {
	return &providerKindCollector{aliases: map[string]map[string]bool{}}
}

func (c *providerKindCollector) visit(fset *token.FileSet, path string, file *ast.File) {
	const module = "agent-overflow/"
	dir := pathpkg.Dir(path)
	providerName := ""
	imported := map[string]string{} // local name -> package directory
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		if !strings.HasPrefix(importPath, module) {
			continue
		}
		name := pathpkg.Base(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if importPath == module+"internal/provider" {
			providerName = name
			continue
		}
		imported[name] = strings.TrimPrefix(importPath, module)
	}
	ref := func(expr ast.Expr) (providerKindRef, bool) {
		switch expr := unwrapStringConversion(expr).(type) {
		case *ast.Ident:
			return providerKindRef{dir: dir, name: expr.Name}, true
		case *ast.SelectorExpr:
			if pkg, ok := expr.X.(*ast.Ident); ok && imported[pkg.Name] != "" {
				return providerKindRef{dir: imported[pkg.Name], name: expr.Sel.Name}, true
			}
		}
		return providerKindRef{}, false
	}
	site := func(pos token.Pos, operands ...ast.Expr) {
		entry := providerKindSite{path: path, line: fset.Position(pos).Line}
		for _, operand := range operands {
			if isProviderKind(operand, providerName) {
				entry.direct = true
			} else if r, ok := ref(operand); ok {
				entry.refs = append(entry.refs, r)
			}
		}
		if entry.direct || len(entry.refs) > 0 {
			c.sites = append(c.sites, entry)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GenDecl:
			if n.Tok != token.CONST {
				return true
			}
			for _, spec := range n.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok || len(value.Values) != len(value.Names) {
					continue
				}
				for i, name := range value.Names {
					if isProviderKind(value.Values[i], providerName) {
						if c.aliases[dir] == nil {
							c.aliases[dir] = map[string]bool{}
						}
						c.aliases[dir][name.Name] = true
					}
				}
			}
		case *ast.BinaryExpr:
			if n.Op == token.EQL || n.Op == token.NEQ {
				site(n.Pos(), n.X, n.Y)
			}
		case *ast.CaseClause:
			for _, expr := range n.List {
				site(expr.Pos(), expr)
			}
		}
		return true
	})
}

// counts returns the line of every site in each file.
func (c *providerKindCollector) counts() map[string][]int {
	counts := map[string][]int{}
	for _, site := range c.sites {
		counted := site.direct
		for _, r := range site.refs {
			counted = counted || c.aliases[r.dir][r.name]
		}
		if counted {
			counts[site.path] = append(counts[site.path], site.line)
		}
	}
	return counts
}

func unwrapStringConversion(expr ast.Expr) ast.Expr {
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
		return expr
	}
}

// isProviderKind reports whether expr is a provider kind constant, its
// string(...) conversion, or a string literal spelling a provider kind.
func isProviderKind(expr ast.Expr, providerName string) bool {
	switch expr := unwrapStringConversion(expr).(type) {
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
		// other is a second file: internal/p/other.go when it is package p,
		// internal/q/q.go when it is package q.
		other string
		want  int
	}{
		{"equal constant", header + `func f(s string) bool { return s == string(provider.Codex) }`, "", 1},
		{"not equal constant on the left", header + `func f(s string) bool { return string(provider.Agy) != s }`, "", 1},
		{"typed kind", header + `func f(k provider.ProviderKind) bool { return k == provider.ClaudeTUI }`, "", 1},
		{"string literal", header + `func f(s string) bool { return s == "claude" }`, "", 1},
		{"parenthesized", header + `func f(s string) bool { return s == (string(provider.Claude)) }`, "", 1},
		{"switch cases", header + `func f(s string) { switch s { case string(provider.Claude), string(provider.ClaudeTUI): case "codex": } }`, "", 3},
		{"two comparisons", header + `func f(s string) bool { return s == string(provider.Codex) || s == string(provider.Agy) }`, "", 2},
		{"renamed import", `package p; import prov "agent-overflow/internal/provider"; func f(s string) bool { return s == string(prov.Codex) }`, "", 1},
		{"capability read", header + `func f(s string) bool { return provider.CapabilitiesForProvider(s).SteersActiveTurn }`, "", 0},
		{"kind as a value", header + `func f() string { return string(provider.Codex) }`, "", 0},
		{"other selector", header + `func f(k provider.RuntimeMode) bool { return k == provider.RuntimeReadOnly }`, "", 0},
		{"other package", `package p; import provider "example.com/other"; func f(s string) bool { return s == string(provider.Codex) }`, "", 0},
		{"other literal", `package p; func f(s string) bool { return s == "claude.json" }`, "", 0},
		{"const alias in a switch", `package p; const providerCodex = "codex"; func f(s string) { switch s { case providerCodex: } }`, "", 1},
		{"const alias compared", `package p; const providerClaude = "claude"; func f(s string) bool { return s == providerClaude }`, "", 1},
		{"const alias of a provider constant", header + `const kind = provider.Codex; func f(k provider.ProviderKind) bool { return k == kind }`, "", 1},
		{"const alias from another file of the package", `package p; func f(s string) bool { return s != providerAgy }`, `package p; const providerAgy = "agy"`, 1},
		{"exported alias from another package", `package p; import "agent-overflow/internal/q"; func f(s string) bool { return s == q.ProviderClaude }`, `package q; const ProviderClaude = "claude"`, 1},
		{"alias and literal in one comparison", `package p; const providerCodex = "codex"; func f() bool { return providerCodex == "codex" }`, "", 1},
		{"other const", `package p; const mode = "auto"; func f(s string) bool { return s == mode }`, "", 0},
		{"variable", `package p; func f(s, kind string) bool { return s == kind }`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			collector := newProviderKindCollector()
			files := map[string]string{"internal/p/p.go": tc.src}
			if strings.HasPrefix(tc.other, "package q") {
				files["internal/q/q.go"] = tc.other
			} else if tc.other != "" {
				files["internal/p/other.go"] = tc.other
			}
			for path, src := range files {
				file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
				if err != nil {
					t.Fatal(err)
				}
				collector.visit(fset, path, file)
			}
			if got := len(collector.counts()["internal/p/p.go"]); got != tc.want {
				t.Fatalf("got %d sites, want %d", got, tc.want)
			}
		})
	}
}
