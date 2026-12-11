package treecheck

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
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

const settingsImportPath = "agent-overflow/internal/settings"

// settingsWithoutExternalGoReader lists the only exported fields on
// settings.Settings that do not have a direct or accessor-based non-test Go
// reader outside internal/settings. Every other key in settings.Settings MUST
// be read by Go; purely frontend UI preferences belong in the TS-owned
// ClientPreferences document persisted via GetClientPreferences /
// SetClientPreferences.
var settingsWithoutExternalGoReader = map[string]string{
	"SchemaVersion":    "on-disk settings.json $schemaVersion bookkeeping owned by internal/settings",
	"ClaudeTUIEnabled": "TierHost host-capability toggle surfaced to clients alongside ClaudeEnabled/CodexEnabled/AgyEnabled",
}

// settingsNonProductionReaderPaths lists non-_test.go files that exist only
// for test harness / codegen support and must not count as production Go
// readers of settings.Settings fields.
var settingsNonProductionReaderPaths = []string{
	"internal/boot/harness.go",
	"internal/harnessrpc/",
	"internal/settings/gendefaults/",
}

// TestSettingsFieldsHaveGoReaders type-checks internal/settings and every
// production package in the module that imports it (sharing the package export
// list with TestThreadUpdatedFramesComeFromTheAnnouncer) to prove that every
// exported field on settings.Settings has a non-test production Go reader
// outside internal/settings (either a direct non-LHS .Field read or a call to
// an exported Settings method that reads .Field).
func TestSettingsFieldsHaveGoReaders(t *testing.T) {
	t.Parallel()
	reporoot.ObserveGoSources(t)
	root := reporoot.Dir(t)
	pkgs := cachedPackagesWithExports(t, root)

	exports := map[string]string{}
	var settingsPkg *listedPackage
	var modulePkgs []listedPackage
	for i := range pkgs {
		pkg := pkgs[i]
		exports[pkg.ImportPath] = pkg.Export
		if pkg.ImportPath == settingsImportPath {
			settingsPkg = &pkgs[i]
			continue
		}
		if pkg.Module == nil || !pkg.Module.Main {
			continue
		}
		if strings.HasPrefix(pkg.ImportPath, settingsImportPath+"/") {
			continue
		}
		modulePkgs = append(modulePkgs, pkg)
	}
	if settingsPkg == nil {
		t.Fatalf("go list did not return %s", settingsImportPath)
	}

	imp := importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		exportPath, ok := exports[path]
		if !ok || exportPath == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(exportPath)
	})

	// 1. Type-check internal/settings to get every exported field on Settings
	// and which fields each exported Settings method reads (ignoring LHS writes).
	settingsTypesPkg, settingsFiles, settingsInfo, _ := typeCheckListedPackage(t, *settingsPkg, imp)
	settingsObj := settingsTypesPkg.Scope().Lookup("Settings")
	if settingsObj == nil {
		t.Fatal("settings.Settings type not found")
	}
	settingsStruct, ok := settingsObj.Type().Underlying().(*types.Struct)
	if !ok {
		t.Fatalf("settings.Settings is %T, want struct", settingsObj.Type().Underlying())
	}
	declaredFields := map[string]bool{}
	for i := range settingsStruct.NumFields() {
		field := settingsStruct.Field(i)
		if field.Exported() {
			declaredFields[field.Name()] = true
		}
	}

	methodReads := map[string]map[string]bool{}
	for _, file := range settingsFiles {
		lhsWrites := pureAssignLHSSet(file)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || !ast.IsExported(fn.Name.Name) {
				continue
			}
			fnObj, ok := settingsInfo.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}
			sig, ok := fnObj.Type().(*types.Signature)
			if !ok || sig.Recv() == nil || !isSettingsNamedType(sig.Recv().Type()) {
				continue
			}
			reads := methodReads[fn.Name.Name]
			if reads == nil {
				reads = map[string]bool{}
				methodReads[fn.Name.Name] = reads
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				selExpr, ok := n.(*ast.SelectorExpr)
				if !ok || lhsWrites[selExpr] {
					return true
				}
				if sel := settingsInfo.Selections[selExpr]; sel != nil && sel.Kind() == types.FieldVal && isSettingsNamedType(sel.Recv()) {
					reads[sel.Obj().Name()] = true
				}
				return true
			})
		}
	}

	// 2. Type-check every main-module production package (including the root
	// package) that imports internal/settings, excluding harness/codegen files
	// and pure LHS field writes.
	readFields := map[string]bool{}
	for _, listed := range modulePkgs {
		if !packageImportsSettings(t, listed) {
			continue
		}
		_, files, info, fset := typeCheckListedPackage(t, listed, imp)
		for _, file := range files {
			relPath := relativeToRoot(root, fset.File(file.Pos()).Name())
			if isNonProductionReaderPath(relPath) {
				continue
			}
			lhsWrites := pureAssignLHSSet(file)
			ast.Inspect(file, func(n ast.Node) bool {
				selExpr, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				sel := info.Selections[selExpr]
				if sel == nil || !isSettingsNamedType(sel.Recv()) {
					return true
				}
				switch sel.Kind() {
				case types.FieldVal:
					if !lhsWrites[selExpr] {
						readFields[sel.Obj().Name()] = true
					}
				case types.MethodVal, types.MethodExpr:
					for field := range methodReads[sel.Obj().Name()] {
						readFields[field] = true
					}
				}
				return true
			})
		}
	}

	var unread []string
	for field := range declaredFields {
		if readFields[field] {
			continue
		}
		if _, allowed := settingsWithoutExternalGoReader[field]; allowed {
			continue
		}
		unread = append(unread, field)
	}
	if len(unread) > 0 {
		sort.Strings(unread)
		t.Errorf("settings.Settings fields with no non-test production Go reader outside internal/settings "+
			"(move UI-only preferences to frontend ClientPreferences, or wire a Go reader):\n  %s",
			strings.Join(unread, "\n  "))
	}

	var stale []string
	for field := range settingsWithoutExternalGoReader {
		if !declaredFields[field] {
			stale = append(stale, field+" (no longer on Settings)")
		} else if readFields[field] {
			stale = append(stale, field+" (now has an external Go reader)")
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("settingsWithoutExternalGoReader contains stale entries; remove them:\n  %s",
			strings.Join(stale, "\n  "))
	}
}

