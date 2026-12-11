// methodgen produces internal/transport/methods_gen.go: a static map
// of every exported method the wire-level dispatcher should expose,
// keyed by name. The scan targets are the receiverSpecs list below —
// one entry today (the internal/app App promoted by the root wrapper),
// an explicit list because
// docs/architecture/root-decomposition.md promotes services into
// internal packages that keep registering under main.App. Used by:
//
//   - production: NewMethodRegistry() returns the map; the runtime
//     dispatcher's allow-list is set to its keys, so methods marked
//     //wails:ignore in source stay unreachable on the wire.
//
//   - CI gate: internal/transport/methods_gen_test.go runs `go run ./internal/
//     transport/methodgen` into a tempdir and diffs the result against
//     the committed files. Drift fails CI so a developer who adds an
//     App method without regenerating gets a fast signal.
//
// Every collected method must carry a `//ao:scope <name>` directive in
// its doc comment, in the same comment-directive form as
// //wails:ignore, naming a scope internal/transport/scopes.go declares;
// an optional `//ao:stepup` line marks the calls that re-key the system
// (docs/specs/remote-access.md §4, §5), and an optional `//ao:remote` line
// marks the calls that exist only for remote access, which a build
// without remote access refuses (internal/buildvariant). A method with no scope, or one
// naming a scope nobody declared, fails the run with every offending
// name listed — the completeness gate is the generator, not a test.
//
// Every collected method also carries a ROUTE, naming which attached
// backend the call belongs to (docs/specs/remote-access.md §10). Three of
// the six values are INFERRED from the method's first non-context
// parameter: a parameter NAMED threadID means `thread`, projectID means
// `project`, and one TYPED gitapp.WorkspaceRef means `workspace` (the
// project id inside the ref). Thread and project ids are minted to be
// unique across backends (internal/entityid), so a client resolves them
// with no other help, and a workspace ref carries one of them.
// Everything else declares `//ao:route home|selected|all`, and an
// explicit directive overrides the inference where a case needs it.
// Unrouted fails the run exactly as unscoped does: an unclassified
// method is one nobody decided about, and on a multi-backend client it
// would silently answer from whichever socket happened to be first.
//
// The table is mirrored into TypeScript at
// frontend/src/lib/transport/methodRoutes.ts by the same run, because
// the client is the only consumer of the column and two hand-kept copies
// agree only until the first edit.
//
// An optional `//ao:budget <duration>` declares how long a method's server
// side may run when that is longer than defaultBudget: a commit's hooks, a
// text generation, a download. Both tables carry it, so every client's wait
// is the server's declared budget plus answerMargin, derived rather than
// restated (docs/architecture/transport.md#method-budgets).
//
// Method-name -> FNV-1a-32 ID map matches Wails' internal/hash.Fnv
// (verified at v3.0.0-alpha.76 against the generated frontend bindings:
// fnvHash("main.App.ArchiveProject") == 1352159878).
//
// Run via:
//
//	go run ./internal/transport/methodgen [-out internal/transport/methods_gen.go]
//	  [-ts-out frontend/src/lib/transport/methodRoutes.ts]
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"hash/fnv"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultOut   = "internal/transport/methods_gen.go"
	defaultTSOut = "frontend/src/lib/transport/methodRoutes.ts"
)

// receiverSpec names one scan target: a directory of Go source, the
// receiver type declared in it, and the package/type labels its
// methods register under on the wire.
//
// Package and TypeName are the FQN parts, NOT facts about where the
// code lives: the dispatcher takes both as plain strings from
// RegisterOptions (see docs/architecture/root-decomposition.md § Wire
// compatibility), so a service promoted into internal/<pkg> keeps
// registering as "main"/"App" and its method IDs never move. That is
// what lets this list grow a second directory without a wire
// migration.
type receiverSpec struct {
	// Dir is the directory to scan, relative to the repo root.
	Dir string
	// Receiver is the receiver type name as spelled in SOURCE:
	// func (x *Receiver) Method(...). Pointer receivers only, same as
	// Wails' own generator.
	Receiver string
	// Package is the registered package label used in the FQN.
	Package string
	// TypeName is the registered type label used in the FQN. Empty
	// means "same as Receiver" — set it only when a receiver registers
	// under a different name than it is declared with.
	TypeName string
}

// fqnType is the type label this spec's methods hash under.
func (s receiverSpec) fqnType() string {
	if s.TypeName != "" {
		return s.TypeName
	}
	return s.Receiver
}

// receiverSpecs is the full set of receivers whose methods belong in
// the generated table. One entry today: the App implementation in
// internal/app, promoted by the root wrapper and registered as
// main.App.<Method>.
//
// Harness (also a repo-root receiver registered as main.Harness) is
// deliberately absent. The generated table is the App allow-list —
// bootTransport passes NewMethodAllowList() only on the App
// registration — while Harness registers unfiltered, receiver-level
// LocalOnly, and only under the --harness boot path. Listing it here
// would put boot-mode-only methods into the production allow-list and
// give them scope rows, which is the opposite of what receiver-level
// LocalOnly says about them: no grant reaches host tooling.
var receiverSpecs = []receiverSpec{
	{Dir: "internal/app", Receiver: "App", Package: "main"},
}

// internalMethodsPath is the skip list's source file. Named once so the
// input manifest and the parser cannot point at different files.
func internalMethodsPath(root string) string {
	return filepath.Join(root, "internal/transport/internalmethods.go")
}

