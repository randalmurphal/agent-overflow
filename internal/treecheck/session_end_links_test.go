package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"strings"
	"testing"
)

// linkReleasingWrites are the store writes that end sessions and return the
// threads whose links they released, with that result's position.
var linkReleasingWrites = map[string]int{
	"RevokeSession":               1,
	"RevokeDevice":                0, // DeviceRevocation.ReleasedThreads
	"RevokeDeviceWithOwn":         0, // DeviceRevocation.ReleasedThreads
	"DeleteDevice":                1,
	"MergeOwnDevices":             2,
	"RetireOwnIntroductions":      1,
	"DeleteSessionsExpiredBefore": 1,
}

// sessionCoreDir is the one package that may call a link-releasing write:
// the session core, which hands what it released to OnLinksReleased.
const sessionCoreDir = "internal/identity"

// sessionEndLinksCheck: no caller outside the store drops what a session
// end released. Every call to one of linkReleasingWrites, in the session
// core and in the app, keeps the released threads in a variable (which the
// compiler then requires it to use), and only the session core makes such a
// call.
func sessionEndLinksCheck() goFileCheck {
	calls := 0
	var problems []string
	return goFileCheck{
		name: "NoCallerDropsTheThreadsASessionEndReleased",
		visit: func(_ *token.FileSet, rel string, file *ast.File) {
			dir := path.Dir(rel)
			if dir != sessionCoreDir && dir != "internal/app" || strings.HasSuffix(rel, "_test.go") {
				return
			}
			ast.Inspect(file, func(node ast.Node) bool {
				assign, isAssign := node.(*ast.AssignStmt)
				var call *ast.CallExpr
				if isAssign && len(assign.Rhs) == 1 {
					call, _ = assign.Rhs[0].(*ast.CallExpr)
				}
				if expr, ok := node.(*ast.ExprStmt); ok {
					call, _ = expr.X.(*ast.CallExpr)
				}
				if call == nil {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				position, releases := linkReleasingWrites[selector.Sel.Name]
				if !releases || !storeReceiver(selector.X) {
					return true
				}
				calls++
				if dir != sessionCoreDir {
					problems = append(problems, fmt.Sprintf("%s calls store.%s outside the session core, which hands what it released to OnLinksReleased", rel, selector.Sel.Name))
					return true
				}
				if !isAssign || len(assign.Lhs) <= position {
					problems = append(problems, fmt.Sprintf("%s drops what store.%s released", rel, selector.Sel.Name))
					return true
				}
				if ident, ok := assign.Lhs[position].(*ast.Ident); ok && ident.Name == "_" {
					problems = append(problems, fmt.Sprintf("%s discards what store.%s released", rel, selector.Sel.Name))
				}
				return true
			})
		},
		report: func(t *testing.T) {
			for _, problem := range problems {
				t.Error(problem)
			}
			if calls < len(linkReleasingWrites) {
				t.Fatalf("found %d calls of the %d link-releasing writes; the scan no longer sees them", calls, len(linkReleasingWrites))
			}
		},
	}
}

// storeReceiver reports whether x names a store: s.store, a.store or st.
func storeReceiver(x ast.Expr) bool {
	switch x := x.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == "store"
	case *ast.Ident:
		return x.Name == "st" || x.Name == "store"
	}
	return false
}
