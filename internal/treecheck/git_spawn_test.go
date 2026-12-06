package treecheck

import (
	"go/ast"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// gitSpawnExempt are the directories whose git children are not the app's
// own: the harness and the test fixtures build and read local repositories.
var gitSpawnExempt = []string{"internal/harness/", "internal/testutil/"}

// gitSpawnCheck is a tripwire, because nothing in the type system stops a
// new exec.Command("git", ...): every package under cmd/ or internal/ that
// names git in an os/exec call must build that child's environment with
// internal/gitenv. internal/git resolves its binary through a policy rather
// than a literal, so its runner is held by its own tests instead.
func gitSpawnCheck() goFileCheck {
	spawns := map[string][]string{} // package dir -> files spawning git
	imports := map[string]bool{}    // package dir -> imports gitenv
	return goFileCheck{
		name: "EveryGitSpawnIsNonInteractive",
		visit: func(_ *token.FileSet, rel string, file *ast.File) {
			if !strings.HasPrefix(rel, "cmd/") && !strings.HasPrefix(rel, "internal/") || strings.HasSuffix(rel, "_test.go") {
				return
			}
			if slices.ContainsFunc(gitSpawnExempt, func(prefix string) bool { return strings.HasPrefix(rel, prefix) }) {
				return
			}
			dir := path.Dir(rel)
			execName := ""
			for _, spec := range file.Imports {
				switch importPath, _ := strconv.Unquote(spec.Path.Value); importPath {
				case "agent-overflow/internal/gitenv":
					imports[dir] = true
				case "os/exec":
					execName = "exec"
					if spec.Name != nil {
						execName = spec.Name.Name
					}
				}
			}
			if execName == "" {
				return
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != execName {
					return true
				}
				for _, arg := range call.Args {
					if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING && lit.Value == `"git"` {
						spawns[dir] = append(spawns[dir], rel)
					}
				}
				return true
			})
		},
		report: func(t *testing.T) {
			// A scan that matches nothing would read as coverage.
			for _, known := range []string{"internal/gitdiff", "internal/workspacefiles"} {
				if len(spawns[known]) == 0 {
					t.Errorf("the scan no longer sees %s spawn git; fix the matcher", known)
				}
			}
			for dir, files := range spawns {
				if !imports[dir] {
					t.Errorf("%s starts git in %v without gitenv.NonInteractive: a remote that needs credentials would open a sign-in prompt", dir, files)
				}
			}
		},
	}
}