// loadInternalSkipList parses internal/transport/internalmethods.go
// for the var InternalServiceMethods literal and returns its keys as a
// skip set, so the runtime dispatcher and the codegen tool stay in
// sync. Failure to parse is fatal — methodgen would otherwise silently
// expose framework lifecycle methods.
func loadInternalSkipList(root string) (map[string]bool, error) {
	internalServiceMethods := map[string]bool{}
	target := internalMethodsPath(root)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, target, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", target, err)
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "InternalServiceMethods" {
				continue
			}
			cl, ok := vs.Values[0].(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, e := range cl.Elts {
				kv, ok := e.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				lit, ok := kv.Key.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				key, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				internalServiceMethods[key] = true
			}
		}
	}
	if len(internalServiceMethods) == 0 {
		return nil, fmt.Errorf("InternalServiceMethods set is empty in %s", target)
	}
	return internalServiceMethods, nil
}

// scopesPath is the scope vocabulary's source file. Named once for the
// same reason internalMethodsPath is: the input manifest and the parser
// must never point at different files.
func scopesPath(root string) string {
	return filepath.Join(root, "internal/transport/scopes.go")
}

// loadScopeVocabulary parses internal/transport/scopes.go for the
// `Scope` constant block and returns the declared spellings.
//
// Parsed rather than restated. This tool cannot import the package it
// generates into — a broken methods_gen.go would then stop the very run
// that fixes it — so the alternative to reading the source is a third
// copy of the vocabulary, which is one more place for a typo to hide.
// An empty result is fatal: a vocabulary nobody declared would refuse
// every annotation in the tree.
func loadScopeVocabulary(root string) (map[string]bool, error) {
	target := scopesPath(root)
	scopes, err := constStringSet(target, "Scope")
	if err != nil {
		return nil, err
	}
	if len(scopes) == 0 {
		return nil, fmt.Errorf("no Scope constants found in %s", target)
	}
	return scopes, nil
}

// routesPath is the route vocabulary's source file. Named once for the
// same reason scopesPath is.
func routesPath(root string) string {
	return filepath.Join(root, "internal/transport/routes.go")
}

// loadRouteVocabulary parses internal/transport/routes.go for the
// `MethodRoute` constant block and returns the declared spellings.
//
// Parsed rather than restated, for the reason loadScopeVocabulary is:
// this tool cannot import the package it generates into. An empty result
// is fatal — a vocabulary nobody declared would refuse every annotation
// in the tree.
func loadRouteVocabulary(root string) (map[string]bool, error) {
	target := routesPath(root)
	routes, err := constStringSet(target, "MethodRoute")
	if err != nil {
		return nil, err
	}
	if len(routes) == 0 {
		return nil, fmt.Errorf("no MethodRoute constants found in %s", target)
	}
	return routes, nil
}

// constStringSet returns every string literal assigned to a constant of
// the named type in one file. Shared by the scope and route vocabulary
// readers so the two cannot drift in how they read a const block.
func constStringSet(target, typeName string) (map[string]bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, target, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", target, err)
	}
	out := map[string]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		// A grouped const carries its type forward when a spec omits
		// it, so track the last one seen rather than reading each spec
		// in isolation.
		var groupType string
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if ident, ok := vs.Type.(*ast.Ident); ok {
				groupType = ident.Name
			}
			if groupType != typeName {
				continue
			}
			for _, value := range vs.Values {
				lit, ok := value.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				name, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				out[name] = true
			}
		}
	}
	return out, nil
}

// The routes methodgen infers from a parameter NAME, and the name each
// is inferred from. Declared here rather than inline so the inference
// rule and its error messages read off one table. The third inferred
// route, `workspace`, is keyed by parameter TYPE (workspaceRefType).
var inferredRoutes = []struct {
	param string
	route string
}{
	{param: "threadid", route: "thread"},
	{param: "projectid", route: "project"},
}

// workspaceRefType is the type whose first-parameter position infers the
// `workspace` route: `gitapp.WorkspaceRef`, or the `WorkspaceRef` alias
// internal/app declares for it. A checkout is addressed by project and
// path, and the project id inside the ref is what names the machine.
const workspaceRefType = "WorkspaceRef"

// idFamilyOrder is the declared vocabulary for //ao:family directives and the
// generated TypeScript IdFamily union.
var idFamilyOrder = []string{
	"project",           // project id held inside an args[0] struct field or leading parameter
	"workflowItem",      // workflow run or step itemID
	"terminal",          // terminal session terminalID
	"subscription",      // per-computer stream/subscription handle (callers pin backend)
	"trackerConnection", // issue tracker connectionID (callers pin backend)
	"threadGroup",       // sidebar thread group id
	"threadList",        // args[0] []string of thread IDs that must share one computer
}

// inferredFamilies maps a home-routed method's first non-context parameter name
// (lowercased) to its entity ID family when no explicit //ao:family directive is
// given.
var inferredFamilies = []struct {
	param  string
	family string
}{
	{param: "itemid", family: "workflowItem"},
	{param: "terminalid", family: "terminal"},
	{param: "subscriptionid", family: "subscription"},
	{param: "connectionid", family: "trackerConnection"},
}

func isValidIDFamily(family string) bool {
	return slices.Contains(idFamilyOrder, family)
}

