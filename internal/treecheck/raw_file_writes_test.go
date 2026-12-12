package treecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// rawFileWriteSite is one function that calls os.WriteFile: the file and
// the function, "<package>" for a package-level declaration.
type rawFileWriteSite struct{ file, function string }

// rawFileWriteSites are the production os.WriteFile references left under
// internal/, each with its count and the reason an in-place write is right
// there: scratch, fixture or harness output that a crash may leave torn
// because nothing reads it back across one. The list only shrinks: a site
// that goes lowers or removes its entry. State a later run reads goes
// through atomicfile.Write or WriteJSON, and a workspace file through
// workspacefiles.WriteRegularInRoot.
var rawFileWriteSites = map[rawFileWriteSite]struct {
	count  int
	reason string
}{
	{"internal/boot/harness.go", "isolateHarnessHome"}:                        {1, "the harness home's git identity, written once into a temporary home"},
	{"internal/browser/fake_downloads.go", "fakeProfile.download"}:            {2, "the fake engine's synthetic download bytes"},
	{"internal/compare/prepare_assets.go", "writeManifest"}:                   {1, "the manifest in a comparison run's scratch capsule"},
	{"internal/compare/prepare_capture.go", "collectEvents"}:                  {2, "a comparison run's scratch event stream"},
	{"internal/compare/run_materialize.go", "materialize"}:                    {1, "the identity marker of a comparison run's fresh scratch root"},
	{"internal/harness/containment/containment_linux.go", "writeCgroupValue"}: {1, "a cgroup control file, which the kernel applies as it is written"},
	{"internal/harness/darwinbundle/bundle_darwin.go", "Create"}:              {1, "the harness app bundle's plist, rebuilt every launch"},
	{"internal/harness/darwinbundle/bundle_darwin.go", "copyExecutable"}:      {1, "the harness app bundle's executable, rebuilt every launch"},
	{"internal/harness/gitfixture.go", "writeWorkspaceFiles"}:                 {1, "a harness scenario's fixture repository"},
	{"internal/harnessclient/launch.go", "writeContainmentEvidence"}:          {1, "a harness launch's containment evidence, rewritten every launch"},
	{"internal/harnessrpc/replay.go", "Harness.copyEventSlice"}:               {1, "a harness replay recording"},
	{"internal/harnessrpc/seed.go", "Harness.seedHomeFile"}:                   {1, "a file a harness scenario seeds into its temporary provider home"},
	{"internal/netisolate/gowork_linux.go", "writeGoEnv"}:                     {1, "the Go environment file of one isolated test run's private mount"},
	{"internal/ownedtemp/namespace_linux.go", "KeepForMountNamespace"}:        {1, "a pending marker the function renames into place"},
	{"internal/textgen/textgen.go", "CreateScratchFiles"}:                     {2, "a one-shot generation's scratch schema and output files"},
}

// rawFileWritesCheck counts os.WriteFile references in production files
// under internal/ by file and enclosing function, and holds each to its
// entry in rawFileWriteSites. Generators (package main) write checked-in
// source, which version control keeps.
func rawFileWritesCheck() goFileCheck {
	found := map[rawFileWriteSite][]int{}
	return goFileCheck{
		name: "RawFileWritesDoNotGrow",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if !strings.HasPrefix(path, "internal/") || strings.HasSuffix(path, "_test.go") ||
				strings.Contains(path, "/testdata/") || strings.HasPrefix(path, "internal/testutil/") || file.Name.Name == "main" {
				return
			}
			for function, sites := range rawFileWriteFunctions(file) {
				for _, site := range sites {
					key := rawFileWriteSite{path, function}
					found[key] = append(found[key], fset.Position(site).Line)
				}
			}
		},
		report: func(t *testing.T) {
			for site, lines := range found {
				allowed, ok := rawFileWriteSites[site]
				switch {
				case !ok:
					t.Errorf("%s: %s calls os.WriteFile (lines %v), which can leave a torn file after a crash. "+
						"Write state with atomicfile.Write or WriteJSON and a workspace file with "+
						"workspacefiles.WriteRegularInRoot", site.file, site.function, lines)
				case len(lines) > allowed.count:
					t.Errorf("%s: %s has %d os.WriteFile sites (lines %v), more than its %d", site.file, site.function, len(lines), lines, allowed.count)
				case len(lines) < allowed.count:
					t.Errorf("%s: %s has %d os.WriteFile sites, fewer than its %d; lower the entry", site.file, site.function, len(lines), allowed.count)
				}
			}
			for site := range rawFileWriteSites {
				if _, ok := found[site]; !ok {
					t.Errorf("%s: %s no longer calls os.WriteFile; remove its entry", site.file, site.function)
				}
			}
		},
	}
}

