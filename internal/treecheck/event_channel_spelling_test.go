package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"
)

// Go's untyped string constants are the hole the eventchan.Channel
// newtype cannot close on its own: `a.emit("provider:usage", x)` still
// compiles, because an untyped literal is assignable to any string type.
// The type stops a channel VARIABLE crossing without an explicit
// conversion; this test stops a literal.
//
// Together they are the guarantee: a Go emit site names a channel that
// internal/eventchan declares (and therefore that channelPolicies
// classifies — internal/transport's two cross-check tests pin that), or
// it spells eventchan.Channel(...) and is visibly an escape hatch.
//
// Scope is production sources only. Test files legitimately emit
// throwaway channel names ("ch1", "test:seq") to exercise the bus
// itself, and those are not emit sites anyone ships.

// eventEmitFuncNames are the call names whose FIRST argument is an event
// channel. Matched on the function name alone — `a.emit`, `h.app.emit`,
// `r.emit`, `e.emitter.Emit` and a bare `emit` all resolve to the same
// name — which is why unrelated Emit methods need the exemption below.
var eventEmitFuncNames = map[string]bool{
	"emit":      true,
	"emitEvent": true,
	"Emit":      true,
}

// nonChannelEmitters are packages whose `Emit` takes something other
// than an event channel, so their literals are not this test's business.
// Keyed by the path prefix a scanned file starts with.
var nonChannelEmitters = []string{
	// mcpstatus.StatusBus.Emit(ServerStatus) — an in-process fan-out
	// with no wire channel at all.
	"internal/mcpstatus/",
}

// emitSiteCheck reads every production Go source under the build's
// package roots and fails on an emit call whose channel argument is a bare
// string literal — or a named UNTYPED string
// constant from the same package, which is the same hole one indirection
// away: `const fooChannel = "provider:foo"` is assignable to
// eventchan.Channel without a conversion, so it evades the newtype AND
// the literal check, and it is exactly the pattern X4 deleted from four
// files (root/store lens finding 1, 2026-08-25). A TYPED constant
// (`const x = eventchan.Foo`, screenshot.InstallEventName) and a typed
// parameter/variable stay legitimate: the newtype already vouches for
// those.
//
// Known residual holes (verified absent today; do not over-trust the
// guard): a FUNCTION-LOCAL untyped const (the scan walks top-level
// decls only), a const built by string CONCATENATION (the scan requires
// a plain literal), and a CROSS-PACKAGE exported untyped const spelled
// as a SelectorExpr. Closing them needs go/types resolution; revisit if
// one ever appears.
func emitSiteCheck() goFileCheck {
	var offenders []string
	// Per-directory (= per-package) names of constants declared as an
	// untyped string literal. Only those are assignable to
	// eventchan.Channel without a conversion — `const x string = "…"`
	// would not compile at an emit site.
	untypedStringConsts := map[string]map[string]bool{}
	// An emit site that names an identifier, decided once every file of
	// its package has been read.
	type identSite struct{ dir, name, at, call string }
	var identSites []identSite
	return goFileCheck{
		name: "EmitSitesNameAnEventChannelConstant",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if strings.HasSuffix(path, "_test.go") || skipEmitScan(path) {
				return
			}
			dir := sourceDir(path)
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					value, ok := spec.(*ast.ValueSpec)
					if !ok || value.Type != nil {
						continue
					}
					for i, name := range value.Names {
						if i >= len(value.Values) {
							continue
						}
						if lit, ok := value.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if untypedStringConsts[dir] == nil {
								untypedStringConsts[dir] = map[string]bool{}
							}
							untypedStringConsts[dir][name.Name] = true
						}
					}
				}
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				if !eventEmitFuncNames[emitCallName(call.Fun)] {
					return true
				}
				switch arg := call.Args[0].(type) {
				case *ast.BasicLit:
					if arg.Kind == token.STRING {
						offenders = append(offenders, fmt.Sprintf("%s: %s(%s, …)",
							fset.Position(call.Pos()), emitCallName(call.Fun), arg.Value))
					}
				case *ast.Ident:
					identSites = append(identSites, identSite{dir, arg.Name, fset.Position(call.Pos()).String(), emitCallName(call.Fun)})
				}
				return true
			})
		},
		report: func(t *testing.T) {
			for _, site := range identSites {
				if untypedStringConsts[site.dir][site.name] {
					offenders = append(offenders, fmt.Sprintf("%s: %s(%s, …) — %s is an untyped string constant",
						site.at, site.call, site.name, site.name))
				}
			}
			if len(offenders) == 0 {
				return
			}
			sort.Strings(offenders)
			t.Errorf("%d emit site(s) name a channel as a bare string literal:\n  %s\n\n"+
				"Use the internal/eventchan constant instead. If the channel is genuinely "+
				"caller-named (the harness escape hatches), spell eventchan.Channel(name) so "+
				"the fail-closed loopback-only default is a visible choice.",
				len(offenders), strings.Join(offenders, "\n  "))
		},
	}
}

// sourceDir is the per-package grouping key for the untyped-const scan:
// one directory is one package in this repo.
func sourceDir(path string) string {
	normalized := strings.ReplaceAll(path, "\\", "/")
	if i := strings.LastIndex(normalized, "/"); i >= 0 {
		return normalized[:i]
	}
	return "."
}