// MethodEntry is one row in the generated map.
type MethodEntry struct {
	Name   string
	ID     uint32
	FQN    string
	Scope  string
	Route  string
	StepUp bool
	Remote bool
	// CallerBound comes from //ao:callerbound.
	CallerBound bool
	// Bridge comes from //ao:bridge: allowed across a peer-outdated wire
	// protocol mismatch so the client can drive remote updates and step-up.
	Bridge bool
	// Budget comes from //ao:budget; zero means defaultBudget.
	Budget time.Duration
	// Family and optional FamilyField classify a home-routed method's entity ID
	// family for client-side routing (ROUTE_BY_ID_FAMILY in methodRoutes.ts).
	Family      string
	FamilyField string
	// TakesContext reports a leading context.Context parameter. It is not
	// rendered: checkLeadingContext reads it.
	TakesContext bool
}

// defaultBudget is how long a method that declares no //ao:budget may run
// on the server: the bound of one git, gh or glab subprocess or one forge
// request. answerMargin is how much longer than its method's budget a
// client waits, so the server's answer, its own timeout included, reaches
// the caller first. maxBudget refuses a typo of a unit.
const (
	defaultBudget = 45 * time.Second
	answerMargin  = 15 * time.Second
	maxBudget     = 24 * time.Hour
)

func main() {
	out := flag.String("out", defaultOut, "output file path (relative to repo root)")
	tsOut := flag.String("ts-out", defaultTSOut, "TypeScript route-mirror output path (relative to repo root)")
	rootFlag := flag.String("root", ".", "repository root every receiverSpec.Dir resolves against")
	inputs := flag.String("inputs", "", "write the list of files read, one per line, to this path (for the freshness gate)")
	flag.Parse()

	root := *rootFlag

	skip, err := loadInternalSkipList(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: %v\n", err)
		os.Exit(1)
	}

	scopes, err := loadScopeVocabulary(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: %v\n", err)
		os.Exit(1)
	}

	routes, err := loadRouteVocabulary(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: %v\n", err)
		os.Exit(1)
	}

	entries, err := scanReceivers(root, receiverSpecs, skip, scopes, routes)
	if err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: %v\n", err)
		os.Exit(1)
	}

	if err := checkLeadingContext(entries, legacyCtxlessMethods); err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: %v\n", err)
		os.Exit(1)
	}

	body, err := renderFile(entries)
	if err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: render: %v\n", err)
		os.Exit(1)
	}

	// gofmt the generated source so the committed file stays format-clean
	// and the in-sync CI gate (methods_gen_test.go) keeps matching even
	// after a repo-wide gofmt pass.
	body, err = format.Source(body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: format: %v\n", err)
		os.Exit(1)
	}

	// Absolute -out path: write directly. Relative: resolve under root
	// so `go run` from any cwd lands the file in the canonical spot.
	target := *out
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	if err := os.WriteFile(target, body, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: write %s: %v\n", target, err)
		os.Exit(1)
	}

	// The TS mirror is written by the SAME run, unconditionally. It
	// carries one column of the table above for a consumer that cannot
	// read Go, and a second command to run is a second command to
	// forget — the drift gate would then fail on a file the developer
	// had no reason to think was stale.
	tsTarget := *tsOut
	if !filepath.IsAbs(tsTarget) {
		tsTarget = filepath.Join(root, tsTarget)
	}
	if err := os.WriteFile(tsTarget, renderTS(entries), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "methodgen: write %s: %v\n", tsTarget, err)
		os.Exit(1)
	}

	if *inputs != "" {
		if err := writeInputManifest(root, receiverSpecs, *inputs); err != nil {
			fmt.Fprintf(os.Stderr, "methodgen: inputs: %v\n", err)
			os.Exit(1)
		}
	}

	fmt.Printf("methodgen: wrote %d methods to %s and %s\n", len(entries), target, tsTarget)
}

// writeInputManifest records every file this run read, one absolute path
// per line.
//
// It exists for the freshness gate, and for a reason that is invisible
// from either side alone: `go test` keys its result cache on the files the
// TEST PROCESS opens, and the gate reads none of this source — it shells
// out to this tool. So a change under internal/app leaves the gate's
// cached PASS standing, and a newly exported App method reaches a green
// `make go-test` while methods_gen.go still does not declare it. That is
// not hypothetical: it is how the RedeemPairing/RenewSession pair got past
// a full six-gate run (2026-08-30). The gate reads this manifest's files
// so the cache key covers what the generator actually parsed.
func writeInputManifest(root string, specs []receiverSpec, target string) error {
	paths := []string{internalMethodsPath(root), scopesPath(root), routesPath(root), legacyCtxlessPath(root)}
	for _, spec := range specs {
		// The DIRECTORY as well as its files. Go's cache hashes a file by
		// content but a directory by its entry list, and only the second
		// notices the case that matters most here: a file that did not
		// exist on the cached run. Declaring a new App method is exactly
		// that — usually a whole new file.
		paths = append(paths, filepath.Join(root, spec.Dir))
		files, err := specFiles(root, spec)
		if err != nil {
			return err
		}
		paths = append(paths, files...)
	}
	return os.WriteFile(target, []byte(strings.Join(paths, "\n")+"\n"), 0644)
}

