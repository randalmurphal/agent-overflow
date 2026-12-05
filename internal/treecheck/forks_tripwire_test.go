package treecheck

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// controlSite is the one raw executable write test code may make: the test
// that shows what the hold prevents.
var controlSite = scanSite{
	file: "internal/procutil/forks_linux_test.go",
	fn:   "TestAChildHoldingTheWriteDescriptorMakesTheExecutableBusy",
}

// forksTripwireCheck is a tripwire, because nothing in the type system stops
// test code from calling os.WriteFile with an executable mode. Test code
// writes an executable only through procutil.InstallExecutable or
// CopyExecutable, which mockexec's WriteFile and CopyFile use, or as a link
// with mockexec.Write: a child that a parallel test forks while the file is
// open for writing keeps it busy, and running it fails with "text file
// busy".
//
// It scans the files of the Makefile's GO_PACKAGE_ROOTS that are test code:
// test files and the files of test-support packages (under internal/testutil,
// or in a directory named *test or *fake). It reports os.WriteFile, and
// os.OpenFile for writing, with a mode that may be executable, and File.Chmod
// to such a mode, whatever name the file imports os under. A mode may be
// executable when its execute bits are set or are not constants the scan can
// read in the package. It does not judge os.Chmod, which cannot tell a file
// from a directory, or what a function does later with a path it wrote.
func forksTripwireCheck(root string) goFileCheck {
	hasGoMod := map[string]bool{}
	var statErr error
	scan := newForksScan()
	return goFileCheck{
		name: "EveryTestExecutableIsWrittenWithForksHeldOff",
		visit: func(fset *token.FileSet, rel string, file *ast.File) {
			scanned, err := forksScanned(rel, func(dir string) (bool, error) {
				if found, ok := hasGoMod[dir]; ok {
					return found, nil
				}
				_, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "go.mod"))
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return false, err
				}
				hasGoMod[dir] = err == nil
				return err == nil, nil
			})
			if err != nil {
				statErr = errors.Join(statErr, err)
				return
			}
			if scanned {
				scan.visit(fset, rel, file)
			}
		},
		report: func(t *testing.T) {
			if statErr != nil {
				t.Fatal(statErr)
			}
			for _, problem := range checkFindings(scan.findings()) {
				t.Error(problem)
			}
		},
	}
}

// forksScanned reports whether the go command builds the file at rel, a
// slash path from the checkout's root that reporoot.GoFiles lists: what a
// ./... pattern skips is a file or directory whose name starts with "." or
// "_", testdata, and a nested module, a directory below the root holding a
// go.mod.
func forksScanned(rel string, hasGoMod func(dir string) (bool, error)) (bool, error) {
	segments := strings.Split(rel, "/")
	for _, segment := range segments {
		if strings.HasPrefix(segment, ".") || strings.HasPrefix(segment, "_") || segment == "testdata" {
			return false, nil
		}
	}
	for i := 1; i < len(segments); i++ {
		nested, err := hasGoMod(path.Join(segments[:i]...))
		if err != nil || nested {
			return false, err
		}
	}
	return true, nil
}

type scanSite struct {
	file, fn string
	line     int
}

// checkFindings reports every finding but one at the control site, and the
// control site when the scan did not find it exactly once.
func checkFindings(found []scanSite) []string {
	var problems []string
	control := 0
	for _, site := range found {
		if site.file == controlSite.file && site.fn == controlSite.fn {
			control++
			continue
		}
		problems = append(problems, fmt.Sprintf("%s:%d (%s) writes an executable without procutil.InstallExecutable; "+
			"a process a parallel test starts during the write makes running it fail with \"text file busy\". "+
			"Write it with mockexec.WriteFile or mockexec.CopyFile, or mockexec.Write for a mock script",
			site.file, site.line, site.fn))
	}
	if control != 1 {
		problems = append(problems, fmt.Sprintf("the scan found the raw write in %s %s %d times, want once; fix the matcher",
			controlSite.file, controlSite.fn, control))
	}
	return problems
}

// forksScan collects, from the files it visits, the constants of each
// package and the mode-bearing writes of test code. A mode may name a
// constant of a file the walk reaches later, so the writes are judged once
// every file has been seen.
type forksScan struct {
	consts    map[packageKey]map[string]ast.Expr
	ambiguous map[packageKey]map[string]bool
	writes    []fileWrites
}

// packageKey is one package: the files of one directory that name it.
type packageKey struct{ dir, name string }

// fileWrites is the writes of one test-code file, with the constants it
// declares itself, which shadow its package's.
type fileWrites struct {
	rel   string
	pkg   packageKey
	local map[string]ast.Expr
	calls []writeCall
}

// writeCall is a write whose mode decides whether it may make an
// executable: os.WriteFile, os.OpenFile for writing, or File.Chmod.
type writeCall struct {
	fn   string
	line int
	mode ast.Expr
}

