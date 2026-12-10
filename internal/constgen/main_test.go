package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// TestConstGen_InSync runs generate() in-process and asserts every module
// matches its committed copy byte for byte, and that no module constgen
// once wrote is left behind.
func TestConstGen_InSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("constgen integrity test runs on POSIX CI")
	}
	repoRoot := reporoot.Dir(t)
	reporoot.ObserveGoSources(t)

	files, err := generate(repoRoot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	dir := filepath.Join(repoRoot, filepath.FromSlash(generatedDir))
	for _, file := range files {
		got, err := os.ReadFile(filepath.Join(dir, file.Name))
		if err != nil {
			t.Errorf("read %s/%s: %v\nRun `make constgen` and commit the result.", generatedDir, file.Name, err)
			continue
		}
		if !bytes.Equal(got, file.Source) {
			t.Errorf("%s/%s is out of sync with its Go declarations.\nRun `make constgen` and commit the result.", generatedDir, file.Name)
		}
	}
	stale, err := staleModules(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range stale {
		t.Errorf("%s/%s says constgen wrote it, but no module in specs.go does; run `make constgen`, which removes it", generatedDir, name)
	}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// checkSource type-checks one source file as package "sample".
func checkSource(t *testing.T, src string) *program {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	// A stand-in regexp, so the check reads no GOROOT.
	stub, err := parser.ParseFile(fset, "regexp.go", "package regexp\ntype Regexp struct{}\nfunc MustCompile(string) *Regexp { return nil }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	regexpPkg, err := (&types.Config{}).Check("regexp", fset, []*ast.File{stub}, nil)
	if err != nil {
		t.Fatal(err)
	}
	imp := importerFunc(func(path string) (*types.Package, error) {
		if path != "regexp" {
			return nil, fmt.Errorf("sample imports %s", path)
		}
		return regexpPkg, nil
	})
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	pkg, err := (&types.Config{Importer: imp}).Check("sample", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	inits := map[*types.Var]ast.Expr{}
	for _, decl := range file.Decls {
		if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.VAR {
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					inits[info.Defs[name].(*types.Var)] = vs.Values[i]
				}
			}
		}
	}
	return &program{fset: fset, pkgs: map[string]*sourcePackage{"sample": {rel: "sample", types: pkg, info: info, inits: inits}}}
}

const sampleSource = `package sample

import "regexp"

type kind int

const (
	kindNone kind = iota
	kindA
	kindB
)

type word string

const (
	wordEmpty word = ""
	wordOne   word = "one"
	wordTwo   word = "two"
)

const prefix = "ao:"
const routed = prefix + "route:"

var shared = []string{"x", "y"}

type row struct {
	name  string
	kind  kind
	tags  []string
	run   func()
}

var table = []row{
	{name: "first", kind: kindA, tags: shared, run: func() {}},
	{name: "second"},
}

var positional = []struct {
	name string
	n    int
}{
	{"p", 1 << 3},
}

var indexed = [...]string{kindNone: "", kindB: "b", kindA: "a"}

var set = map[string]struct{}{"b": {}, "a": {}}

var grammar = regexp.MustCompile("^(?i)[a-z]+/x$")

var computed = strings()

func strings() []string { return nil }
`

func TestEvaluatesConstantsAndLiteralTables(t *testing.T) {
	t.Parallel()
	p := checkSource(t, sampleSource)
	if v, err := p.constant("sample", "routed"); err != nil || v != "ao:route:" {
		t.Fatalf("routed = %v, %v", v, err)
	}
	v, err := p.variable("sample", "table")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := asList(v)
	if err != nil || len(rows) != 2 {
		t.Fatalf("table = %v, %v", v, err)
	}
	first, _ := asStruct(rows[0])
	if first["name"] != "first" || first["kind"] != int64(1) {
		t.Fatalf("first row = %v", first)
	}
	if tags, err := asStrings(first["tags"]); err != nil || !slices.Equal(tags, []string{"x", "y"}) {
		t.Fatalf("tags through a package variable = %v, %v", tags, err)
	}
	if _, err := asString(first["run"]); err == nil || !strings.Contains(err.Error(), "sample.go:") {
		t.Fatalf("reading a func literal = %v, want an error naming its position", err)
	}
	second, _ := asStruct(rows[1])
	if _, set := second["kind"]; set {
		t.Fatalf("an omitted field reads as set: %v", second)
	}
	v, _ = p.variable("sample", "positional")
	rows, _ = asList(v)
	if row, _ := asStruct(rows[0]); row["name"] != "p" || row["n"] != int64(8) {
		t.Fatalf("positional row = %v", row)
	}
	v, _ = p.variable("sample", "indexed")
	if got, err := asStrings(v); err != nil || !slices.Equal(got, []string{"", "a", "b"}) {
		t.Fatalf("indexed = %v, %v", got, err)
	}
	v, _ = p.variable("sample", "set")
	if keys, err := mapKeys(v); err != nil || !slices.Equal(keys, []string{"a", "b"}) {
		t.Fatalf("set keys = %v, %v", keys, err)
	}
	v, _ = p.variable("sample", "grammar")
	if r, err := asRegex(v); err != nil || r.pattern != "^(?i)[a-z]+/x$" {
		t.Fatalf("grammar = %v, %v", r, err)
	}
	v, _ = p.variable("sample", "computed")
	if _, err := asList(v); err == nil {
		t.Fatal("a variable set by a call evaluated as a literal")
	}
	words, err := p.constantsOf("sample", "word")
	if err != nil || !slices.Equal(words, []any{"", "one", "two"}) {
		t.Fatalf("constants of word = %v, %v", words, err)
	}
	if _, err := p.constant("sample", "missing"); err == nil {
		t.Fatal("a missing constant answered")
	}
}

func TestRegexTranslatesOnlyWhatBothEnginesReadAlike(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string]string{
		`^(?i)\d+(\.\d+)?\s*[kmgt]?(i?b)?$`: `/^\d+(\.\d+)?[\t\n\f\r ]*[kmgt]?(i?b)?$/iu`,
		`(?i)ab`:                            `/ab/iu`,
		`^a/b(?:c)$`:                        `/^a\/b(?:c)$/`,
		`^a\/b$`:                            `/^a\/b$/`,
		`a\Sb`:                              `/a[^\t\n\f\r ]b/`,
		`[\s,]x`:                            `/[\t\n\f\r ,]x/`,
		`a.b[.]`:                            `/a[^\n]b[.]/`,
		`[]a][^]b]`:                         `/[\]a][^\]b]/`,
		`\#\:\_\a\-[\-]`:                    `/#:_\x07-[\-]/`,
		`\w\b\d`:                            `/\w\b\d/`,
		`[A-Za-z0-9_]+\.\d+`:                `/[A-Za-z0-9_]+\.\d+/`,
	} {
		if got, err := tsRegex(regexValue{pattern}); err != nil || got != want {
			t.Errorf("tsRegex(%q) = %q, %v; want %q", pattern, got, err, want)
		}
	}
	for _, pattern := range []string{
		`(?s)a.b`, `a(?i)b`, `(?P<x>a)`, `\Aa\z`, `[[:alpha:]]`, `\pL`, `[\S]`, `\x{263a}`, `(a)\1`, `(?i)\w`, `(?i)a\b`,
	} {
		if got, err := tsRegex(regexValue{pattern}); err == nil {
			t.Errorf("tsRegex(%q) = %q, want a refusal", pattern, got)
		}
	}
}

func TestStringsRenderAsTypeScriptLiterals(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`plain`:            `'plain'`,
		`it's`:             `"it's"`,
		`it's "x"`:         `'it\'s "x"'`,
		"a\\b\n\u2028\x01": `'a\\b\n\u2028\u0001'`,
		"café →":           `'café →'`,
	} {
		if got := tsString(in); got != want {
			t.Errorf("tsString(%q) = %s, want %s", in, got, want)
		}
	}
	if tsKey("close-others") != `'close-others'` || tsKey("close") != "close" {
		t.Errorf("tsKey quotes %s and %s", tsKey("close-others"), tsKey("close"))
	}
}

func TestEveryExportReadsADeclaredPackage(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, m := range modules {
		if !strings.HasSuffix(m.name, ".ts") {
			t.Errorf("module %s is not a .ts file", m.name)
		}
		for _, e := range m.exports {
			if seen[e.name] {
				t.Errorf("%s is exported twice", e.name)
			}
			seen[e.name] = true
			if len(e.from) == 0 || e.ts == nil || e.doc == "" {
				t.Errorf("%s names no Go declaration, renderer or doc", e.name)
			}
		}
	}
}