func packageImportsSettings(t *testing.T, listed listedPackage) bool {
	t.Helper()
	fset := token.NewFileSet()
	for _, name := range listed.GoFiles {
		file, err := parser.ParseFile(fset, filepath.Join(listed.Dir, name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports %s/%s: %v", listed.ImportPath, name, err)
		}
		if importAlias(file, settingsImportPath) != "" {
			return true
		}
	}
	return false
}

func pureAssignLHSSet(file *ast.File) map[*ast.SelectorExpr]bool {
	writes := map[*ast.SelectorExpr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Tok != token.ASSIGN {
			return true
		}
		for _, lhs := range assign.Lhs {
			if sel, ok := lhs.(*ast.SelectorExpr); ok {
				writes[sel] = true
			}
		}
		return true
	})
	return writes
}

func relativeToRoot(root, absPath string) string {
	rel, err := filepath.Rel(root, absPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

func isNonProductionReaderPath(rel string) bool {
	for _, prefix := range settingsNonProductionReaderPaths {
		if rel == prefix || strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

func typeCheckListedPackage(t *testing.T, listed listedPackage, imp types.Importer) (*types.Package, []*ast.File, *types.Info, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	paths := listed.CompiledGoFiles
	if len(paths) == 0 {
		for _, name := range listed.GoFiles {
			paths = append(paths, filepath.Join(listed.Dir, name))
		}
	}
	files := make([]*ast.File, 0, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(listed.Dir, path)
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s (%s): %v", listed.ImportPath, path, err)
		}
		files = append(files, file)
	}
	info := &types.Info{
		Defs:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	cfg := types.Config{Importer: imp}
	pkg, err := cfg.Check(listed.ImportPath, fset, files, info)
	if err != nil {
		t.Fatalf("typecheck %s: %v", listed.ImportPath, err)
	}
	return pkg, files, info, fset
}

func isSettingsNamedType(typ types.Type) bool {
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == settingsImportPath && named.Obj().Name() == "Settings"
}