func newForksScan() *forksScan {
	return &forksScan{
		consts:    map[packageKey]map[string]ast.Expr{},
		ambiguous: map[packageKey]map[string]bool{},
	}
}

// visit records the constants of file, and its writes when it is test code.
func (s *forksScan) visit(fset *token.FileSet, rel string, file *ast.File) {
	key := packageKey{dir: path.Dir(rel), name: file.Name.Name}
	if s.consts[key] == nil {
		s.consts[key], s.ambiguous[key] = map[string]ast.Expr{}, map[string]bool{}
	}
	local := fileConstants(file)
	for name, value := range local {
		if _, seen := s.consts[key][name]; seen {
			s.ambiguous[key][name] = true // one per build tag
		}
		s.consts[key][name] = value
	}
	if !inTestScope(rel) {
		return
	}
	if writes := collectWrites(file, fset); len(writes.calls) > 0 {
		writes.rel, writes.pkg = rel, key
		s.writes = append(s.writes, writes)
	}
}

// findings judges the recorded writes against their packages' constants.
func (s *forksScan) findings() []scanSite {
	var found []scanSite
	for _, writes := range s.writes {
		resolve := func(name string) (ast.Expr, bool) {
			if s.ambiguous[writes.pkg][name] {
				return nil, false
			}
			value, ok := s.consts[writes.pkg][name]
			return value, ok
		}
		for _, site := range writes.executable(resolve) {
			site.file = writes.rel
			found = append(found, site)
		}
	}
	return found
}

func inTestScope(rel string) bool {
	if strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "internal/testutil/") {
		return true
	}
	dir := path.Base(path.Dir(rel))
	return strings.HasPrefix(rel, "internal/") && (strings.HasSuffix(dir, "test") || strings.HasSuffix(dir, "fake"))
}

// executableWrites returns the executable writes in file, named by the
// function they are in. resolve looks up a constant the file does not
// declare.
func executableWrites(file *ast.File, fset *token.FileSet, resolve func(string) (ast.Expr, bool)) []scanSite {
	return collectWrites(file, fset).executable(resolve)
}

// collectWrites returns the writes in file whose mode decides whether they
// may make an executable, and the constants file declares.
func collectWrites(file *ast.File, fset *token.FileSet) fileWrites {
	osName := importAlias(file, "os")
	writes := fileWrites{local: fileConstants(file)}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name, fromOS := osFunc(call, osName)
			var mode ast.Expr
			switch {
			case fromOS && name == "WriteFile" && len(call.Args) == 3:
				mode = call.Args[2]
			case fromOS && name == "OpenFile" && len(call.Args) == 3:
				if opensForWriting(call.Args[1], osName) {
					mode = call.Args[2]
				}
			case !fromOS && name == "Chmod" && len(call.Args) == 1:
				mode = call.Args[0] // File.Chmod
			}
			if mode != nil {
				writes.calls = append(writes.calls, writeCall{fn: fn.Name.Name, line: fset.Position(call.Pos()).Line, mode: mode})
			}
			return true
		})
	}
	return writes
}

// executable returns the writes whose mode may be executable.
func (w fileWrites) executable(resolve func(string) (ast.Expr, bool)) []scanSite {
	consts := func(name string) (ast.Expr, bool) {
		if value, ok := w.local[name]; ok {
			return value, true
		}
		if resolve == nil {
			return nil, false
		}
		return resolve(name)
	}
	var found []scanSite
	for _, call := range w.calls {
		if mayExecute(call.mode, consts) {
			found = append(found, scanSite{fn: call.fn, line: call.line})
		}
	}
	return found
}

// osFunc names the function or method call calls, and reports whether it
// is a function of package os, which the file imports as osName ("." for a
// dot import, "" for none).
func osFunc(call *ast.CallExpr, osName string) (string, bool) {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		pkg, ok := fn.X.(*ast.Ident)
		return fn.Sel.Name, ok && osName != "" && osName != "." && pkg.Name == osName
	case *ast.Ident:
		return fn.Name, osName == "."
	}
	return "", false
}

// fileConstants maps the constants file declares to their expressions.
func fileConstants(file *ast.File) map[string]ast.Expr {
	consts := map[string]ast.Expr{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				if i < len(value.Values) {
					consts[name.Name] = value.Values[i]
				}
			}
		}
	}
	return consts
}

