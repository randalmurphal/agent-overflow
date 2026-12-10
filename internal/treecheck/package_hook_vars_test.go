package treecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
)

// packageHookVarsCheck freezes the package-level variables of function type
// in production code: hooks a test swaps by assigning the variable, which
// keeps the tests that do it serial and leaks the swap into every other
// test in the package. Inject the function instead: a field on the owning
// struct that falls back to the production implementation when nil, or a
// parameter of an unexported function the exported one calls with the
// production value. An entry leaves packageHookVarsAllowed once its
// variable is gone; the list never grows.
func packageHookVarsCheck() goFileCheck {
	hooks := newPackageHookVars()
	return goFileCheck{
		name: "PackageHookVarsDoNotGrow",
		visit: func(_ *token.FileSet, path string, file *ast.File) {
			hooks.visit(path, file)
		},
		report: func(t *testing.T) {
			found := hooks.resolve()
			for _, site := range found {
				if !packageHookVarsAllowed[site] {
					t.Errorf("%s is a package-level variable of function type. Inject the function as a field "+
						"of its owner, defaulting to the production implementation when nil, or as a parameter of "+
						"an unexported function the exported one calls", site)
				}
			}
			for site := range packageHookVarsAllowed {
				if !slices.Contains(found, site) {
					t.Errorf("%s is no longer a package-level function variable; remove it from packageHookVarsAllowed", site)
				}
			}
		},
	}
}

// packageHookVars collects, per package directory, what decides whether a
// package-level variable holds a function: the package's top-level
// functions and function types, the candidate variables of its production
// files, and assignments to them anywhere in the tree, tests included: a
// bare name in its own package, pkg.Name from any other. The tree is
// parsed without type information, so a variable initialized from another
// package's identifier counts when that identifier is a function of a
// package in this module, or when some file assigns the variable a
// function.
type packageHookVars struct {
	funcs     map[string]map[string]bool // scope -> top-level function names
	funcTypes map[string]map[string]bool // scope -> names of `type T func(...)`
	vars      []hookVarCandidate
	assigned  map[string][]hookAssign // dir + " " + name -> what is assigned to it
}

// hookAssign is one right-hand side assigned to a package-level name, with
// the scope (funcs key) and imports of the file the assignment is in.
type hookAssign struct {
	rhs     ast.Expr
	scope   string
	imports map[string]string
}

type hookVarCandidate struct {
	site, dir, name string
	// fn is set when the declaration alone shows a function: a function
	// type or a function literal.
	fn bool
	// ref is an uncalled identifier or pkg.Name the variable is set to;
	// typ is the variable's declared named type.
	ref, typ ast.Expr
	imports  map[string]string // local import name -> path
}

const modulePrefix = "agent-overflow/"

func newPackageHookVars() *packageHookVars {
	return &packageHookVars{
		funcs:     map[string]map[string]bool{},
		funcTypes: map[string]map[string]bool{},
		assigned:  map[string][]hookAssign{},
	}
}

func (h *packageHookVars) visit(file string, f *ast.File) {
	if strings.Contains(file, "/testdata/") {
		return
	}
	dir := path.Dir(file)
	// An external test package shares its directory but not its scope: its
	// functions and bare names are its own, and it reaches the package
	// under test only through pkg.Name.
	scope := dir
	external := strings.HasSuffix(f.Name.Name, "_test")
	if external {
		scope = dir + " (external test)"
	}
	isTest := strings.HasSuffix(file, "_test.go")
	imports := map[string]string{}
	for _, spec := range f.Imports {
		if p, local := importName(spec); local != "_" && local != "." {
			imports[local] = p
		}
	}
	for _, decl := range f.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Recv == nil {
				setIn(h.funcs, scope, decl.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if _, ok := spec.Type.(*ast.FuncType); ok {
						setIn(h.funcTypes, scope, spec.Name.Name)
					}
				case *ast.ValueSpec:
					if decl.Tok == token.VAR && !isTest && !external {
						h.addVars(file, dir, spec, imports)
					}
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, lhs := range assign.Lhs {
			var key string
			switch lhs := lhs.(type) {
			case *ast.Ident:
				key = scope + " " + lhs.Name
			case *ast.SelectorExpr:
				pkg, ok := lhs.X.(*ast.Ident)
				if !ok {
					continue
				}
				importPath, ok := imports[pkg.Name]
				if !ok || !strings.HasPrefix(importPath, modulePrefix) {
					continue
				}
				key = strings.TrimPrefix(importPath, modulePrefix) + " " + lhs.Sel.Name
			default:
				continue
			}
			h.assigned[key] = append(h.assigned[key], hookAssign{assign.Rhs[i], scope, imports})
		}
		return true
	})
}