// specFiles lists one spec directory's production Go source, sorted.
//
// Its own function because two callers must never disagree about which
// files the generator reads: scanReceivers parses them, and
// writeInputManifest names them for the freshness gate's cache key.
func specFiles(root string, spec receiverSpec) ([]string, error) {
	dir := filepath.Join(root, spec.Dir)
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read receiver dir %s: %w", dir, err)
	}
	var paths []string
	for _, de := range dirEntries {
		if de.IsDir() || filepath.Ext(de.Name()) != ".go" {
			continue
		}
		// Skip *_test.go — bindings only consider production code.
		if strings.HasSuffix(de.Name(), "_test.go") {
			continue
		}
		paths = append(paths, filepath.Join(dir, de.Name()))
	}
	sort.Strings(paths)
	return paths, nil
}

// scanReceivers walks every spec's directory and extracts each
// exported method on that spec's receiver type, honouring
// //wails:ignore and the internal skip set. The merged result is
// sorted by method name, so the emitted table does not depend on spec
// order or on directory iteration order.
//
// Method names share ONE namespace across receivers — the dispatcher
// falls back to name lookup when a frame carries no ID, and refuses a
// duplicate at Register time (transport.Dispatcher.byName). Refuse it
// here too, so a shadowing method fails codegen rather than boot.
//
// Classification is mandatory and is enforced here rather than by a
// test: an unannotated method is a method nobody decided about, and the
// generator is the one gate that runs before the name reaches the wire
// at all. Every offending name is collected and reported together, so
// one run tells a developer everything they have to classify.
func scanReceivers(root string, specs []receiverSpec, skip, scopes, routes map[string]bool) ([]MethodEntry, error) {
	fset := token.NewFileSet()
	var entries []MethodEntry
	// method name -> the FQN that claimed it, for the collision report.
	claimed := map[string]string{}
	// Annotation faults, collected across every spec and reported once.
	var unannotated, undeclared, unrouted, undeclaredRoute []string

	for _, spec := range specs {
		paths, err := specFiles(root, spec)
		if err != nil {
			return nil, err
		}

		for _, path := range paths {
			file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			// A directory holds exactly one non-test package, so the
			// receiver-name match below already pins the package; the
			// only extra filter worth keeping is the external test
			// package that can legally share the directory.
			if strings.HasSuffix(file.Name.Name, "_test") {
				continue
			}
			contextName := contextImportName(file)

			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 {
					continue
				}
				if !isPointerReceiver(fn.Recv.List[0].Type, spec.Receiver) {
					continue
				}
				name := fn.Name.Name
				if !ast.IsExported(name) {
					continue
				}
				if skip[name] {
					continue
				}
				if hasWailsIgnore(fn.Doc) {
					continue
				}

				fqn := fmt.Sprintf("%s.%s.%s", spec.Package, spec.fqnType(), name)
				if prev, ok := claimed[name]; ok {
					return nil, fmt.Errorf("name collision between %s and %s on name %q (%s)",
						prev, fqn, name, path)
				}
				claimed[name] = fqn

				ann, err := methodAnnotations(fn.Doc)
				if err != nil {
					return nil, fmt.Errorf("%s (%s): %w", name, path, err)
				}
				scope, route := ann.scope, ann.route
				switch {
				case scope == "":
					unannotated = append(unannotated, name)
				case !scopes[scope]:
					undeclared = append(undeclared, fmt.Sprintf("%s (//ao:scope %s)", name, scope))
				}

				// An explicit directive wins over the inference, so a
				// method whose first parameter is a thread id but whose
				// call belongs to the page's own backend can say so.
				if route == "" {
					route = inferRoute(fn.Type.Params, contextName)
				}
				switch {
				case route == "":
					unrouted = append(unrouted, name)
				case !routes[route]:
					undeclaredRoute = append(undeclaredRoute, fmt.Sprintf("%s (//ao:route %s)", name, route))
				}

				family, familyField := ann.family, ann.familyField
				if family != "" && route != "home" {
					return nil, fmt.Errorf("%s (%s): %s %s only applies to home-routed methods (got route %q)", name, path, familyDirective, family, route)
				}
				if family == "" && route == "home" {
					family = inferFamily(fn.Type.Params, contextName)
				}

				entries = append(entries, MethodEntry{
					Name:        name,
					ID:          fnvHash(fqn),
					FQN:         fqn,
					Scope:       scope,
					Route:       route,
					StepUp:      ann.stepUp,
					Remote:      ann.remote,
					CallerBound: ann.callerBound,
					Bridge:      ann.bridge,
					Budget:      ann.budget,
					Family:      family,
					FamilyField: familyField,

					TakesContext: takesLeadingContext(fn.Type.Params, contextName),
				})
			}
		}
	}

	if len(unannotated) > 0 {
		sort.Strings(unannotated)
		return nil, fmt.Errorf("%d bound method(s) carry no //ao:scope annotation: %s\n"+
			"Every bound method is also a wire RPC, so each one declares the capability it exercises. "+
			"Add `//ao:scope <name>` to the doc comment, naming a scope internal/transport/scopes.go "+
			"declares, plus `//ao:stepup` if the call re-keys the system "+
			"(docs/specs/remote-access.md §5)", len(unannotated), strings.Join(unannotated, ", "))
	}
	if len(undeclared) > 0 {
		sort.Strings(undeclared)
		return nil, fmt.Errorf("%d bound method(s) name an undeclared scope: %s\nDeclared scopes: %s",
			len(undeclared), strings.Join(undeclared, ", "), strings.Join(slices.Sorted(maps.Keys(scopes)), ", "))
	}
	if len(unrouted) > 0 {
		sort.Strings(unrouted)
		return nil, fmt.Errorf("%d bound method(s) carry no route: %s\n"+
			"A client attached to several backends picks one before it writes a frame, so every bound method "+
			"says which (docs/specs/remote-access.md §10). `thread` and `project` are inferred from a first "+
			"parameter named threadID or projectID and `workspace` from a first parameter typed gitapp.WorkspaceRef; "+
			"everything else adds `//ao:route home|selected|all` to the "+
			"doc comment, naming a route internal/transport/routes.go declares",
			len(unrouted), strings.Join(unrouted, ", "))
	}
	if len(undeclaredRoute) > 0 {
		sort.Strings(undeclaredRoute)
		return nil, fmt.Errorf("%d bound method(s) name an undeclared route: %s\nDeclared routes: %s",
			len(undeclaredRoute), strings.Join(undeclaredRoute, ", "), strings.Join(slices.Sorted(maps.Keys(routes)), ", "))
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}

