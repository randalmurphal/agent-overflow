package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// frontendScriptPath is a literal naming a frontend script source.
var frontendScriptPath = regexp.MustCompile(`^(\.\./)*frontend/src/.+\.(ts|tsx|svelte|js|mjs)$`)

// frontendSourceReaders are the Go tests that may name a frontend script
// source, each with why it is not a restated Go constant or table. Such a
// value belongs in internal/constgen/specs.go, which generates it into
// frontend/src/lib/generated/; a shared behavior belongs in a JSON vector
// fixture both sides' tests read. The list only shrinks.
var frontendSourceReaders = map[string]string{
	"internal/eventgen/main_test.go": "the generator's own test: compares eventgen's output with the committed " +
		"eventContracts.ts and reads the workflow types eventgen's payload types must name",
	"internal/transport/methods_gen_test.go": "the generator's own test: compares methodgen's output with the " +
		"committed methodRoutes.ts",
	"internal/transport/entity_frontend_gate_test.go": "reads eventgen's generated ENTITY_FILTERED_CHANNELS against " +
		"the policy table's runtime answer, which eventgen's scan of the table does not consult",
	"internal/repotest/android_fixture_unix_test.go": "copies the Android bundle fixture builder's inputs " +
		"into a scratch checkout to run it; compares nothing",
}

// frontendSourceReadsCheck refuses a Go test that names a frontend script
// source outside frontendSourceReaders: a test that reads a TypeScript
// module to compare it with a Go value restates the value with a pattern
// that drifts when either side is reformatted.
func frontendSourceReadsCheck() goFileCheck {
	reads := map[string][]string{}
	return goFileCheck{
		name: "FrontendSourceReadsAreGenerated",
		visit: func(fset *token.FileSet, rel string, file *ast.File) {
			if !strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "internal/treecheck/") {
				return
			}
			for _, pos := range frontendSourceNames(file) {
				reads[rel] = append(reads[rel], fmt.Sprintf("%s:%d", rel, fset.Position(pos).Line))
			}
		},
		report: func(t *testing.T) {
			var unlisted []string
			for rel, sites := range reads {
				if _, listed := frontendSourceReaders[rel]; !listed {
					unlisted = append(unlisted, sites...)
				}
			}
			if len(unlisted) > 0 {
				sort.Strings(unlisted)
				t.Errorf("a Go test names a frontend script source. Generate the Go constant or table into the "+
					"frontend with internal/constgen (specs.go) and import it there, or share a JSON vector "+
					"fixture, rather than reading the TypeScript:\n  %s", strings.Join(unlisted, "\n  "))
			}
			for rel := range frontendSourceReaders {
				if len(reads[rel]) == 0 {
					t.Errorf("frontendSourceReaders lists %s, which no longer names a frontend script; delete the entry", rel)
				}
			}
		},
	}
}

// frontendSourceNames returns where file names a frontend script source: a
// string literal that is its slash path, or a call whose string literal
// arguments, joined with "/" in order, are one, however the path is split
// among them (filepath.Join(root, "frontend/src", "lib/a.ts") or
// filepath.Join("..", "frontend", "src", "a.ts")).
func frontendSourceNames(file *ast.File) []token.Pos {
	var found []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BasicLit:
			if value, ok := stringLiteral(n); ok && frontendScriptPath.MatchString(value) {
				found = append(found, n.Pos())
			}
		case *ast.CallExpr:
			var parts []string
			for _, arg := range n.Args {
				if lit, ok := arg.(*ast.BasicLit); ok {
					if value, ok := stringLiteral(lit); ok {
						parts = append(parts, strings.Trim(value, "/"))
					}
				}
			}
			// A single literal is the BasicLit case's to report.
			if len(parts) > 1 && frontendScriptPath.MatchString(strings.Join(parts, "/")) {
				found = append(found, n.Pos())
			}
		}
		return true
	})
	return found
}

func stringLiteral(lit *ast.BasicLit) (string, bool) {
	if lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}

func TestFrontendSourceNamesFindsPathsAndJoins(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "p.go", `package p
import "path/filepath"
const mirror = "../../frontend/src/lib/a.ts"
var joined = filepath.Join("..", "..", "frontend", "src", "lib", "b.svelte")
var split = filepath.Join(reporoot.Dir(t), "frontend/src", "lib/transport/scopes.ts")
var trailing = reporoot.Path(t, "frontend/", "/src/lib/c.mjs")
var fixture = "frontend/src/test/fixtures/v.json"
var message = "frontend/src/lib/a.ts does not say so"
var other = filepath.Join("frontend", "dist", "index.js")
var near = filepath.Join("frontend/src", "test/fixtures/v.json")
`, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(frontendSourceNames(file)); got != 4 {
		t.Fatalf("found %d frontend script names, want the path literal and the three joins", got)
	}
}