func (h *packageHookVars) addVars(file, dir string, spec *ast.ValueSpec, imports map[string]string) {
	for i, name := range spec.Names {
		if name.Name == "_" {
			continue
		}
		c := hookVarCandidate{site: file + ":" + name.Name, dir: dir, name: name.Name, imports: imports}
		switch typ := spec.Type.(type) {
		case *ast.FuncType:
			c.fn = true
		case *ast.Ident, *ast.SelectorExpr:
			c.typ = typ
		}
		if i < len(spec.Values) {
			switch value := ast.Unparen(spec.Values[i]).(type) {
			case *ast.FuncLit:
				c.fn = true
			case *ast.Ident, *ast.SelectorExpr:
				c.ref = value
			}
		}
		h.vars = append(h.vars, c)
	}
}

// resolve returns the site, path:name, of every production package-level
// variable that holds a function.
func (h *packageHookVars) resolve() []string {
	var sites []string
	for _, c := range h.vars {
		if h.isFunc(c) {
			sites = append(sites, c.site)
		}
	}
	slices.Sort(sites)
	return sites
}

func (h *packageHookVars) isFunc(c hookVarCandidate) bool {
	if c.fn {
		return true
	}
	if id, ok := c.typ.(*ast.Ident); ok && h.funcTypes[c.dir][id.Name] {
		return true
	}
	if c.ref != nil && h.namesFunc(c.dir, c.ref, c.imports) {
		return true
	}
	if c.ref == nil && c.typ == nil {
		return false
	}
	for _, assign := range h.assigned[c.dir+" "+c.name] {
		switch rhs := ast.Unparen(assign.rhs).(type) {
		case *ast.FuncLit:
			return true
		case *ast.Ident, *ast.SelectorExpr:
			if h.namesFunc(assign.scope, rhs, assign.imports) {
				return true
			}
		}
	}
	return false
}

// namesFunc reports whether expr, an identifier or pkg.Name, names a
// top-level function of dir's package or of a package in this module.
func (h *packageHookVars) namesFunc(dir string, expr ast.Expr, imports map[string]string) bool {
	switch expr := expr.(type) {
	case *ast.Ident:
		return h.funcs[dir][expr.Name]
	case *ast.SelectorExpr:
		pkg, ok := expr.X.(*ast.Ident)
		if !ok {
			return false
		}
		importPath, ok := imports[pkg.Name]
		if !ok || !strings.HasPrefix(importPath, modulePrefix) {
			return false
		}
		return h.funcs[strings.TrimPrefix(importPath, modulePrefix)][expr.Sel.Name]
	}
	return false
}

func setIn(m map[string]map[string]bool, key, name string) {
	if m[key] == nil {
		m[key] = map[string]bool{}
	}
	m[key][name] = true
}

