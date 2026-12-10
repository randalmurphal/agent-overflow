package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
)

const modulePath = "agent-overflow"

// program is the type-checked source of every package a spec reads.
type program struct {
	fset *token.FileSet
	pkgs map[string]*sourcePackage // by repository-relative directory
}

// sourcePackage is one type-checked package and the initializer of each of
// its package-level variables.
type sourcePackage struct {
	rel   string
	types *types.Package
	info  *types.Info
	inits map[*types.Var]ast.Expr
}

type listedPackage struct {
	ImportPath      string
	Dir             string
	Export          string
	CompiledGoFiles []string
	Error           *struct{ Err string }
}

// loadProgram type-checks the packages named by their repository-relative
// directories, importing their dependencies from the build's export data.
func loadProgram(root string, rels []string) (*program, error) {
	args := []string{"list", "-e", "-json", "-export", "-compiled", "-deps"}
	wanted := map[string]string{}
	for _, rel := range rels {
		importPath := modulePath + "/" + rel
		wanted[importPath] = rel
		args = append(args, "./"+rel)
	}
	listed, err := goList(root, args)
	if err != nil {
		return nil, err
	}
	exports := make(map[string]string, len(listed))
	for _, pkg := range listed {
		exports[pkg.ImportPath] = pkg.Export
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file := exports[path]
		if file == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file)
	})
	prog := &program{fset: fset, pkgs: map[string]*sourcePackage{}}
	for _, pkg := range listed {
		rel, ok := wanted[pkg.ImportPath]
		if !ok {
			continue
		}
		loaded, err := checkPackage(fset, imp, pkg, rel)
		if err != nil {
			return nil, err
		}
		prog.pkgs[rel] = loaded
	}
	for _, rel := range rels {
		if prog.pkgs[rel] == nil {
			return nil, fmt.Errorf("go list did not report package %s", rel)
		}
	}
	return prog, nil
}

func goList(root string, args []string) ([]listedPackage, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w\n%s", err, stderr.String())
	}
	var pkgs []listedPackage
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var pkg listedPackage
		if err := dec.Decode(&pkg); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode go list: %w", err)
		}
		if pkg.Error != nil {
			return nil, fmt.Errorf("go list %s: %s", pkg.ImportPath, pkg.Error.Err)
		}
		pkgs = append(pkgs, pkg)
	}
}

func checkPackage(fset *token.FileSet, imp types.Importer, pkg listedPackage, rel string) (*sourcePackage, error) {
	var files []*ast.File
	for _, name := range pkg.CompiledGoFiles {
		if !filepath.IsAbs(name) {
			name = filepath.Join(pkg.Dir, name)
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{},
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
	}
	conf := types.Config{Importer: imp, Sizes: types.SizesFor("gc", runtime.GOARCH)}
	checked, err := conf.Check(pkg.ImportPath, fset, files, info)
	if err != nil {
		return nil, fmt.Errorf("type-check %s: %w", pkg.ImportPath, err)
	}
	inits := map[*types.Var]ast.Expr{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				if len(vs.Values) != len(vs.Names) {
					continue
				}
				for i, name := range vs.Names {
					if v, ok := info.Defs[name].(*types.Var); ok {
						inits[v] = vs.Values[i]
					}
				}
			}
		}
	}
	return &sourcePackage{rel: rel, types: checked, info: info, inits: inits}, nil
}

// A value is what a declaration evaluates to: string, int64, float64 or
// bool for a constant; list, mapValue, structValue or regexValue for a
// literal; nil for nil; opaque for anything else, which is an error only
// when a spec reads it.
type (
	list        []any
	mapValue    []mapEntry
	structValue map[string]any
	regexValue  struct{ pattern string }
	opaque      struct{ where, why string }
)

type mapEntry struct{ key, value any }