// inferRoute reads the route off the method's first non-context
// parameter, answering "" when nothing matches.
//
// Only two ids are inferrable, and it is not a naming convention that
// makes them so: thread ids and project ids are minted to be unique
// across BACKENDS (internal/entityid), so a client holding one can name
// the backend that owns it with no other help. Every other id in the
// tree is unique within one database, which is exactly why the rest of
// the table is authored rather than guessed.
//
// The comparison is case-insensitive because Go source spells the same
// parameter threadID and threadId in different files, and a route that
// depended on which would be a routing decision made by a typo.
func inferRoute(params *ast.FieldList, contextName string) string {
	if params == nil {
		return ""
	}
	for _, field := range params.List {
		if len(field.Names) == 0 {
			continue
		}
		if isContextType(field.Type, contextName) {
			continue
		}
		name := strings.ToLower(field.Names[0].Name)
		for _, candidate := range inferredRoutes {
			if name == candidate.param {
				return candidate.route
			}
		}
		if isWorkspaceRefType(field.Type) {
			return "workspace"
		}
		return ""
	}
	return ""
}

// inferFamily reads a home-routed method's entity ID family from its first
// non-context parameter name, returning "" when nothing matches.
func inferFamily(params *ast.FieldList, contextName string) string {
	if params == nil {
		return ""
	}
	for _, field := range params.List {
		if len(field.Names) == 0 {
			continue
		}
		if isContextType(field.Type, contextName) {
			continue
		}
		name := strings.ToLower(field.Names[0].Name)
		for _, candidate := range inferredFamilies {
			if name == candidate.param {
				return candidate.family
			}
		}
		return ""
	}
	return ""
}

// isWorkspaceRefType reports whether expr is gitapp.WorkspaceRef or the
// package-local WorkspaceRef alias. Matched by the type's NAME rather
// than resolved through the type checker, the same way the rest of this
// scan reads source: a first parameter called WorkspaceRef that is not
// gitapp's would be a naming collision worth a review, not a route.
func isWorkspaceRefType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name == workspaceRefType
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		return ok && pkg.Name == "gitapp" && t.Sel.Name == workspaceRefType
	}
	return false
}