// opensForWriting reports flags that include os.O_WRONLY or os.O_RDWR, or
// that the scan cannot read.
func opensForWriting(flags ast.Expr, osName string) bool {
	switch v := flags.(type) {
	case *ast.BinaryExpr:
		return opensForWriting(v.X, osName) || opensForWriting(v.Y, osName)
	case *ast.ParenExpr:
		return opensForWriting(v.X, osName)
	case *ast.SelectorExpr:
		pkg, ok := v.X.(*ast.Ident)
		return !ok || pkg.Name != osName || v.Sel.Name == "O_WRONLY" || v.Sel.Name == "O_RDWR"
	case *ast.Ident:
		if osName == "." && strings.HasPrefix(v.Name, "O_") {
			return v.Name == "O_WRONLY" || v.Name == "O_RDWR"
		}
	}
	return true
}

// mayExecute reports a mode whose execute bits may be set.
func mayExecute(mode ast.Expr, consts func(string) (ast.Expr, bool)) bool {
	return execBits(mode, consts, 0) != 0
}

// execBits is the execute bits mode may have set: those of a constant, all
// three for what the scan cannot read.
func execBits(expr ast.Expr, consts func(string) (ast.Expr, bool), depth int) uint64 {
	const unknown = 0o111
	if depth > 8 {
		return unknown
	}
	switch v := expr.(type) {
	case *ast.BasicLit:
		if bits, ok := constantBits(v, consts); ok {
			return bits
		}
	case *ast.ParenExpr:
		return execBits(v.X, consts, depth+1)
	case *ast.Ident:
		if value, ok := consts(v.Name); ok {
			return execBits(value, consts, depth+1)
		}
	case *ast.CallExpr:
		// A conversion such as fs.FileMode(0o755).
		if len(v.Args) == 1 {
			return execBits(v.Args[0], consts, depth+1)
		}
	case *ast.BinaryExpr:
		x := execBits(v.X, consts, depth+1)
		if v.Op == token.OR {
			return x | execBits(v.Y, consts, depth+1)
		}
		// Clearing or masking with a constant is exact whatever x is.
		y, known := constantBits(v.Y, consts)
		if v.Op == token.AND_NOT && known {
			return x &^ y
		}
		if v.Op == token.AND && known {
			return x & y
		}
	}
	return unknown
}

// constantBits is the execute bits of a literal mode or a constant naming
// one, and whether expr is one.
func constantBits(expr ast.Expr, consts func(string) (ast.Expr, bool)) (uint64, bool) {
	switch v := expr.(type) {
	case *ast.BasicLit:
		if v.Kind != token.INT {
			return 0, false
		}
		n, err := strconv.ParseUint(strings.ReplaceAll(v.Value, "_", ""), 0, 32)
		return n & 0o111, err == nil
	case *ast.ParenExpr:
		return constantBits(v.X, consts)
	case *ast.Ident:
		if value, ok := consts(v.Name); ok {
			return constantBits(value, consts)
		}
	}
	return 0, false
}

func TestTheTripwireFindsEachKindOfExecutableWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, imports, body string
		want                bool
	}{
		{"WriteFile with an executable literal", `"os"`, `os.WriteFile(p, nil, 0o755)`, true},
		{"WriteFile with a constant of the file", `"os"`, `os.WriteFile(p, nil, perm)`, true},
		{"WriteFile with a converted literal", `"os"`, `os.WriteFile(p, nil, fs.FileMode(0o700))`, true},
		{"WriteFile with a mode it cannot read", `"os"`, `os.WriteFile(p, nil, info.Mode())`, true},
		{"WriteFile with execute bits cleared", `"os"`, `os.WriteFile(p, nil, info.Mode()&^0o111)`, false},
		{"WriteFile of a data file", `"os"`, `os.WriteFile(p, nil, 0o644)`, false},
		{"OpenFile that creates an executable", `"os"`, `os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o755)`, true},
		{"OpenFile for reading", `"os"`, `os.OpenFile(p, os.O_RDONLY, 0o755)`, false},
		{"File.Chmod to executable", `"os"`, `f.Chmod(0o700)`, true},
		{"a write in a closure", `"os"`, `t.Run("x", func(t *testing.T) { os.WriteFile(p, nil, 0o755) })`, true},
		{"os imported under another name", `xos "os"`, `xos.WriteFile(p, nil, 0o755)`, true},
		{"os imported with a dot", `. "os"`, `OpenFile(p, O_CREATE|O_WRONLY, 0o755)`, true},
		{"a dot import read only", `. "os"`, `OpenFile(p, O_RDONLY, 0o755)`, false},
		{"another package's WriteFile", `"os"; xos "example.com/os"`, `xos.WriteFile(p, nil, 0o755)`, false},
		// A hold does not make a raw write pass.
		{"a write after its hold is released", `"os"`, "release := procutil.HoldForks()\nrelease()\nos.WriteFile(p, nil, 0o755)", true},
		{"a write a hold covers", `"os"`, "release := procutil.HoldForks()\ndefer release()\nos.WriteFile(p, nil, 0o755)", true},
		{"an installed executable", `"os"`, `mockexec.WriteFile(t, p, nil, 0o755)`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := "package p\n\nimport (" + tc.imports + ")\n\nconst perm = 0o750\n\nfunc f() {\n" + tc.body + "\n}\n"
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(executableWrites(file, fset, nil)) > 0; got != tc.want {
				t.Fatalf("found = %v, want %v", got, tc.want)
			}
		})
	}
}