func (p *program) pkg(rel string) (*sourcePackage, error) {
	pkg := p.pkgs[rel]
	if pkg == nil {
		return nil, fmt.Errorf("package %s is not loaded; add it to a spec's source", rel)
	}
	return pkg, nil
}

// constant answers the named package-level constant's exact value.
func (p *program) constant(rel, name string) (any, error) {
	pkg, err := p.pkg(rel)
	if err != nil {
		return nil, err
	}
	c, ok := pkg.types.Scope().Lookup(name).(*types.Const)
	if !ok {
		return nil, fmt.Errorf("%s declares no constant %s", rel, name)
	}
	return constantValue(c.Val(), rel+"."+name)
}

// variable evaluates the named package-level variable's initializer.
func (p *program) variable(rel, name string) (any, error) {
	pkg, err := p.pkg(rel)
	if err != nil {
		return nil, err
	}
	v, ok := pkg.types.Scope().Lookup(name).(*types.Var)
	if !ok {
		return nil, fmt.Errorf("%s declares no variable %s", rel, name)
	}
	init := pkg.inits[v]
	if init == nil {
		return nil, fmt.Errorf("%s.%s has no initializer", rel, name)
	}
	return p.eval(pkg, init), nil
}

// constantsOf answers every package-level constant of the named type, in
// declaration order.
func (p *program) constantsOf(rel, typeName string) ([]any, error) {
	pkg, err := p.pkg(rel)
	if err != nil {
		return nil, err
	}
	named, ok := pkg.types.Scope().Lookup(typeName).(*types.TypeName)
	if !ok {
		return nil, fmt.Errorf("%s declares no type %s", rel, typeName)
	}
	var consts []*types.Const
	for _, name := range pkg.types.Scope().Names() {
		if c, ok := pkg.types.Scope().Lookup(name).(*types.Const); ok && types.Identical(c.Type(), named.Type()) {
			consts = append(consts, c)
		}
	}
	if len(consts) == 0 {
		return nil, fmt.Errorf("%s declares no constant of type %s", rel, typeName)
	}
	sort.Slice(consts, func(i, j int) bool { return consts[i].Pos() < consts[j].Pos() })
	values := make([]any, 0, len(consts))
	for _, c := range consts {
		v, err := constantValue(c.Val(), rel+"."+c.Name())
		if err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	return values, nil
}

func constantValue(v constant.Value, what string) (any, error) {
	switch v.Kind() {
	case constant.String:
		return constant.StringVal(v), nil
	case constant.Bool:
		return constant.BoolVal(v), nil
	case constant.Int:
		n, exact := constant.Int64Val(v)
		if !exact {
			return nil, fmt.Errorf("%s = %s does not fit an int64", what, v)
		}
		return n, nil
	case constant.Float:
		f, _ := constant.Float64Val(v)
		return f, nil
	case constant.Unknown, constant.Complex:
		return nil, fmt.Errorf("%s has a %s value, which constgen does not render", what, v.Kind())
	}
	return nil, fmt.Errorf("%s has a %s value, which constgen does not render", what, v.Kind())
}

func (p *program) eval(pkg *sourcePackage, expr ast.Expr) any {
	if tv, ok := pkg.info.Types[expr]; ok && tv.Value != nil {
		v, err := constantValue(tv.Value, p.where(expr))
		if err != nil {
			return opaque{p.where(expr), err.Error()}
		}
		return v
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return p.eval(pkg, e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return p.eval(pkg, e.X)
		}
	case *ast.Ident:
		if e.Name == "nil" {
			return nil
		}
		if v, ok := pkg.info.Uses[e].(*types.Var); ok && pkg.inits[v] != nil {
			return p.eval(pkg, pkg.inits[v])
		}
	case *ast.CompositeLit:
		return p.evalComposite(pkg, e)
	case *ast.CallExpr:
		if p.isRegexpMustCompile(pkg, e) {
			if s, ok := p.eval(pkg, e.Args[0]).(string); ok {
				return regexValue{s}
			}
		}
	}
	return opaque{p.where(expr), "not a constant or a literal of constants"}
}

func (p *program) evalComposite(pkg *sourcePackage, lit *ast.CompositeLit) any {
	typ := pkg.info.Types[lit].Type.Underlying()
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = ptr.Elem().Underlying()
	}
	switch t := typ.(type) {
	case *types.Slice, *types.Array:
		var out list
		next := 0
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				index, ok := p.eval(pkg, kv.Key).(int64)
				if !ok {
					return opaque{p.where(kv.Key), "array index is not an integer constant"}
				}
				next = int(index)
				elt = kv.Value
			}
			for len(out) <= next {
				out = append(out, nil)
			}
			out[next] = p.eval(pkg, elt)
			next++
		}
		return out
	case *types.Map:
		out := mapValue{}
		for _, elt := range lit.Elts {
			kv := elt.(*ast.KeyValueExpr)
			out = append(out, mapEntry{p.eval(pkg, kv.Key), p.eval(pkg, kv.Value)})
		}
		return out
	case *types.Struct:
		out := structValue{}
		for i, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				out[kv.Key.(*ast.Ident).Name] = p.eval(pkg, kv.Value)
				continue
			}
			out[t.Field(i).Name()] = p.eval(pkg, elt)
		}
		return out
	}
	return opaque{p.where(lit), "composite literal of an unsupported type"}
}