func TestPackageHookVarsClassification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		files map[string]string // path -> source
		want  []string
	}{
		{"function literal", map[string]string{
			"internal/p/p.go": `package p; var hook = func() {}`,
		}, []string{"internal/p/p.go:hook"}},
		{"function type", map[string]string{
			"internal/p/p.go": `package p; var hook func(string) error`,
		}, []string{"internal/p/p.go:hook"}},
		{"named function type", map[string]string{
			"internal/p/p.go": `package p; type probe func() bool; var hook probe`,
		}, []string{"internal/p/p.go:hook"}},
		{"same-package function in another file", map[string]string{
			"internal/p/p.go": `package p; var hook = real`,
			"internal/p/q.go": `package p; func real() {}`,
		}, []string{"internal/p/p.go:hook"}},
		{"module function", map[string]string{
			"internal/p/p.go": `package p; import "agent-overflow/internal/q"; var hook = q.Real`,
			"internal/q/q.go": `package q; func Real() {}`,
		}, []string{"internal/p/p.go:hook"}},
		{"aliased module function", map[string]string{
			"internal/p/p.go": `package p; import other "agent-overflow/internal/q"; var hook = other.Real`,
			"internal/q/q.go": `package q; func Real() {}`,
		}, []string{"internal/p/p.go:hook"}},
		{"outside function a test swaps for a literal", map[string]string{
			"internal/p/p.go":      `package p; import "os"; var hook = os.UserHomeDir`,
			"internal/p/p_test.go": `package p; func f() { hook = func() (string, error) { return "", nil } }`,
		}, []string{"internal/p/p.go:hook"}},
		{"outside function a test swaps for a named function", map[string]string{
			"internal/p/p.go":      `package p; import "os"; var hook = os.UserHomeDir`,
			"internal/p/p_test.go": `package p; func fake() (string, error) { return "", nil }; func f() { hook = fake }`,
		}, []string{"internal/p/p.go:hook"}},
		{"outside function another package's test swaps", map[string]string{
			"internal/nearby/types.go": `package nearby; import "net"; var Interfaces = net.Interfaces`,
			"internal/app/app_test.go": `package app; import ("net"; "agent-overflow/internal/nearby"); func f() { nearby.Interfaces = func() ([]net.Interface, error) { return nil, nil } }`,
		}, []string{"internal/nearby/types.go:Interfaces"}},
		{"outside function another package's test swaps through an alias", map[string]string{
			"internal/nearby/types.go": `package nearby; import "net"; var Interfaces = net.Interfaces`,
			"internal/app/app_test.go": `package app; import ("net"; nb "agent-overflow/internal/nearby"); func fake() ([]net.Interface, error) { return nil, nil }; func f() { nb.Interfaces = fake }`,
		}, []string{"internal/nearby/types.go:Interfaces"}},
		{"outside function its external test package swaps", map[string]string{
			"internal/nearby/types.go":      `package nearby; import "net"; var Interfaces = net.Interfaces`,
			"internal/nearby/types_test.go": `package nearby_test; import ("net"; "agent-overflow/internal/nearby"); func f() { nearby.Interfaces = func() ([]net.Interface, error) { return nil, nil } }`,
		}, []string{"internal/nearby/types.go:Interfaces"}},
		{"another package's value swapped", map[string]string{
			"internal/q/q.go":      `package q; import "time"; var Wait = time.Second`,
			"internal/p/p_test.go": `package p; import ("time"; "agent-overflow/internal/q"); func f() { q.Wait = time.Millisecond }`,
		}, nil},
		{"same name in another package", map[string]string{
			"internal/nearby/types.go": `package nearby; import "net"; var Interfaces = net.Interfaces`,
			"internal/app/app_test.go": `package app; func f() { Interfaces = func() {} }`,
		}, nil},
		{"external test's own variable of the same name", map[string]string{
			"internal/p/p.go":      `package p; import "os"; var hook = os.UserHomeDir`,
			"internal/p/p_test.go": `package p_test; var hook func(); func f() { hook = func() {} }`,
		}, nil},
		{"outside value", map[string]string{
			"internal/p/p.go":      `package p; import "time"; var wait = time.Second`,
			"internal/p/p_test.go": `package p; import "time"; func f() { wait = time.Millisecond }`,
		}, nil},
		{"module variable", map[string]string{
			"internal/p/p.go": `package p; import "agent-overflow/internal/q"; var errGone = q.ErrGone`,
			"internal/q/q.go": `package q; import "errors"; var ErrGone = errors.New("gone")`,
		}, nil},
		{"result of a call", map[string]string{
			"internal/p/p.go": `package p; var table = func() map[string]bool { return nil }()`,
		}, nil},
		{"method", map[string]string{
			"internal/p/p.go": `package p; type T struct{}; func (T) real() {}; var hook = real`,
		}, nil},
		{"test file variable", map[string]string{
			"internal/p/p_test.go": `package p; var hook = func() {}`,
		}, nil},
		{"testdata", map[string]string{
			"internal/p/testdata/p.go": `package p; var hook = func() {}`,
		}, nil},
		{"blank", map[string]string{
			"internal/p/p.go": `package p; var _ = func() {}`,
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hooks := newPackageHookVars()
			fset := token.NewFileSet()
			for _, name := range slices.Sorted(maps.Keys(tc.files)) {
				file, err := parser.ParseFile(fset, name, tc.files[name], parser.SkipObjectResolution)
				if err != nil {
					t.Fatal(err)
				}
				hooks.visit(name, file)
			}
			if got := hooks.resolve(); !slices.Equal(got, tc.want) {
				t.Fatalf("resolve() = %v, want %v", got, tc.want)
			}
		})
	}
}

