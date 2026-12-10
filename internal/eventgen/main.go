// eventgen produces:
//   - internal/eventchan/all_gen.go: sorted eventchan.All() slice derived from
//     internal/eventchan/channels.go so no caller keeps a manual roll call.
//   - frontend/src/lib/generated/eventContracts.ts: the EventChannel union,
//     isKnownEventChannel guard, ENTITY_FILTERED_CHANNELS list (derived from
//     internal/transport/event_channels.go), and EventPayloadMap mapping every
//     channel to its TS payload type derived from package-level
//     eventchan.Typed[P] / Signal / EmptySignal declarations.
//
// Usage:
//
//	go run ./internal/eventgen
//	go run ./internal/eventgen -root . -go-out /tmp/all_gen.go -ts-out /tmp/eventContracts.ts -inputs /tmp/inputs.txt
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/constant"
	"go/format"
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
	"strings"
)

const (
	modulePath        = "agent-overflow"
	eventchanPkgPath  = "agent-overflow/internal/eventchan"
	eventscopePkgPath = "agent-overflow/internal/eventscope"
	transportPkgPath  = "agent-overflow/internal/transport"
)

type channelDecl struct {
	ConstName string
	WireName  string
}

type policyFlags struct {
	EntityFiltered          bool
	TranscriptScopeFiltered bool
}

type tokenKind int

const (
	tokenTyped tokenKind = iota
	tokenSignal
	tokenEmptySignal
)

type bindingDecl struct {
	WireName    string
	ConstName   string
	Kind        tokenKind
	PayloadType types.Type // non-nil only when Kind == tokenTyped
	DeclPos     string
	PkgPath     string
}

type listedPackage struct {
	ImportPath      string
	Dir             string
	Export          string
	GoFiles         []string
	CgoFiles        []string
	CompiledGoFiles []string
	IgnoredGoFiles  []string
	Module          *struct{ Main bool }
	Error           *struct{ Err string }
}

func main() {
	rootFlag := flag.String("root", ".", "repository root directory")
	goOutFlag := flag.String("go-out", "internal/eventchan/all_gen.go", "output path for generated Go file")
	tsOutFlag := flag.String("ts-out", "frontend/src/lib/generated/eventContracts.ts", "output path for generated TypeScript file")
	inputsFlag := flag.String("inputs", "", "optional path to write observed input files and directories")
	flag.Parse()

	root, err := filepath.Abs(*rootFlag)
	if err != nil {
		fatalf("resolve root: %v", err)
	}

	res, err := generate(root)
	if err != nil {
		fatalf("%v", err)
	}

	goOut := resolveOut(root, *goOutFlag)
	tsOut := resolveOut(root, *tsOutFlag)
	if err := writeFileAtomic(goOut, res.GoSource); err != nil {
		fatalf("write %s: %v", goOut, err)
	}
	if err := writeFileAtomic(tsOut, res.TSSource); err != nil {
		fatalf("write %s: %v", tsOut, err)
	}
	if *inputsFlag != "" {
		inputsPath := resolveOut(root, *inputsFlag)
		var buf bytes.Buffer
		for _, p := range res.Inputs {
			buf.WriteString(p)
			buf.WriteByte('\n')
		}
		if err := writeFileAtomic(inputsPath, buf.Bytes()); err != nil {
			fatalf("write inputs %s: %v", inputsPath, err)
		}
	}
	fmt.Printf("eventgen: wrote %d channels to %s and %s\n", len(res.Channels), goOut, tsOut)
}

func fatalf(formatStr string, args ...any) {
	fmt.Fprintf(os.Stderr, "eventgen: "+formatStr+"\n", args...)
	os.Exit(1)
}