func (p *program) isRegexpMustCompile(pkg *sourcePackage, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	fn, ok := pkg.info.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == "regexp" && fn.Name() == "MustCompile"
}

func (p *program) where(node ast.Node) string {
	pos := p.fset.Position(node.Pos())
	return filepath.Base(filepath.Dir(pos.Filename)) + "/" + filepath.Base(pos.Filename) + ":" + strconv.Itoa(pos.Line)
}

// The accessors below turn a value into the Go type a spec needs, failing
// with the declaration's position when the value is not that.

func asString(v any) (string, error) {
	switch s := v.(type) {
	case string:
		return s, nil
	case opaque:
		return "", fmt.Errorf("%s: %s", s.where, s.why)
	}
	return "", fmt.Errorf("%v is not a string constant", v)
}

func asInt(v any) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case opaque:
		return 0, fmt.Errorf("%s: %s", n.where, n.why)
	}
	return 0, fmt.Errorf("%v is not an integer constant", v)
}

func asList(v any) (list, error) {
	switch l := v.(type) {
	case list:
		return l, nil
	case opaque:
		return nil, fmt.Errorf("%s: %s", l.where, l.why)
	}
	return nil, fmt.Errorf("%v is not a slice or array literal", v)
}

func asStruct(v any) (structValue, error) {
	switch s := v.(type) {
	case structValue:
		return s, nil
	case opaque:
		return nil, fmt.Errorf("%s: %s", s.where, s.why)
	}
	return nil, fmt.Errorf("%v is not a struct literal", v)
}

func asMap(v any) (mapValue, error) {
	switch m := v.(type) {
	case mapValue:
		return m, nil
	case opaque:
		return nil, fmt.Errorf("%s: %s", m.where, m.why)
	}
	return nil, fmt.Errorf("%v is not a map literal", v)
}

func asRegex(v any) (regexValue, error) {
	switch r := v.(type) {
	case regexValue:
		return r, nil
	case opaque:
		return regexValue{}, fmt.Errorf("%s: %s", r.where, r.why)
	}
	return regexValue{}, fmt.Errorf("%v is not a regexp.MustCompile of a constant", v)
}

func asStrings(v any) ([]string, error) {
	l, err := asList(v)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(l))
	for _, item := range l {
		s, err := asString(item)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// mapKeys answers a map literal's string keys, sorted.
func mapKeys(v any) ([]string, error) {
	m, err := asMap(v)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(m))
	for _, entry := range m {
		key, err := asString(entry.key)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys, nil
}
