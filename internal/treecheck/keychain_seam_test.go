package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"
	"testing"
)

// keychainSeamFile is the one file that may exec security(1): the seam that
// keeps test binaries and harness runs away from the developer's real login
// keychain. A call added anywhere else would bypass its testing.Testing()
// guard silently.
const keychainSeamFile = "internal/provideraccounts/claude_keychain.go"

// keychainSeamCheck fails on a `*.Command*("security", ...)` call in any Go
// file, tests included, outside keychainSeamFile.
func keychainSeamCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "NoSecurityCallsOutsideTheKeychainSeam",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if path == keychainSeamFile {
				return
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				literal, ok := call.Args[0].(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING || literal.Value != `"security"` {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if ok && strings.HasPrefix(selector.Sel.Name, "Command") {
					offenders = append(offenders, fmt.Sprintf(
						"%s: exec of security(1) outside the claudeKeychain seam — route it through claude_keychain.go",
						fset.Position(call.Pos())))
				}
				return true
			})
		},
		report: func(t *testing.T) {
			for _, offender := range offenders {
				t.Error(offender)
			}
		},
	}
}