func skipEmitScan(path string) bool {
	normalized := strings.ReplaceAll(path, "\\", "/")
	for _, prefix := range nonChannelEmitters {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

// emitCallName returns the called function's own name, ignoring whatever
// it hangs off: `emit`, `a.emit`, and `e.emitter.Emit` all yield the
// trailing identifier.
func emitCallName(fun ast.Expr) string {
	switch typed := fun.(type) {
	case *ast.Ident:
		return typed.Name
	case *ast.SelectorExpr:
		return typed.Sel.Name
	default:
		return ""
	}
}

var allowedRawEventFiles = map[string]bool{
	"internal/app/app_emit.go":       true,
	"internal/app/app_harness.go":    true,
	"internal/harnessrpc/harness.go": true,
	"internal/harnessrpc/host.go":    true,
	"internal/harnessrpc/replay.go":  true,
}

var allowedUntypedBusEmitFiles = map[string]bool{
	"internal/transport/eventbus.go": true,
}

const eventchanImportPath = "agent-overflow/internal/eventchan"

// eventchanImportAliases returns the local identifier aliases bound to
// internal/eventchan in file, plus whether the package was dot-imported.
func eventchanImportAliases(file *ast.File) (map[string]bool, bool) {
	var aliases map[string]bool
	dotImported := false
	for _, imp := range file.Imports {
		if strings.Trim(imp.Path.Value, `"`) != eventchanImportPath {
			continue
		}
		if imp.Name == nil {
			if aliases == nil {
				aliases = map[string]bool{}
			}
			aliases["eventchan"] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
		case ".":
			dotImported = true
		default:
			if aliases == nil {
				aliases = map[string]bool{}
			}
			aliases[imp.Name.Name] = true
		}
	}
	return aliases, dotImported
}

// rawEventEmissionCheck locks down the untyped event escape hatches
// (`eventchan.Raw`, `emitRaw`, `EmitRaw`, 2-arg `Emit`, `EmitEntity`,
// `EmitScoped`) in production code so new producers must publish through
// compile-time typed `eventchan.Typed`/`Signal`/`EmptySignal` declarations
// verified by `internal/eventgen`.
func rawEventEmissionCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "RawEventEmissionRestrictedToHarness",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			offenders = append(offenders, collectRawEventEmissionOffenders(fset, path, file)...)
		},
		report: func(t *testing.T) {
			if len(offenders) == 0 {
				return
			}
			sort.Strings(offenders)
			t.Errorf("%d production site(s) use raw untyped event emission outside the harness adapters:\n  %s\n\n"+
				"Declare an eventchan.Typed[P], eventchan.Signal, or eventchan.EmptySignal constant "+
				"in the owning package and publish a typed eventchan.Event instead.",
				len(offenders), strings.Join(offenders, "\n  "))
		},
	}
}

func collectRawEventEmissionOffenders(fset *token.FileSet, path string, file *ast.File) []string {
	if strings.HasSuffix(path, "_test.go") {
		return nil
	}
	normalized := strings.ReplaceAll(path, "\\", "/")
	allowRaw := allowedRawEventFiles[normalized]
	allowUntypedBus := allowedUntypedBusEmitFiles[normalized]
	if allowRaw && allowUntypedBus {
		return nil
	}
	var offenders []string
	aliases, dotImported := eventchanImportAliases(file)
	selIdents := map[*ast.Ident]bool{}
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				if !allowUntypedBus && sel.Sel.Name == "Emit" && len(n.Args) == 2 {
					offenders = append(offenders, fmt.Sprintf("%s: %s(…)", fset.Position(n.Pos()), sel.Sel.Name))
				}
			}
		case *ast.SelectorExpr:
			selIdents[n.Sel] = true
			if !allowRaw {
				if pkg, ok := n.X.(*ast.Ident); ok && aliases[pkg.Name] && n.Sel.Name == "Raw" {
					offenders = append(offenders, fmt.Sprintf("%s: %s.Raw", fset.Position(n.Pos()), pkg.Name))
					return true
				}
				if n.Sel.Name == "emitRaw" || n.Sel.Name == "EmitRaw" {
					offenders = append(offenders, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), n.Sel.Name))
					return true
				}
			}
			if !allowUntypedBus && (n.Sel.Name == "EmitEntity" || n.Sel.Name == "EmitScoped") {
				offenders = append(offenders, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), n.Sel.Name))
			}
		case *ast.Ident:
			if selIdents[n] {
				return true
			}
			if !allowRaw && ((dotImported && n.Name == "Raw") || n.Name == "emitRaw" || n.Name == "EmitRaw") {
				offenders = append(offenders, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), n.Name))
			}
		}
		return true
	})
	return offenders
}

func TestRawEventEmissionCheck(t *testing.T) {
	t.Parallel()
	parse := func(t *testing.T, src string) (*token.FileSet, *ast.File) {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "sample.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return fset, file
	}

	t.Run("rejects untyped 2-arg Emit and raw helpers in production packages", func(t *testing.T) {
		src := `package sample
import ec "agent-overflow/internal/eventchan"
func f(bus any, a any) {
	bus.Emit("ch", 123)
	bus.EmitEntity("ch", "t1", 123)
	bus.EmitScoped("ch", "t1", "", 123)
	a.emitRaw("ch", 123)
	_ = ec.Raw("ch", 123)
	_ = bus.EmitScoped
	_ = ec.Raw
}`
		fset, file := parse(t, src)
		got := collectRawEventEmissionOffenders(fset, "internal/sample/sample.go", file)
		if len(got) != 7 {
			t.Fatalf("got %d offenders (%v), want 7", len(got), got)
		}
	})

	t.Run("permits 1-arg typed Emit in production packages", func(t *testing.T) {
		src := `package sample
func f(bus any, evt any) {
	bus.Emit(evt)
}`
		fset, file := parse(t, src)
		got := collectRawEventEmissionOffenders(fset, "internal/sample/sample.go", file)
		if len(got) != 0 {
			t.Fatalf("unexpected offenders for 1-arg Emit: %v", got)
		}
	})
}
