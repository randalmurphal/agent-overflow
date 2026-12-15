package treecheck

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

const (
	appPkgPath   = "agent-overflow/internal/app"
	storePkgPath = "agent-overflow/internal/store"
)

// liveSessionCutFiles are the internal/app files that fork, roll back or
// revert a provider session. Each acts on the live session it was handed
// (store.LiveSession), whose refs belong to the session whose turns it
// counts; a ref read from the thread row could belong to a session the
// caller never checked its turns against.
var liveSessionCutFiles = []string{
	"app_thread_fork*.go",
	"app_agy_fork.go",
	"app_conversation_rollback*.go",
	"app_codex_revert.go",
	"app_revert_and_resend.go",
}

// threadSessionRefs are the store.Thread fields and methods that name a
// provider session.
var threadSessionRefs = map[string]bool{
	"SessionRef": true, "PendingForkRef": true, "PendingForkResumeAt": true,
	"ResolvedSessionRef": true, "GetSessionRef": true, "GetPendingForkRef": true,
}

// TestForkAndRollbackActOnTheLiveSession type-checks internal/app and fails
// on any use of a store.Thread session ref in liveSessionCutFiles.
func TestForkAndRollbackActOnTheLiveSession(t *testing.T) {
	t.Parallel()
	reporoot.ObserveGoSources(t)
	root := reporoot.Dir(t)
	pkgs := cachedPackagesWithExports(t, root)
	exports := map[string]string{}
	var app *listedPackage
	for i := range pkgs {
		exports[pkgs[i].ImportPath] = pkgs[i].Export
		if pkgs[i].ImportPath == appPkgPath {
			app = &pkgs[i]
		}
	}
	if app == nil {
		t.Fatalf("go list did not return %s", appPkgPath)
	}
	imp := importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok || file == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file)
	})
	_, files, info, fset := typeCheckListedPackage(t, *app, imp)
	matched := map[string]bool{}
	var found []string
	for _, file := range files {
		name := filepath.Base(fset.Position(file.Package).Filename)
		pattern := cutFilePattern(name)
		if pattern == "" {
			continue
		}
		matched[pattern] = true
		found = append(found, threadSessionRefUses(fset, file, info)...)
	}
	for _, pattern := range liveSessionCutFiles {
		if !matched[pattern] {
			t.Errorf("liveSessionCutFiles lists %s, which names no file of %s; update the list", pattern, appPkgPath)
		}
	}
	if len(found) > 0 {
		sort.Strings(found)
		t.Errorf("a fork, rollback or revert reads a session ref off the thread row; take it from the store.LiveSession the operation checked its turns against:\n  %s",
			strings.Join(found, "\n  "))
	}
}

func cutFilePattern(name string) string {
	if strings.HasSuffix(name, "_test.go") {
		return ""
	}
	for _, pattern := range liveSessionCutFiles {
		if ok, _ := filepath.Match(pattern, name); ok {
			return pattern
		}
	}
	return ""
}

// threadSessionRefUses returns each selection of a threadSessionRefs field
// or method on store.Thread in file.
func threadSessionRefUses(fset *token.FileSet, file *ast.File, info *types.Info) []string {
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok || !threadSessionRefs[sel.Sel.Name] {
			return true
		}
		if selection := info.Selections[sel]; selection != nil && isStoreThread(selection.Recv()) {
			found = append(found, fmt.Sprintf("%s: Thread.%s", fset.Position(sel.Sel.Pos()), sel.Sel.Name))
		}
		return true
	})
	return found
}

func isStoreThread(typ types.Type) bool {
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := typ.(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == storePkgPath && named.Obj().Name() == "Thread"
}