// The scan reads what the go command builds, and nothing else: not a file
// the go command ignores, a nested module, or testdata. Which directories
// are package roots is reporoot.GoFiles' listing.
func TestTheTripwireScansTheProjectsPackagesOnly(t *testing.T) {
	t.Parallel()
	hasGoMod := func(dir string) (bool, error) { return dir == "internal/nested", nil }
	for _, tc := range []struct {
		name string
		file string
		want bool
	}{
		{"a test file of a package", "internal/p/p_test.go", true},
		{"a test file of the root package", "root_test.go", true},
		{"a file whose name starts with _", "internal/p/_draft_test.go", false},
		{"a file whose name starts with .", "internal/p/.draft_test.go", false},
		{"a nested module", "internal/nested/n_test.go", false},
		{"a package under a nested module", "internal/nested/sub/n_test.go", false},
		{"testdata", "internal/p/testdata/t_test.go", false},
		{"a directory whose name starts with _", "internal/_old/o_test.go", false},
		{"a directory whose name starts with .", "internal/.old/o_test.go", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := forksScanned(tc.file, hasGoMod)
			if err != nil || got != tc.want {
				t.Fatalf("forksScanned(%s) = %v, %v; want %v", tc.file, got, err, tc.want)
			}
		})
	}
	failure := errors.New("stat failed")
	if _, err := forksScanned("internal/p/p_test.go", func(string) (bool, error) { return false, failure }); !errors.Is(err, failure) {
		t.Fatalf("a failed go.mod lookup returned %v, want %v", err, failure)
	}
}

// The control site passes only alone: a second raw write in its function or
// its file, or none at all, fails.
func TestTheTripwireAcceptsOnlyTheControlSiteOnce(t *testing.T) {
	t.Parallel()
	control := scanSite{file: controlSite.file, fn: controlSite.fn, line: 1}
	for _, tc := range []struct {
		name  string
		found []scanSite
		want  int
	}{
		{"the control site alone", []scanSite{control}, 0},
		{"no control site", nil, 1},
		{"a second write in the control function", []scanSite{control, control}, 1},
		{"a second write in the control file", []scanSite{control, {file: controlSite.file, fn: "other", line: 2}}, 1},
		{"a write elsewhere", []scanSite{control, {file: "internal/x/x_test.go", fn: "TestX", line: 3}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := checkFindings(tc.found); len(got) != tc.want {
				t.Fatalf("problems = %q, want %d", got, tc.want)
			}
		})
	}
}

// A mode named by a constant of another file of the package is read from
// that file, whichever the walk reaches first; a name two files declare, one
// per build tag, cannot be read.
func TestTheTripwireReadsConstantsOfTheTestsPackage(t *testing.T) {
	t.Parallel()
	const test = "package p\n\nimport \"os\"\n\nfunc f() { os.WriteFile(p, nil, filePerm) }\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  int
	}{
		{"a data mode of the package", map[string]string{"perm.go": "package p\n\nconst filePerm = 0o600\n"}, 0},
		{"a data mode in a file after the test", map[string]string{"zperm.go": "package p\n\nconst filePerm = 0o600\n"}, 0},
		{"an executable mode of the package", map[string]string{"perm.go": "package p\n\nconst filePerm = 0o700\n"}, 1},
		{"a constant of another package in the directory", map[string]string{"perm.go": "package q\n\nconst filePerm = 0o600\n"}, 1},
		{"a constant of the package in another directory", map[string]string{"../r/perm.go": "package p\n\nconst filePerm = 0o600\n"}, 1},
		{"a constant declared per build tag", map[string]string{
			"perm_linux.go": "package p\n\nconst filePerm = 0o700\n",
			"perm_other.go": "package p\n\nconst filePerm = 0o600\n",
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{"p_test.go": test}
			for name, src := range tc.files {
				files[name] = src
			}
			names := make([]string, 0, len(files))
			for name := range files {
				names = append(names, name)
			}
			slices.Sort(names)
			fset := token.NewFileSet()
			scan := newForksScan()
			for _, name := range names {
				rel := path.Join("internal/p", name)
				file, err := parser.ParseFile(fset, rel, files[name], parser.SkipObjectResolution)
				if err != nil {
					t.Fatal(err)
				}
				scan.visit(fset, rel, file)
			}
			if found := scan.findings(); len(found) != tc.want {
				t.Fatalf("found %v; want %d", found, tc.want)
			}
		})
	}
}
