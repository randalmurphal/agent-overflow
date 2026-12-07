package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"strconv"
	"strings"
	"testing"
)

// contextRoots are the process entry points, which start the contexts the
// rest of the tree receives and so may call context.Background freely.
var contextRoots = []struct{ pattern, why string }{
	{"main*.go", "the agent-overflow executable's dispatch and boot"},
	{"cmd/*/main*.go", "each helper command's entry point"},
	{"cmd/ao-harness/cmd_*.go", "the harness CLI's subcommands, each run from main"},
	{"internal/aocli/*.go", "CLI subcommands the executable dispatches to before any App exists"},
}

// contextBackgroundBudgetCheck freezes context.Background in production Go
// files outside contextRoots and forbids context.TODO everywhere. Each file
// may hold at most its budget; a file below its budget must lower it. Both
// calls and function values (deps.Now = context.Background) count.
func contextBackgroundBudgetCheck() goFileCheck {
	background := map[string][]int{} // path -> line of each site
	var todos []string
	rootMatches := make([]int, len(contextRoots))
	return goFileCheck{
		name: "ContextBackgroundDoesNotGrow",
		visit: func(fset *token.FileSet, file string, f *ast.File) {
			if strings.HasSuffix(file, "_test.go") || strings.Contains(file, "/testdata/") || strings.HasPrefix(file, "internal/testutil/") {
				return
			}
			bg, todo := contextBackgroundSites(f)
			for _, site := range todo {
				todos = append(todos, fmt.Sprintf("%s:%d", file, fset.Position(site).Line))
			}
			for i, root := range contextRoots {
				if ok, _ := path.Match(root.pattern, file); ok {
					rootMatches[i]++
					return
				}
			}
			for _, site := range bg {
				background[file] = append(background[file], fset.Position(site).Line)
			}
		},
		report: func(t *testing.T) {
			for i, root := range contextRoots {
				if rootMatches[i] == 0 {
					t.Errorf("context root %q matches no production Go file; remove it", root.pattern)
				}
			}
			if len(todos) > 0 {
				t.Errorf("context.TODO in production code: %s. Take the caller's context instead", strings.Join(todos, ", "))
			}
			for file, lines := range background {
				budget := contextBackgroundBudgets[file]
				if len(lines) > budget {
					sites := make([]string, len(lines))
					for i, line := range lines {
						sites[i] = fmt.Sprintf("%s:%d", file, line)
					}
					t.Errorf("%s: %d context.Background sites exceed budget %d (%s). "+
						"A bound method takes a leading ctx context.Context; work that outlives a call "+
						"derives from the App's lifeCtx() or the service's injected lifetime context; "+
						"work after a commit that must finish under shutdown runs on "+
						"context.WithTimeout(context.WithoutCancel(ctx), bound). "+
						"A site moved here from another file brings that file's budget with it",
						file, len(lines), budget, strings.Join(sites, ", "))
				}
				if len(lines) < budget {
					t.Errorf("%s: %d context.Background sites below budget %d; lower or remove the entry",
						file, len(lines), budget)
				}
			}
			for file, budget := range contextBackgroundBudgets {
				if _, ok := background[file]; !ok {
					t.Errorf("%s: no context.Background site left (budget %d); remove the entry", file, budget)
				}
			}
		},
	}
}

// contextBackgroundSites returns the position of every reference to
// context.Background and context.TODO in file, through the name file
// imports package context by.
func contextBackgroundSites(file *ast.File) (background, todo []token.Pos) {
	name := ""
	for _, spec := range file.Imports {
		if p, _ := strconv.Unquote(spec.Path.Value); p == "context" {
			name = "context"
			if spec.Name != nil {
				name = spec.Name.Name
			}
		}
	}
	if name == "" || name == "_" || name == "." {
		return nil, nil
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != name {
			return true
		}
		switch sel.Sel.Name {
		case "Background":
			background = append(background, sel.Pos())
		case "TODO":
			todo = append(todo, sel.Pos())
		}
		return true
	})
	return background, todo
}

func TestCountContextBackground(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		src              string
		background, todo int
	}{
		{"call", `package p; import "context"; func f() { _ = context.Background() }`, 1, 0},
		{"function value", `package p; import "context"; var now = context.Background`, 1, 0},
		{"nested call counted once", `package p; import "context"; func f() { context.WithCancel(context.Background()) }`, 1, 0},
		{"todo", `package p; import "context"; func f() { _ = context.TODO() }`, 0, 1},
		{"aliased", `package p; import stdctx "context"; func f() { _ = stdctx.Background(); _ = stdctx.TODO() }`, 1, 1},
		{"shadowed by an alias", `package p; import stdctx "context"; func f() { _ = context.Background() }`, 0, 0},
		{"another package named context", `package p; import "other/context"; func f() { _ = context.Background() }`, 0, 0},
		{"no import", `package p; func f() { _ = context.Background() }`, 0, 0},
		{"other context functions", `package p; import "context"; func f(ctx context.Context) { context.WithoutCancel(ctx) }`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			background, todo := contextBackgroundSites(file)
			if len(background) != tc.background || len(todo) != tc.todo {
				t.Fatalf("contextBackgroundSites = %d background, %d todo; want %d, %d",
					len(background), len(todo), tc.background, tc.todo)
			}
		})
	}
}