// packageHookVarsAllowed are the production package-level function
// variables that remain (packageHookVarsCheck). Remove an entry when its
// variable moves to an injected field or parameter; never add one.
var packageHookVarsAllowed = map[string]bool{
	"cmd/agent-overflow-windows/main.go:knownDownloadsFolder":                      true,
	"cmd/agent-overflow-windows/wsl_memory_watchdog_windows.go:openWSLMemoryProbe": true,
	"cmd/ao-harness/cmd_lifecycle_down_force.go:terminateForced":                   true,
	"cmd/ao-harness/launcher_kill.go:queryLauncherProcess":                         true,
	"cmd/ao-harness/launcher_kill.go:runInterop":                                   true,
	"cmd/ao-harness/memory_lease.go:hostGovernorDir":                               true,
	"internal/acmecert/hook.go:runGroup":                                           true,
	"internal/appupdate/manager.go:frameworkRestart":                               true,
	"internal/appupdate/manager.go:newDownloadContext":                             true,
	"internal/attachedbackends/reachability.go:clockWatchNow":                      true,
	"internal/attachedbackends/reachability.go:probeAfter":                         true,
	"internal/attachedbackends/reachability.go:probeNow":                           true,
	"internal/attachment/imagecodec.go:decodeAcquired":                             true,
	"internal/browser/download_staging.go:openingMadeDir":                          true,
	"internal/browser/user_downloads.go:linkDownload":                              true,
	"internal/browser/user_downloads.go:placeHeldFile":                             true,
	"internal/browser/user_downloads.go:renameDownload":                            true,
	"internal/deviceclient/keep_renewed.go:renewSleep":                             true,
	"internal/deviceclient/profile_lock.go:releaseProfileLock":                     true,
	"internal/editor/spawn.go:lookPath":                                            true,
	"internal/editor/spawn.go:observeFastExit":                                     true,
	"internal/editor/spawn.go:startCmd":                                            true,
	"internal/editor/spawn.go:userHomeDir":                                         true,
	"internal/gitdiff/worktree.go:beforeWorktreeHash":                              true,
	"internal/harnessclient/group_members_unix.go:snapshotProcessGroup":            true,
	"internal/harnessclient/launch.go:captureProcessIdentity":                      true,
	"internal/harnessclient/process.go:processAlive":                               true,
	"internal/harnessclient/process.go:verifyProcessIdentity":                      true,
	"internal/harnessclient/process_owned_unix.go:killProcessGroupProbe":           true,
	"internal/harnessclient/process_owned_unix.go:memberGroupIDProbe":              true,
	"internal/harnessclient/process_owned_unix.go:ownedGroupAliveProbe":            true,
	"internal/harnessclient/process_owned_unix.go:signalOwnedGroupProbe":           true,
	"internal/harnessclient/process_owned_windows.go:runTaskkillProbe":             true,
	"internal/harnessclient/process_owned_windows.go:snapshotProcessTree":          true,
	"internal/harness/containment/containment_windows.go:assignProcessToJob":       true,
	"internal/harness/darwinbundle/bundle_darwin.go:runCodesign":                   true,
	"internal/harness/governor/memory_darwin.go:runVMStat":                         true,
	"internal/harness/instanceinfo/process_darwin.go:runProcessCommand":            true,
	"internal/harness/instanceinfo/process_unix.go:readStatFile":                   true,
	"internal/memory/facts.go:openFolder":                                          true,
	"internal/memory/facts.go:openFolderIn":                                        true,
	"internal/nearby/types.go:Interfaces":                                          true,
	"internal/netisolate/tempdir_linux.go:readMemoryLimits":                        true,
	"internal/netisolate/tempdir_linux.go:reservationsDir":                         true,
	"internal/network/network.go:InterfaceAddrs":                                   true,
	"internal/network/network.go:Interfaces":                                       true,
	"internal/ownedtemp/ownedtemp.go:removeEntry":                                  true,
	"internal/provideraccounts/claude_refresh_lock.go:lockHeldForTest":             true,
	"internal/provider/process.go:stopLeftovers":                                   true,
	"internal/store/migrated_template.go:templateBuildOpened":                      true,
	"internal/store/stmt_cache.go:cachedStmtRan":                                   true,
	"internal/terminal/process.go:stopLeftovers":                                   true,
	"internal/workspacefiles/search.go:gitCommand":                                 true,
}