// isContextType reports whether expr is context.Context, spelled through
// contextName, the name the method's file imports package context by
// (contextImportName). A bound method may take one as its leading parameter
// (transport.ClientFromContext reads the calling screen off it) and the
// generated TS bindings strip it, so it is never the parameter a route is
// inferred from.
func isContextType(expr ast.Expr, contextName string) bool {
	if contextName == "" {
		return false
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Context" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == contextName
}

// contextImportName is the name file refers to package context by, or ""
// when file does not import it by a usable name.
func contextImportName(file *ast.File) string {
	for _, spec := range file.Imports {
		if path, _ := strconv.Unquote(spec.Path.Value); path != "context" {
			continue
		}
		if spec.Name == nil {
			return "context"
		}
		if spec.Name.Name == "_" || spec.Name.Name == "." {
			return ""
		}
		return spec.Name.Name
	}
	return ""
}

// takesLeadingContext reports whether the first parameter is
// context.Context.
func takesLeadingContext(params *ast.FieldList, contextName string) bool {
	return params != nil && len(params.List) > 0 && isContextType(params.List[0].Type, contextName)
}

// checkLeadingContext requires every bound method to take a leading
// context.Context, except the names in legacy, which predate the rule.
// legacy only shrinks: a listed method that now takes a context, or a
// listed name no bound method has, fails until it is removed.
func checkLeadingContext(entries []MethodEntry, legacy []string) error {
	listed := make(map[string]bool, len(legacy))
	var problems []string
	for _, name := range legacy {
		if listed[name] {
			problems = append(problems, fmt.Sprintf("%s is listed twice in legacyCtxlessMethods", name))
		}
		listed[name] = true
	}
	var missing []string
	bound := make(map[string]bool, len(entries))
	for _, entry := range entries {
		bound[entry.Name] = true
		switch {
		case !entry.TakesContext && !listed[entry.Name]:
			missing = append(missing, entry.Name)
		case entry.TakesContext && listed[entry.Name]:
			problems = append(problems, fmt.Sprintf("%s takes a leading context; remove it from legacyCtxlessMethods", entry.Name))
		}
	}
	for _, name := range legacy {
		if !bound[name] {
			problems = append(problems, fmt.Sprintf("%s is no bound method; remove it from legacyCtxlessMethods", name))
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		problems = append(problems, fmt.Sprintf("%d bound method(s) take no leading ctx context.Context: %s\n"+
			"Add `ctx context.Context` as the first parameter; generated TypeScript strips it. "+
			"It carries the caller's identity and ends at server shutdown, not at the caller's "+
			"disconnect (internal/transport/callcontext.go). Work that outlives the call derives "+
			"from the App lifetime (lifeCtx) instead",
			len(missing), strings.Join(missing, ", ")))
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

// methodAnnotations reads the //ao: directives out of one method's doc
// comment: the mandatory `//ao:scope <name>`, the route override
// `//ao:route <name>`, the optional `//ao:stepup`, `//ao:remote` and
// `//ao:callerbound`, and the optional `//ao:budget <duration>`.
//
// Comment directives rather than struct tags or a side table, for the
// same reason //wails:ignore is one: the classification travels with the
// method through a rename, a move between files, and a grep, and a
// reviewer reading the method reads its authority in the same screen.
//
// An empty scope is returned as empty rather than as an error — the
// caller collects every unannotated name and reports them together,
// which is one useful failure instead of the first one alphabetically.
// A malformed or repeated directive IS an error: it is a typo in a line
// somebody wrote on purpose, and guessing which one they meant would
// silently classify a method.
func methodAnnotations(doc *ast.CommentGroup) (methodAnnotation, error) {
	var ann methodAnnotation
	if doc == nil {
		return ann, nil
	}
	for _, c := range doc.List {
		switch {
		case c.Text == stepUpDirective:
			ann.stepUp = true
		case c.Text == remoteDirective:
			ann.remote = true
		case c.Text == callerBoundDirective:
			ann.callerBound = true
		case c.Text == bridgeDirective:
			ann.bridge = true
		case strings.HasPrefix(c.Text, scopeDirective):
			value := strings.TrimSpace(strings.TrimPrefix(c.Text, scopeDirective))
			if value == "" {
				return methodAnnotation{}, fmt.Errorf("%s directive names no scope", scopeDirective)
			}
			if ann.scope != "" {
				return methodAnnotation{}, fmt.Errorf("two %s directives (%q and %q); a method exercises one capability",
					scopeDirective, ann.scope, value)
			}
			ann.scope = value
		case strings.HasPrefix(c.Text, routeDirective):
			value := strings.TrimSpace(strings.TrimPrefix(c.Text, routeDirective))
			if value == "" {
				return methodAnnotation{}, fmt.Errorf("%s directive names no route", routeDirective)
			}
			if ann.route != "" {
				return methodAnnotation{}, fmt.Errorf("two %s directives (%q and %q); a call belongs to one backend",
					routeDirective, ann.route, value)
			}
			ann.route = value
		case strings.HasPrefix(c.Text, budgetDirective):
			value := strings.TrimSpace(strings.TrimPrefix(c.Text, budgetDirective))
			if ann.budget != 0 {
				return methodAnnotation{}, fmt.Errorf("two %s directives; a method has one budget", budgetDirective)
			}
			budget, err := parseBudget(value)
			if err != nil {
				return methodAnnotation{}, err
			}
			ann.budget = budget
		case strings.HasPrefix(c.Text, familyDirective):
			value := strings.TrimSpace(strings.TrimPrefix(c.Text, familyDirective))
			if value == "" {
				return methodAnnotation{}, fmt.Errorf("%s directive names no family", familyDirective)
			}
			if ann.family != "" {
				return methodAnnotation{}, fmt.Errorf("two %s directives (%q and %q); a method belongs to one family",
					familyDirective, ann.family, value)
			}
			family, field, hasField := strings.Cut(value, ":")
			if !isValidIDFamily(family) {
				return methodAnnotation{}, fmt.Errorf("%s %q names an undeclared family (declared: %s)",
					familyDirective, family, strings.Join(idFamilyOrder, ", "))
			}
			if hasField && field == "" {
				return methodAnnotation{}, fmt.Errorf("%s %q has an empty field name after ':'", familyDirective, value)
			}
			if hasField && family == "threadList" {
				return methodAnnotation{}, fmt.Errorf("%s %q: threadList only supports a leading []string argument, not a field selector", familyDirective, value)
			}
			ann.family = family
			ann.familyField = field
		}
	}
	return ann, nil
}

// parseBudget reads one //ao:budget value: a Go duration longer than
// defaultBudget, which every method already has, and at most maxBudget.
func parseBudget(value string) (time.Duration, error) {
	budget, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a duration (\"10m\", \"90s\"): %w", budgetDirective, value, err)
	}
	if budget <= defaultBudget {
		return 0, fmt.Errorf("%s %s is not above the %s every method has; remove the directive", budgetDirective, value, defaultBudget)
	}
	if budget > maxBudget {
		return 0, fmt.Errorf("%s %s is above the %s ceiling", budgetDirective, value, maxBudget)
	}
	return budget, nil
}

// methodAnnotation is what one method's //ao: directives declare.
type methodAnnotation struct {
	scope, route                        string
	family, familyField                 string
	stepUp, remote, callerBound, bridge bool
	budget                              time.Duration
}

// The directive spellings, named once so the parser and every error
// message agree. gofmt strips trailing space, so the step-up line is an
// exact match the way //wails:ignore is.
const (
	scopeDirective  = "//ao:scope"
	routeDirective  = "//ao:route"
	familyDirective = "//ao:family"
	stepUpDirective = "//ao:stepup"
	remoteDirective = "//ao:remote"
	// callerBoundDirective marks a method whose context ends when its
	// caller's connection does (internal/transport/callcontext.go).
	callerBoundDirective = "//ao:callerbound"
	// bridgeDirective marks a method allowed across a peer-outdated wire
	// protocol mismatch so a newer client can update an older computer.
	bridgeDirective = "//ao:bridge"
	// budgetDirective declares a method's server-side run bound.
	budgetDirective = "//ao:budget"
)

// isPointerReceiver returns true when expr is "*<typeName>" — the
// receiver form for production-bound methods. Pointer-only because
// Wails' generator also requires *T receivers.
func isPointerReceiver(expr ast.Expr, typeName string) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	ident, ok := star.X.(*ast.Ident)
	if !ok {
		return false
	}
	return ident.Name == typeName
}

// hasWailsIgnore returns true if any line in the doc comment is
// exactly the directive "//wails:ignore" (gofmt strips trailing space).
// The directive lives WITHIN the doc-comment group on the function so
// it travels with the source on grep / refactor.
func hasWailsIgnore(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		if c.Text == "//wails:ignore" {
			return true
		}
	}
	return false
}

// fnvHash matches Wails' internal/hash.Fnv (FNV-1a 32-bit). Same impl
// as transport.fnvHash; duplicated here so the codegen tool has no
// transitive deps on the package it generates into.
func fnvHash(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// durationLiteral spells d as Go source in its largest whole unit.
func durationLiteral(d time.Duration) string {
	for _, unit := range []struct {
		size time.Duration
		name string
	}{{time.Hour, "time.Hour"}, {time.Minute, "time.Minute"}, {time.Second, "time.Second"}, {time.Millisecond, "time.Millisecond"}} {
		if d%unit.size == 0 {
			return fmt.Sprintf("%d * %s", d/unit.size, unit.name)
		}
	}
	return fmt.Sprintf("%d", d)
}

// renderFile emits the generated Go source.
func renderFile(entries []MethodEntry) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`// Code generated by internal/transport/methodgen. DO NOT EDIT.
//
// Run "go run ./internal/transport/methodgen" to regenerate.
//
// This file lists every exported (App).Method that the runtime
// dispatcher exposes on the WebSocket transport, with the capability
// each one exercises. Methods marked //wails:ignore in the App receiver
// source are intentionally excluded so they remain unreachable from the
// wire — same set the auto-generated TS bindings expose, just enforced
// at runtime.

package transport

import "time"

`)
	fmt.Fprintf(&buf, `// DefaultMethodBudget is how long the server side of a method that declares
// no //ao:budget may run. MethodAnswerMargin is how much longer than its
// method's budget a client waits for the answer (ClientWait).
const (
	DefaultMethodBudget = %s
	MethodAnswerMargin  = %s
)

`, durationLiteral(defaultBudget), durationLiteral(answerMargin))
	buf.WriteString(`// MethodMeta is one row of the classification table: a method's wire
// identity and the capability its source annotation declares.
//
// The ID is Wails' internal/hash.Fnv("main.App.<Name>"), so the
// frontend's $Call.ByID(<num>, ...args) routes correctly. Scope and
// StepUp come from the //ao:scope and //ao:stepup directives on the
// method's doc comment; the generator refuses to emit a table with an
// unannotated method in it, which is what makes every row below a
// decision somebody made (docs/specs/remote-access.md §5).
//
// Route names WHICH attached backend the call belongs to
// (docs/specs/remote-access.md §10). It is inferred from a first
// parameter named threadID or projectID, or typed gitapp.WorkspaceRef,
// and declared with //ao:route otherwise; unrouted fails the run the same way unscoped does. Nothing
// on this side reads it — one connection is one backend — so it travels
// to the client through the generated mirror at
// frontend/src/lib/transport/methodRoutes.ts.
//
// Remote comes from //ao:remote and marks a method that exists only for
// remote access; a build without it refuses the call
// (internal/buildvariant).
//
// CallerBound comes from //ao:callerbound and marks a method whose context
// ends when its caller's connection does. Every other method's context
// ends only at server shutdown (callcontext.go).
//
// Bridge comes from //ao:bridge and marks a method allowed across a
// peer-outdated protocol mismatch so a newer client can drive updates and
// step-up ceremonies on an older computer.
//
// Budget comes from //ao:budget: how long the method's server side may run
// when that is longer than DefaultMethodBudget. Zero means the default;
// read it through MethodBudget.
type MethodMeta struct {
	Name        string
	ID          uint32
	Scope       Scope
	Route       MethodRoute
	StepUp      bool
	Remote      bool
	CallerBound bool
	Bridge      bool
	Budget      time.Duration
}

// GeneratedMethods is the static, sorted-by-name list of every method
// the dispatcher should expose. Use NewMethodAllowList to build a
// dispatcher allow-list from this set; the Scope column is what
// AuthorizeSessionMethod compares a session's grants against.
var GeneratedMethods = []MethodMeta{
`)
	for _, e := range entries {
		fmt.Fprintf(&buf, "\t{Name: %q, ID: %d, Scope: %q, Route: %q", e.Name, e.ID, e.Scope, e.Route)
		if e.StepUp {
			buf.WriteString(", StepUp: true")
		}
		if e.Remote {
			buf.WriteString(", Remote: true")
		}
		if e.CallerBound {
			buf.WriteString(", CallerBound: true")
		}
		if e.Bridge {
			buf.WriteString(", Bridge: true")
		}
		if e.Budget != 0 {
			fmt.Fprintf(&buf, ", Budget: %s", durationLiteral(e.Budget))
		}
		fmt.Fprintf(&buf, "}, // %s\n", e.FQN)
	}
	buf.WriteString(`}

// NewMethodAllowList returns a name set suitable for
// RegisterOptions.AllowList, locking the dispatcher to exactly the
// methods this generated file lists.
func NewMethodAllowList() map[string]bool {
	out := make(map[string]bool, len(GeneratedMethods))
	for _, m := range GeneratedMethods {
		out[m.Name] = true
	}
	return out
}
`)
	return buf.Bytes(), nil
}