func resolveOut(root, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(root, p)
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

type generateResult struct {
	Channels []channelDecl
	GoSource []byte
	TSSource []byte
	Inputs   []string
}

func generate(root string) (*generateResult, error) {
	channels, err := loadDeclaredChannels(filepath.Join(root, "internal/eventchan/channels.go"))
	if err != nil {
		return nil, err
	}
	byWire := make(map[string]channelDecl, len(channels))
	byConst := make(map[string]channelDecl, len(channels))
	for _, ch := range channels {
		byWire[ch.WireName] = ch
		byConst[ch.ConstName] = ch
	}

	policies, err := loadTransportPolicies(filepath.Join(root, "internal/transport/event_channels.go"), byConst)
	if err != nil {
		return nil, err
	}
	for _, ch := range channels {
		if _, ok := policies[ch.WireName]; !ok {
			return nil, fmt.Errorf("channel %q (%s) has no row in internal/transport/event_channels.go", ch.WireName, ch.ConstName)
		}
	}

	pkgs, err := listPackagesWithExports(root)
	if err != nil {
		return nil, err
	}

	bindings, emitted, inputs, scopeIfaces, err := scanTypedBindings(root, pkgs, byWire)
	if err != nil {
		return nil, err
	}

	// Validate 1-to-1 bijection with channels.go and scope interface compliance.
	if err := validateBindings(channels, policies, bindings, scopeIfaces); err != nil {
		return nil, err
	}
	if err := validateEmitters(channels, bindings, emitted); err != nil {
		return nil, err
	}

	goSrc, err := renderGoAll(channels)
	if err != nil {
		return nil, err
	}
	tsSrc, err := renderTSContracts(channels, policies, bindings)
	if err != nil {
		return nil, err
	}

	// Include channels.go, event_channels.go, and all scanned Go sources/dirs in inputs.
	inputs = append(inputs,
		filepath.Join(root, "internal/eventchan/channels.go"),
		filepath.Join(root, "internal/transport/event_channels.go"),
	)
	sort.Strings(inputs)
	inputs = slices.Compact(inputs)

	return &generateResult{
		Channels: channels,
		GoSource: goSrc,
		TSSource: tsSrc,
		Inputs:   inputs,
	}, nil
}

func loadDeclaredChannels(path string) ([]channelDecl, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	var out []channelDecl
	seenWire := map[string]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			ident, ok := vs.Type.(*ast.Ident)
			if !ok || ident.Name != "Channel" {
				continue
			}
			if len(vs.Names) != len(vs.Values) {
				return nil, fmt.Errorf("%s: mismatched Channel const names and values", fset.Position(vs.Pos()))
			}
			for i, name := range vs.Names {
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return nil, fmt.Errorf("%s: Channel %s must be a string literal", fset.Position(vs.Values[i].Pos()), name.Name)
				}
				wire, err := strconv.Unquote(lit.Value)
				if err != nil {
					return nil, fmt.Errorf("%s: unquote %s: %w", fset.Position(lit.Pos()), name.Name, err)
				}
				if prev, dup := seenWire[wire]; dup {
					return nil, fmt.Errorf("duplicate channel wire name %q on %s and %s", wire, prev, name.Name)
				}
				seenWire[wire] = name.Name
				out = append(out, channelDecl{ConstName: name.Name, WireName: wire})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no Channel constants found in %s", path)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WireName < out[j].WireName })
	return out, nil
}

func loadTransportPolicies(path string, byConst map[string]channelDecl) (map[string]policyFlags, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	out := map[string]policyFlags{}
	var parseErr error
	ast.Inspect(file, func(n ast.Node) bool {
		if parseErr != nil {
			return false
		}
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "channelPolicies" || len(vs.Values) != 1 {
			return true
		}
		comp, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			parseErr = fmt.Errorf("%s: channelPolicies must be a slice literal", fset.Position(vs.Pos()))
			return false
		}
		for _, elt := range comp.Elts {
			row, ok := elt.(*ast.CompositeLit)
			if !ok {
				parseErr = fmt.Errorf("%s: channelPolicies entry must be a struct literal", fset.Position(elt.Pos()))
				return false
			}
			var wire string
			var flags policyFlags
			for _, field := range row.Elts {
				kv, ok := field.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				switch key.Name {
				case "Channel":
					sel, ok := kv.Value.(*ast.SelectorExpr)
					if !ok {
						parseErr = fmt.Errorf("%s: Channel field must reference eventchan.<Const>", fset.Position(kv.Value.Pos()))
						return false
					}
					ch, ok := byConst[sel.Sel.Name]
					if !ok {
						parseErr = fmt.Errorf("%s: unknown channel constant %s", fset.Position(sel.Pos()), sel.Sel.Name)
						return false
					}
					wire = ch.WireName
				case "EntityFiltered":
					if id, ok := kv.Value.(*ast.Ident); ok && id.Name == "true" {
						flags.EntityFiltered = true
					}
				case "TranscriptScopeFiltered":
					if id, ok := kv.Value.(*ast.Ident); ok && id.Name == "true" {
						flags.TranscriptScopeFiltered = true
					}
				}
			}
			if wire == "" {
				parseErr = fmt.Errorf("%s: channelPolicies row missing Channel field", fset.Position(row.Pos()))
				return false
			}
			if _, dup := out[wire]; dup {
				parseErr = fmt.Errorf("%s: duplicate policy row for %q", fset.Position(row.Pos()), wire)
				return false
			}
			out[wire] = flags
		}
		return false
	})
	if parseErr != nil {
		return nil, parseErr
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no channelPolicies entries found in %s", path)
	}
	return out, nil
}

