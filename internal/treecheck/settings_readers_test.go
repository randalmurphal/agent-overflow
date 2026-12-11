package treecheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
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

type settingsListedPackage struct {
	ImportPath      string
	Dir             string
	Export          string
	GoFiles         []string
	CompiledGoFiles []string
	Error           *struct{ Err string }
}

// settingsFieldReadersCheck uses go/types over internal/settings and every
// non-test production package that imports it to prove that every exported
// field on settings.Settings has a non-test Go reader outside
// internal/settings (either a direct .Field selection or a call to an exported
// Settings method that reads .Field).
func settingsFieldReadersCheck() goFileCheck {
	importingDirs := map[string]bool{}

	return goFileCheck{
		name: "SettingsFieldsHaveGoReaders",
		visit: func(_ *token.FileSet, path string, file *ast.File) {
			if strings.HasSuffix(path, "_test.go") {
				return
			}
			if strings.HasPrefix(path, "internal/settings/") {
				return
			}
			if importAlias(file, settingsImportPath) != "" {
				importingDirs[filepath.Dir(path)] = true
			}
		},
		report: func(t *testing.T) {
			patterns := []string{"./internal/settings"}
			for dir := range importingDirs {
				patterns = append(patterns, "./"+filepath.ToSlash(dir))
			}
			sort.Strings(patterns)

			args := append([]string{"list", "-trimpath", "-compiled", "-e", "-json", "-export", "-deps"}, patterns...)
			cmd := exec.Command("go", args...)
			cmd.Dir = reporoot.Dir(t)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("go list: %v\n%s", err, stderr.String())
			}

			exports := map[string]string{}
			targets := map[string]settingsListedPackage{}
			for dec := json.NewDecoder(bytes.NewReader(out)); ; {
				var listed settingsListedPackage
				if err := dec.Decode(&listed); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatalf("decode go list: %v", err)
				}
				if listed.Error != nil {
					t.Fatalf("go list %s: %s", listed.ImportPath, listed.Error.Err)
				}
				exports[listed.ImportPath] = listed.Export
				if listed.ImportPath == settingsImportPath || importingDirs[strings.TrimPrefix(listed.ImportPath, "agent-overflow/")] {
					targets[listed.ImportPath] = listed
				}
			}

			settingsPkg, ok := targets[settingsImportPath]
			if !ok {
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
			// and which fields each exported Settings method reads.
			settingsTypesPkg, settingsFiles, settingsInfo := typeCheckListedPackage(t, settingsPkg, imp)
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
						if !ok {
							return true
						}
						if sel := settingsInfo.Selections[selExpr]; sel != nil && sel.Kind() == types.FieldVal && isSettingsNamedType(sel.Recv()) {
							reads[sel.Obj().Name()] = true
						}
						return true
					})
				}
			}

			// 2. Type-check every production package importing internal/settings and
			// record every direct Settings.<Field> selection and exported method call.
			readFields := map[string]bool{}
			for importPath, listed := range targets {
				if importPath == settingsImportPath {
					continue
				}
				_, _, info := typeCheckListedPackage(t, listed, imp)
				for _, sel := range info.Selections {
					if !isSettingsNamedType(sel.Recv()) {
						continue
					}
					switch sel.Kind() {
					case types.FieldVal:
						readFields[sel.Obj().Name()] = true
					case types.MethodVal, types.MethodExpr:
						for field := range methodReads[sel.Obj().Name()] {
							readFields[field] = true
						}
					}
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
				t.Errorf("settings.Settings fields with no non-test Go reader outside internal/settings "+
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
		},
	}
}

func typeCheckListedPackage(t *testing.T, listed settingsListedPackage, imp types.Importer) (*types.Package, []*ast.File, *types.Info) {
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
	return pkg, files, info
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