// renderTS emits the TypeScript mirror of the Route and Budget columns.
//
// Keyed by method ID rather than by name, because that is what the
// client has when it routes: the generated bindings call $Call.ByID(id,
// ...args) and never mention the method's name. A name-keyed map would
// make every call site do a lookup the wire does not need.
//
// The row comment carries the name anyway, so a diff on this file reads
// as method names rather than as thirty-two-bit integers.
func renderTS(entries []MethodEntry) []byte {
	var buf bytes.Buffer
	buf.WriteString(`// Code generated by internal/transport/methodgen. DO NOT EDIT.
//
// Run "go run ./internal/transport/methodgen" to regenerate.
//
// Which attached backend each bound method's call belongs to
// (docs/specs/remote-access.md §10, "Routing an RPC"), and how long its
// server side may run (docs/architecture/transport.md#method-budgets). The
// Go half is internal/transport/methods_gen.go's Route and Budget columns,
// generated from the same scan in the same run; the thread, project and
// workspace routes are inferred from the method's first parameter, the rest
// are authored //ao:route directives, and budgets are //ao:budget
// directives.

export type MethodRoute = 'thread' | 'project' | 'workspace' | 'home' | 'selected' | 'all';

export const METHOD_ROUTES: Readonly<Record<number, MethodRoute>> = {
`)
	for _, e := range entries {
		fmt.Fprintf(&buf, "\t%d: '%s', // %s\n", e.ID, e.Route, e.Name)
	}
	fmt.Fprintf(&buf, `};

/** How long a method that declares no budget may run on the server. */
export const DEFAULT_METHOD_BUDGET_MS = %d;
/** How much longer than its method's budget a client waits for the answer. */
export const METHOD_ANSWER_MARGIN_MS = %d;

/** The methods whose server side may run longer than the default, by id. */
export const METHOD_BUDGETS_MS: Readonly<Record<number, number>> = {
`, defaultBudget.Milliseconds(), answerMargin.Milliseconds())
	for _, e := range entries {
		if e.Budget != 0 {
			fmt.Fprintf(&buf, "\t%d: %d, // %s\n", e.ID, e.Budget.Milliseconds(), e.Name)
		}
	}
	buf.WriteString("};\n\n")
	buf.WriteString("export type IdFamily =\n")
	for _, family := range idFamilyOrder {
		fmt.Fprintf(&buf, "\t| '%s'\n", family)
	}
	buf.WriteString(";\n\n")
	buf.WriteString("/** Entity-ID family routing for home-parked signatures, by method id. */\n")
	buf.WriteString("export const ROUTE_BY_ID_FAMILY: Readonly<Record<number, IdFamily | { family: IdFamily; field: string }>> = {\n")
	for _, e := range entries {
		if e.Family == "" {
			continue
		}
		if e.FamilyField != "" {
			fmt.Fprintf(&buf, "\t%d: { family: '%s', field: '%s' }, // %s\n", e.ID, e.Family, e.FamilyField, e.Name)
		} else {
			fmt.Fprintf(&buf, "\t%d: '%s', // %s\n", e.ID, e.Family, e.Name)
		}
	}
	buf.WriteString("};\n\n")
	buf.WriteString("/** Methods allowed across a peer-outdated protocol mismatch (//ao:bridge), by id. */\n")
	buf.WriteString("export const BRIDGE_METHOD_IDS: ReadonlySet<number> = new Set([\n")
	for _, e := range entries {
		if e.Bridge {
			fmt.Fprintf(&buf, "\t%d, // %s\n", e.ID, e.Name)
		}
	}
	buf.WriteString("]);\n\n")
	buf.WriteString("/** Methods allowed across a peer-outdated protocol mismatch (//ao:bridge), by name. */\n")
	buf.WriteString("export const BRIDGE_METHOD_NAMES: ReadonlySet<string> = new Set([\n")
	for _, e := range entries {
		if e.Bridge {
			fmt.Fprintf(&buf, "\t'%s',\n", e.Name)
		}
	}
	buf.WriteString("]);\n\n")
	buf.WriteString(`/** Whether an RPC belongs to the //ao:bridge allowlist. */
export function isBridgeMethod(methodId?: number, method?: string): boolean {
	if (typeof methodId === 'number' && methodId !== 0) return BRIDGE_METHOD_IDS.has(methodId);
	if (typeof method === 'string') return BRIDGE_METHOD_NAMES.has(method);
	return false;
}
`)
	return buf.Bytes()
}