func listPackagesWithExports(root string) ([]listedPackage, error) {
	cmd := exec.Command("go", "list", "-e", "-json", "-export", "-compiled", "-deps", "./internal/...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v\n%s", err, stderr.String())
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

type scopeInterfaces struct {
	threadIDProvider  *types.Interface
	scopeRootProvider *types.Interface
}

// scanTypedBindings returns every channel's token declaration and the
// channels whose token production code uses: a token is the only way to
// build a channel's event, so a channel whose token nothing uses has no
// emitter.
func scanTypedBindings(root string, pkgs []listedPackage, byWire map[string]channelDecl) (map[string]bindingDecl, map[string]bool, []string, scopeInterfaces, error) {
	exports := make(map[string]string, len(pkgs))
	for _, pkg := range pkgs {
		exports[pkg.ImportPath] = pkg.Export
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok || file == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file)
	})

	bindings := map[string]bindingDecl{}
	emitted := map[string]bool{}
	var inputs []string
	var ifaces scopeInterfaces

	// Pre-load eventscope interfaces for compliance checking.
	if scopePkg, err := imp.Import(eventscopePkgPath); err == nil {
		if obj := scopePkg.Scope().Lookup("ThreadIDProvider"); obj != nil {
			ifaces.threadIDProvider, _ = obj.Type().Underlying().(*types.Interface)
		}
		if obj := scopePkg.Scope().Lookup("ScopeRootProvider"); obj != nil {
			ifaces.scopeRootProvider, _ = obj.Type().Underlying().(*types.Interface)
		}
	}

	for _, pkg := range pkgs {
		if pkg.Module == nil || !pkg.Module.Main {
			continue
		}
		if pkg.ImportPath == modulePath+"/internal/eventgen" {
			continue
		}
		inputs = append(inputs, pkg.Dir)
		var files []*ast.File
		for _, name := range pkg.CompiledGoFiles {
			if !filepath.IsAbs(name) {
				name = filepath.Join(pkg.Dir, name)
			}
			inputs = append(inputs, name)
			file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, nil, nil, ifaces, err
			}
			files = append(files, file)
		}
		info := &types.Info{
			Types: map[ast.Expr]types.TypeAndValue{},
			Uses:  map[*ast.Ident]types.Object{},
			Defs:  map[*ast.Ident]types.Object{},
		}
		conf := types.Config{Importer: imp, Sizes: types.SizesFor("gc", runtime.GOARCH)}
		if _, err := conf.Check(pkg.ImportPath, fset, files, info); err != nil {
			return nil, nil, nil, ifaces, fmt.Errorf("type-check %s: %w", pkg.ImportPath, err)
		}
		recordTokenUses(info, emitted)

		for _, file := range files {
			if err := inspectFileForBindings(fset, root, pkg.ImportPath, file, info, byWire, bindings); err != nil {
				return nil, nil, nil, ifaces, err
			}
		}
	}
	return bindings, emitted, inputs, ifaces, nil
}

// recordTokenUses marks the channel of every token constant info's package
// uses. Uses exclude a token's own declaration.
func recordTokenUses(info *types.Info, emitted map[string]bool) {
	for _, obj := range info.Uses {
		c, ok := obj.(*types.Const)
		if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
			continue
		}
		if _, _, matched := classifyTokenType(c.Type()); matched {
			emitted[constant.StringVal(c.Val())] = true
		}
	}
}