// rawFileWriteFunctions maps each function of file that references
// os.WriteFile, called or as a value, to the position of each reference,
// through the name file imports package os by.
func rawFileWriteFunctions(file *ast.File) map[string][]token.Pos {
	name := importAlias(file, "os")
	if name == "" || name == "_" || name == "." {
		return nil
	}
	sites := map[string][]token.Pos{}
	collect := func(function string, node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "WriteFile" {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == name {
					sites[function] = append(sites[function], sel.Pos())
				}
			}
			return true
		})
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			collect(funcDeclName(fn), fn)
		} else {
			collect("<package>", decl)
		}
	}
	return sites
}

// funcDeclName is a function's name, or a method's as T.M.
func funcDeclName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if index, ok := recv.(*ast.IndexExpr); ok {
		recv = index.X
	}
	return receiverTypeName(recv) + "." + fn.Name.Name
}

// homeFromEnvironmentCheck forbids reading HOME from the environment in
// production code under internal/ and cmd/: os.UserHomeDir is the portable
// answer, and a provider's home comes from its account or session owner.
func homeFromEnvironmentCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "HomeIsNotReadFromTheEnvironment",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if (!strings.HasPrefix(path, "internal/") && !strings.HasPrefix(path, "cmd/")) ||
				strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/testdata/") {
				return
			}
			for _, site := range homeEnvironmentReads(file) {
				offenders = append(offenders, fset.Position(site).String())
			}
		},
		report: func(t *testing.T) {
			if len(offenders) != 0 {
				t.Errorf("HOME read from the environment at %s. Use os.UserHomeDir, or the home the account or session owner supplies",
					strings.Join(offenders, ", "))
			}
		},
	}
}

// homeEnvironmentReads returns the position of each os.Getenv("HOME") and
// os.LookupEnv("HOME") in file, through the name file imports package os by.
func homeEnvironmentReads(file *ast.File) []token.Pos {
	name := importAlias(file, "os")
	if name == "" || name == "_" || name == "." {
		return nil
	}
	var sites []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != name {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if key, err := strconv.Unquote(lit.Value); err != nil || key != "HOME" {
				return true
			}
			sites = append(sites, call.Pos())
		}
		return true
	})
	return sites
}

func TestRawFileWriteFunctions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		want map[string]int
	}{
		{"call", `package p; import "os"; func f() { _ = os.WriteFile("a", nil, 0) }`, map[string]int{"f": 1}},
		{"function value", `package p; import "os"; var write = os.WriteFile`, map[string]int{"<package>": 1}},
		{"in a closure", `package p; import "os"; func f() { g := func() { _ = os.WriteFile("a", nil, 0) }; g() }`, map[string]int{"f": 1}},
		{"method", `package p; import "os"; type T struct{}; func (t *T) M() { _ = os.WriteFile("a", nil, 0); _ = os.WriteFile("b", nil, 0) }`, map[string]int{"T.M": 2}},
		{"generic method", `package p; import "os"; type T[K any] struct{}; func (t T[K]) M() { _ = os.WriteFile("a", nil, 0) }`, map[string]int{"T.M": 1}},
		{"aliased", `package p; import stdos "os"; func f() { _ = stdos.WriteFile("a", nil, 0) }`, map[string]int{"f": 1}},
		{"shadowed by an alias", `package p; import stdos "os"; func f() { _ = os.WriteFile("a", nil, 0) }`, map[string]int{}},
		{"another package named os", `package p; import "other/os"; func f() { _ = os.WriteFile("a", nil, 0) }`, map[string]int{}},
		{"other os functions", `package p; import "os"; func f() { _, _ = os.Create("a") }`, map[string]int{}},
		{"sibling functions apart", `package p; import "os"; func f() { _ = os.WriteFile("a", nil, 0) }; func g() { _ = os.WriteFile("b", nil, 0) }`, map[string]int{"f": 1, "g": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int{}
			for function, sites := range rawFileWriteFunctions(file) {
				got[function] = len(sites)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("rawFileWriteFunctions = %v, want %v", got, tc.want)
			}
			for function, count := range tc.want {
				if got[function] != count {
					t.Fatalf("rawFileWriteFunctions = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestHomeEnvironmentReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"getenv", `package p; import "os"; func f() string { return os.Getenv("HOME") }`, 1},
		{"lookupenv", `package p; import "os"; func f() { _, _ = os.LookupEnv("HOME") }`, 1},
		{"aliased", `package p; import stdos "os"; func f() string { return stdos.Getenv("HOME") }`, 1},
		{"backtick-quoted key", "package p; import \"os\"; func f() string { return os.Getenv(`HOME`) }", 1},
		{"another variable", `package p; import "os"; func f() string { return os.Getenv("HOMEBREW_PREFIX") }`, 0},
		{"non-literal key", `package p; import "os"; const k = "HOME"; func f() string { return os.Getenv(k) }`, 0},
		{"another package named os", `package p; import "other/os"; func f() string { return os.Getenv("HOME") }`, 0},
		{"setenv", `package p; import "os"; func f() { _ = os.Setenv("HOME", "/x") }`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(homeEnvironmentReads(file)); got != tc.want {
				t.Fatalf("homeEnvironmentReads = %d, want %d", got, tc.want)
			}
		})
	}
}
