package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const reporootPath = "agent-overflow/internal/testutil/reporoot"

// wholeTreeReaders are the files outside internal/treecheck that may read
// the whole Go tree, each with the reason it cannot move here. A test that
// reads the tree keys its package's cached result on every Go file, so an
// unrelated edit reruns it, and `make affected` cannot tell which change it
// checks. internal/treecheck reads the tree once for every such check.
var wholeTreeReaders = map[string]string{
	"internal/git/graphql_schema_test.go": "its completeness floor compares the scan with forgeapi.Documents() " +
		"and internal/git's unexported documents as internal/git links them",
	"internal/attachedbackends/profile_lock_tripwire_test.go": "type-checks its own package through a go list child, " +
		"whose result ObserveGoSources keys",
	"internal/attachedbackends/computer_state_tripwire_test.go": "type-checks its own package through a go list child, " +
		"whose result ObserveGoSources keys",
	"internal/testutil/providerpath/providerpath_test.go": "lists every test binary beside the fixture it guards; " +
		"a ci.yml comment names the package",
	"internal/eventgen/main_test.go": "a generator child reads the tree and the result is compared with the " +
		"package's own committed output",
	"internal/constgen/main_test.go": "a generator child reads the tree and the result is compared with the " +
		"package's own committed output",
	"internal/wsllauncher/build_contract_test.go": "a generator child reads the tree and the result is compared with the " +
		"package's own committed output",
}

// wholeTreeReadersCheck keeps whole-tree reads in internal/treecheck. A file
// elsewhere reads the tree when it calls reporoot.GoFiles, reporoot.Walk or
// reporoot.ObserveGoSources, or walks (filepath.WalkDir, filepath.Walk,
// fs.WalkDir) from a root built from reporoot.Dir or reporoot.Path or named
// by a ".." or "../" literal.
func wholeTreeReadersCheck() goFileCheck {
	reads := map[string][]string{}
	return goFileCheck{
		name: "WholeTreeReadsStayInTreecheck",
		visit: func(fset *token.FileSet, rel string, file *ast.File) {
			if strings.HasPrefix(rel, "internal/treecheck/") || strings.HasPrefix(rel, "internal/testutil/reporoot/") {
				return
			}
			for _, call := range wholeTreeReads(file) {
				reads[rel] = append(reads[rel], fmt.Sprintf("%s:%d", rel, fset.Position(call.Pos()).Line))
			}
		},
		report: func(t *testing.T) {
			var unlisted []string
			for rel, sites := range reads {
				if _, listed := wholeTreeReaders[rel]; !listed {
					unlisted = append(unlisted, sites...)
				}
			}
			if len(unlisted) > 0 {
				sort.Strings(unlisted)
				t.Errorf("read the whole Go tree from internal/treecheck: add a goFileCheck to TestEveryGoFile "+
					"(go_tree_test.go), or list this file in wholeTreeReaders with the reason it cannot move:\n  %s",
					strings.Join(unlisted, "\n  "))
			}
			for rel := range wholeTreeReaders {
				if len(reads[rel]) == 0 {
					t.Errorf("wholeTreeReaders lists %s, which no longer reads the whole Go tree; delete the entry", rel)
				}
			}
		},
	}
}

// wholeTreeReads returns the calls in file that read the whole Go tree.
func wholeTreeReads(file *ast.File) []*ast.CallExpr {
	reporoot := importAlias(file, reporootPath)
	filepath := importAlias(file, "path/filepath")
	fs := importAlias(file, "io/fs")
	var found []*ast.CallExpr
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch pkg, name := packageCall(call); {
		case pkg == "":
		case pkg == reporoot && slices.Contains([]string{"GoFiles", "Walk", "ObserveGoSources"}, name):
			found = append(found, call)
		case pkg == filepath && (name == "WalkDir" || name == "Walk"), pkg == fs && name == "WalkDir":
			// Every argument but the visit function names the root.
			for _, arg := range call.Args[:max(len(call.Args)-1, 0)] {
				if namesCheckoutRoot(arg, reporoot) {
					found = append(found, call)
					break
				}
			}
		}
		return true
	})
	return found
}

// packageCall returns the package name and function of a call `pkg.Name(...)`,
// or "" when call is not one.
func packageCall(call *ast.CallExpr) (pkg, name string) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", ""
	}
	return ident.Name, sel.Sel.Name
}

// namesCheckoutRoot reports an expression built from reporoot.Dir or
// reporoot.Path, or holding a ".." or "../" string literal.
func namesCheckoutRoot(expr ast.Expr, reporoot string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if pkg, name := packageCall(n); pkg != "" && pkg == reporoot && (name == "Dir" || name == "Path") {
				found = true
			}
		case *ast.BasicLit:
			if value, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && (value == ".." || strings.HasPrefix(value, "../")) {
				found = true
			}
		}
		return !found
	})
	return found
}