// validateEmitters refuses a channel whose token production code never
// uses: nothing can emit it, so its registry row, policy and frontend
// contract describe a channel that never carries a frame.
func validateEmitters(channels []channelDecl, bindings map[string]bindingDecl, emitted map[string]bool) error {
	var errs []string
	for _, ch := range channels {
		if b, ok := bindings[ch.WireName]; ok && !emitted[ch.WireName] {
			errs = append(errs, fmt.Sprintf("%s: channel %q (%s) has no emitter: no production code uses its token; delete the channel or emit it", b.DeclPos, ch.WireName, ch.ConstName))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

func inspectFileForBindings(
	fset *token.FileSet,
	root, pkgPath string,
	file *ast.File,
	info *types.Info,
	byWire map[string]channelDecl,
	bindings map[string]bindingDecl,
) error {
	// Track top-level const declarations of Typed[P], Signal, EmptySignal.
	constTokenNodes := map[ast.Node]bool{}
	registeredConsts := map[*types.Const]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				obj, ok := info.Defs[name].(*types.Const)
				if !ok {
					continue
				}
				kind, payload, matched := classifyTokenType(obj.Type())
				if !matched {
					continue
				}
				registeredConsts[obj] = true
				if i < len(vs.Values) {
					constTokenNodes[vs.Values[i]] = true
				}
				if obj.Val() == nil || obj.Val().Kind() != constant.String {
					return fmt.Errorf("%s: %s must have a constant string channel value", relPos(fset, root, name.Pos()), name.Name)
				}
				wire := constant.StringVal(obj.Val())
				ch, known := byWire[wire]
				if !known {
					return fmt.Errorf("%s: %s binds unknown channel %q (not in internal/eventchan/channels.go)", relPos(fset, root, name.Pos()), name.Name, wire)
				}
				if prev, dup := bindings[wire]; dup {
					return fmt.Errorf("duplicate typed channel binding for %q: %s and %s", wire, prev.DeclPos, relPos(fset, root, name.Pos()))
				}
				bindings[wire] = bindingDecl{
					WireName:    wire,
					ConstName:   ch.ConstName,
					Kind:        kind,
					PayloadType: payload,
					DeclPos:     relPos(fset, root, name.Pos()),
					PkgPath:     pkgPath,
				}
			}
		}
	}

	// Reject ad hoc Typed[P] / Signal / EmptySignal constructions outside
	// package-level const declarations: type conversions, local consts, and
	// implicitly typed string constants (e.g. `var c eventchan.Typed[int] = "x"`).
	if pkgPath != eventchanPkgPath {
		var badErr error
		ast.Inspect(file, func(n ast.Node) bool {
			if badErr != nil {
				return false
			}
			if constTokenNodes[n] {
				return false
			}
			if ident, ok := n.(*ast.Ident); ok {
				if c, ok := info.Defs[ident].(*types.Const); ok && !registeredConsts[c] {
					if _, _, matched := classifyTokenType(c.Type()); matched {
						badErr = fmt.Errorf("%s: local const %s of token type %s must be declared at package level", relPos(fset, root, ident.Pos()), ident.Name, c.Type())
						return false
					}
				}
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if tv, ok := info.Types[call.Fun]; ok && tv.IsType() {
					if _, _, matched := classifyTokenType(tv.Type); matched {
						badErr = fmt.Errorf("%s: ad hoc %s construction outside package-level const declaration", relPos(fset, root, call.Pos()), tv.Type)
						return false
					}
				}
			}
			if expr, ok := n.(ast.Expr); ok {
				tv, ok := info.Types[expr]
				if !ok || tv.Value == nil {
					return true
				}
				if _, _, matched := classifyTokenType(tv.Type); !matched {
					return true
				}
				if isPackageTokenConstRef(expr, info) {
					return true
				}
				badErr = fmt.Errorf("%s: ad hoc %s constant value outside package-level const declaration", relPos(fset, root, expr.Pos()), tv.Type)
				return false
			}
			return true
		})
		if badErr != nil {
			return badErr
		}
	}

	// Reject any production reference (direct call, method value, or method
	// expression) to EventBus's untyped Emit/EmitEntity/EmitScoped methods
	// outside internal/transport. Production publishers must use EmitEvent
	// with a compile-time typed eventchan.Event.
	if pkgPath != modulePath+"/internal/transport" {
		const transportPkgPath = modulePath + "/internal/transport"
		for ident, obj := range info.Uses {
			fn, ok := obj.(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != transportPkgPath {
				continue
			}
			switch fn.Name() {
			case "Emit", "EmitEntity", "EmitScoped":
			default:
				continue
			}
			sig, ok := fn.Type().(*types.Signature)
			if !ok || sig.Recv() == nil {
				continue
			}
			recv := sig.Recv().Type()
			if ptr, isPtr := recv.(*types.Pointer); isPtr {
				recv = ptr.Elem()
			}
			if named, ok := recv.(*types.Named); ok && named.Obj().Name() == "EventBus" {
				return fmt.Errorf("%s: untyped (*transport.EventBus).%s is restricted to internal/transport; use EmitEvent with a typed eventchan.Event", relPos(fset, root, ident.Pos()), fn.Name())
			}
		}
	}

	return nil
}

func isPackageTokenConstRef(expr ast.Expr, info *types.Info) bool {
	var ident *ast.Ident
	switch e := expr.(type) {
	case *ast.Ident:
		ident = e
	case *ast.SelectorExpr:
		ident = e.Sel
	default:
		return false
	}
	c, ok := info.Uses[ident].(*types.Const)
	if !ok || c.Parent() == nil || c.Pkg() == nil || c.Parent() != c.Pkg().Scope() {
		return false
	}
	_, _, matched := classifyTokenType(c.Type())
	return matched
}

func classifyTokenType(typ types.Type) (tokenKind, types.Type, bool) {
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != eventchanPkgPath {
		return 0, nil, false
	}
	switch named.Obj().Name() {
	case "Typed":
		targs := named.TypeArgs()
		if targs == nil || targs.Len() != 1 {
			return 0, nil, false
		}
		return tokenTyped, targs.At(0), true
	case "Signal":
		return tokenSignal, nil, true
	case "EmptySignal":
		return tokenEmptySignal, nil, true
	default:
		return 0, nil, false
	}
}

func validateBindings(
	channels []channelDecl,
	policies map[string]policyFlags,
	bindings map[string]bindingDecl,
	ifaces scopeInterfaces,
) error {
	if ifaces.threadIDProvider == nil || ifaces.scopeRootProvider == nil {
		return errors.New("could not load eventscope.ThreadIDProvider / ScopeRootProvider interfaces")
	}
	var errs []string
	for _, ch := range channels {
		b, ok := bindings[ch.WireName]
		if !ok {
			errs = append(errs, fmt.Sprintf("channel %q (%s) has no eventchan.Typed/Signal/EmptySignal declaration", ch.WireName, ch.ConstName))
			continue
		}
		if b.Kind == tokenTyped {
			if isAnyOrRawMap(b.PayloadType) {
				errs = append(errs, fmt.Sprintf("%s: channel %q uses untyped payload %s (must be a concrete struct or slice)", b.DeclPos, ch.WireName, b.PayloadType))
			}
		}
		pol := policies[ch.WireName]
		if pol.EntityFiltered {
			if b.Kind != tokenTyped || !implementsInterface(b.PayloadType, ifaces.threadIDProvider) {
				errs = append(errs, fmt.Sprintf("%s: EntityFiltered channel %q payload %v must implement eventscope.ThreadIDProvider", b.DeclPos, ch.WireName, b.PayloadType))
			}
		}
		if pol.TranscriptScopeFiltered {
			if b.Kind != tokenTyped || !implementsInterface(b.PayloadType, ifaces.scopeRootProvider) {
				errs = append(errs, fmt.Sprintf("%s: TranscriptScopeFiltered channel %q payload %v must implement eventscope.ScopeRootProvider", b.DeclPos, ch.WireName, b.PayloadType))
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

func isAnyOrRawMap(t types.Type) bool {
	if t == nil {
		return true
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Interface:
		return u.NumMethods() == 0
	case *types.Map:
		return true
	}
	return false
}

func implementsInterface(t types.Type, iface *types.Interface) bool {
	// Check the exact emitted payload type's method set: eventchan.Typed[P].With(p)
	// boxes a value of type P into any, so pointer-receiver methods on *P are NOT
	// visible to runtime type assertions when P is emitted by value.
	return t != nil && types.Implements(t, iface)
}

func relPos(fset *token.FileSet, root string, pos token.Pos) string {
	p := fset.Position(pos)
	if r, err := filepath.Rel(root, p.Filename); err == nil {
		return fmt.Sprintf("%s:%d", filepath.ToSlash(r), p.Line)
	}
	return p.String()
}

func renderGoAll(channels []channelDecl) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("// Code generated by internal/eventgen. DO NOT EDIT.\n")
	buf.WriteString("// Run \"make eventgen\" to regenerate.\n\n")
	buf.WriteString("package eventchan\n\n")
	buf.WriteString("// All returns a fresh sorted slice of every declared event channel.\n")
	buf.WriteString("func All() []Channel {\n")
	buf.WriteString("\treturn []Channel{\n")
	for _, ch := range channels {
		fmt.Fprintf(&buf, "\t\t%s,\n", ch.ConstName)
	}
	buf.WriteString("\t}\n")
	buf.WriteString("}\n")
	return format.Source(buf.Bytes())
}
