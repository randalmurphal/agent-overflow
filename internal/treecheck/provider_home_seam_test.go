package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	providerPkgPath     = "agent-overflow/internal/provider"
	providerTestPkgPath = "agent-overflow/internal/provider/providertest"
)

// providerHomeSeamScanRoots are the trees whose production files may not
// resolve a home directory for themselves: the places a `~/.claude` or
// `~/.codex` path is built. They are the App layer, the provider packages,
// the shared-config adapters that write into a provider home, the MCP
// service that reads and writes those settings, the prompt override's
// memory directory, and triage, which guards the provider-written files it
// reads.
var providerHomeSeamScanRoots = []string{
	"internal/app/",
	"internal/provider/",
	"internal/claudeconfig/",
	"internal/codexconfig/",
	"internal/agyconfig/",
	"internal/mcpapp/",
	"internal/promptoverride/",
	"internal/triage/",
}

// The kinds of provider-home resolution providerHomeSites counts.
const (
	// homeKindUserHomeDir is a reference to os.UserHomeDir, called or as a
	// value, in a scan root.
	homeKindUserHomeDir = "os.UserHomeDir"
	// homeKindEnvValue is os.Getenv or os.LookupEnv taken as a value in a
	// scan root, where the variable it reads cannot be seen.
	homeKindEnvValue = "os.Getenv value"
	// homeKindCanonicalHome is a reference to App.canonicalHome, the main
	// provider home, in internal/app.
	homeKindCanonicalHome = "App.canonicalHome"
	// homeKindUserHome is a reference to App.userHome, the user's home as
	// the boot spells it, in internal/app.
	homeKindUserHome = "App.userHome"
	// homeKindNewHome is a reference to a constructor of a provider home
	// (providerHomeConstructors) in production code.
	homeKindNewHome = "provider home constructor"
	// homeKindDirLiteral is a string literal naming a provider directory or
	// file (providerDirNames) in a scan root: a path built by hand, which a
	// home's own accessors (provider.Home.ClaudeConfigDir and its siblings)
	// would otherwise derive for its layout.
	homeKindDirLiteral = "provider directory literal"
	// homeKindDedicatedHome is a call of the account manager's resolution
	// of a dedicated account's home (dedicatedHomeMethods) outside the
	// account packages, which own it.
	homeKindDedicatedHome = "dedicated home"
)

// dedicatedHomeMethods are the account manager's methods that resolve the
// home of a dedicated account.
var dedicatedHomeMethods = map[string]bool{"DedicatedHome": true, "UseDedicatedHome": true, "RetainedDedicatedHome": true}

// dedicatedHomeOwners are the packages that own a dedicated account's home.
var dedicatedHomeOwners = []string{"internal/provideraccountapp/", "internal/provideraccounts/"}

// providerHomeConstructors are the functions of internal/provider that build
// a home.
var providerHomeConstructors = map[string]bool{"CanonicalHome": true, "NewUserHome": true, "DedicatedHome": true}

// providerDirNames are the names a provider path is built from beneath a
// home. A dedicated home has no `.claude` or `.codex` beneath it, so a path
// joined from one of these is right for the canonical layout only.
var providerDirNames = map[string]bool{
	".claude": true, ".claude.json": true, ".credentials.json": true, ".codex": true, ".gemini": true,
}

// homeEnvKinds maps each environment variable that names a home to the
// kind a read of it counts as, in a scan root. A read names the variable by
// a string literal or by its provider.ReservedEnv's Name().
//
// HomeIsNotReadFromTheEnvironment (raw_file_writes_test.go) owns a read of
// HOME by its literal name, everywhere; this check owns HOME read through
// provider.HomeEnv and the other variables below, in the scan roots, so the
// two never count one read twice.
var homeEnvKinds = map[string]string{
	"USERPROFILE":       "env USERPROFILE",
	"CLAUDE_CONFIG_DIR": "env CLAUDE_CONFIG_DIR",
	"CODEX_HOME":        "env CODEX_HOME",
	// The literal HOME is HomeIsNotReadFromTheEnvironment's.
	"HOME by reserved name": "env HOME",
}

// homeReservedEnvs maps each provider.ReservedEnv that names a home to its
// variable.
var homeReservedEnvs = map[string]string{
	"HomeEnv":            "HOME by reserved name",
	"ClaudeConfigDirEnv": "CLAUDE_CONFIG_DIR",
	"CodexHomeEnv":       "CODEX_HOME",
}

// providerHomeSite is one function that resolves a home: the file, the
// function ("<package>" for a package-level declaration), and the kind.
type providerHomeSite struct{ file, function, kind string }

// providerHomeSites are the production references that resolve a home for
// themselves, each with its count and the reason that home is the one
// meant. The list only shrinks: a site that goes lowers or removes its
// entry, and a new one fails until it takes the operation's home instead.
//
// A thread's work takes its home once, where the operation is admitted,
// through App.threadHome, and a package under internal/ takes the home it
// is handed. The main home (App.canonicalHome) is for state that is not a
// thread's: global provider settings, the import scan, and the account
// manager.
var providerHomeSites = map[providerHomeSite]struct {
	count  int
	reason string
}{
	{"internal/app/app_provider_home.go", "App.userHome", homeKindUserHomeDir}:   {1, "the seam: the user's home is the OS home unless the boot pins one"},
	{"internal/app/app_provider_home.go", "App.canonicalHome", homeKindUserHome}: {1, "the seam: the main home is the user's home, made absolute"},
	{"internal/app/app_provider_home.go", "App.canonicalHome", homeKindNewHome}:  {1, "the seam: the one place a production provider home is built"},
	{"internal/provider/home.go", "CanonicalHome", homeKindNewHome}:              {1, "the canonical home of a user's home directory"},
	{"internal/provider/home.go", "UserHome.DedicatedHomeOf", homeKindNewHome}:   {1, "a dedicated account's home inside its provider's main home"},
	{"internal/provideraccounts/dedicated.go", "Credentials.dedicatedUserHome", homeKindNewHome}: {1, "the one place a dedicated account's home is resolved, " +
		"under the user's home the account credentials run against"},
	{"internal/provider/claude/login.go", "StartLogin", homeKindNewHome}: {1, "a sign-in runs in the temporary home its caller made for it, " +
		"never a thread's"},
	{"internal/provideraccountapp/accounts.go", "Manager.probeProviderAccountAtHome", homeKindNewHome}: {1, "the probe of a sign-in's temporary home, " +
		"never a thread's"},

	{"internal/provider/home.go", "UserHome.Home", homeKindDirLiteral}:                              {3, "the canonical layout: every provider's main home under the user's home"},
	{"internal/provider/home.go", "DedicatedHome", homeKindDirLiteral}:                              {1, "Claude's .claude.json inside a dedicated configuration directory"},
	{"internal/provider/home.go", "Home.CredentialFile", homeKindDirLiteral}:                        {1, "Claude's credential file inside the home's configuration directory"},
	{"internal/app/app_provider_home.go", "agyAppDataDirIn", homeKindDirLiteral}:                    {1, "Antigravity is single-account and has only the canonical location under the user's home"},
	{"internal/agyconfig/store.go", "PathForHome", homeKindDirLiteral}:                              {1, "Antigravity's MCP config under the user's home; Antigravity has no other home"},
	{"internal/provider/agy/usage.go", "stagePrintHome", homeKindDirLiteral}:                        {1, "the Antigravity usage probe's temporary home"},
	{"internal/provider/claude/ratelimits_probe.go", "CredentialPathIn", homeKindDirLiteral}:        {1, "the credential file inside the configuration directory it is handed"},
	{"internal/provider/claude/retention.go", "ReadCleanupPeriod", homeKindDirLiteral}:              {2, "the workspace's project settings, not a provider home"},
	{"internal/claudeconfig/mcpjson.go", "Store.disabledMcpjsonServers", homeKindDirLiteral}:        {2, "the workspace's project settings, not a provider home"},
	{"internal/claudeconfig/plugins.go", "Store.enabledPlugins", homeKindDirLiteral}:                {2, "the workspace's project settings, not a provider home"},
	{"internal/claudeconfig/skills.go", "Store.ListSkills", homeKindDirLiteral}:                     {1, "the workspace's project skills, not a provider home"},
	{"internal/provider/codex/rollout/import_ledger.go", "externalImportAgent", homeKindDirLiteral}: {1, "a path segment comparison, not a path built"},
	{"internal/app/app_provider_home.go", "App.threadHomeFor", homeKindCanonicalHome}:               {1, "the seam: a thread's home is the main home unless it is bound to a dedicated account"},
	{"internal/app/app_dedicated_accounts.go", "App.dedicatedThreadHome", homeKindDedicatedHome}:    {1, "the seam: a bound thread's home for work that runs no provider on its login"},
	{"internal/app/app_dedicated_accounts.go", "App.useThreadAccount", homeKindDedicatedHome}:       {1, "the seam: a bound thread's home with its account held, for a session start"},
	{"internal/app/app_dedicated_accounts.go", "App.transferHistoryHome", homeKindDedicatedHome}:    {1, "the seam: a removed account's retained home, for a transfer's history only"},

	{"internal/app/app_startup.go", "App.initStores", homeKindUserHomeDir}: {1, "the data root's fallback when os.UserConfigDir fails, not a provider home"},
	{"internal/app/app_downloads.go", "App.downloadsDir", homeKindUserHomeDir}: {1, "the Downloads folder a saved file lands in, not a provider home; " +
		"an isolated boot never reads it"},
	{"internal/app/app_provider_update.go", "App.providerUpdateService", homeKindUserHomeDir}: {1, "the working directory a provider CLI update runs in, " +
		"not a provider home"},

	{"internal/app/app_startup.go", "App.initStores", homeKindCanonicalHome}:                    {1, "the account manager's credential store belongs to the main home"},
	{"internal/app/app_startup.go", "App.reconcileProviderHome", homeKindCanonicalHome}:         {1, "the boot sweep of the account manager's ephemeral homes in the main home"},
	{"internal/app/app_session_import.go", "App.sessionImportDeps", homeKindCanonicalHome}:      {1, "the external session import scan lists the main home's transcripts"},
	{"internal/app/app_mcp_bindings.go", "App.mcpDeps", homeKindCanonicalHome}:                  {1, "MCP servers are global provider settings, read and written in the main home"},
	{"internal/app/app_memory_settings.go", "App.GetNativeMemoryStatus", homeKindCanonicalHome}: {1, "native memory status reads the global provider settings files"},
	{"internal/app/app_provider_account_adapters.go", "newProviderAccountManager", homeKindCanonicalHome}: {1, "the account manager's probes " +
		"keep their Claude transcripts under the main home"},
	{"internal/app/app_provider_update.go", "App.providerUpdateService", homeKindCanonicalHome}: {1, "a provider CLI update keeps its Claude transcripts " +
		"under the main home"},
	{"internal/app/app_text_generation.go", "App.resolveTextGenerationConfig", homeKindCanonicalHome}: {1, "a text generation run is not a thread's " +
		"session and keeps its Claude transcripts under the main home"},
	{"internal/app/app_text_generation.go", "App.resolveTextGenerationConfigFor", homeKindCanonicalHome}: {1, "a text generation run is not a thread's " +
		"session and keeps its Claude transcripts under the main home"},
	{"internal/app/app_claude_retention.go", "App.GetClaudeTranscriptRetention", homeKindCanonicalHome}: {1, "the storage settings page reports the main home's settings file"},
	{"internal/app/app_provider_services.go", "App.providerLifecycleService", homeKindCanonicalHome}:    {1, "the Claude rate-limit probe reads the account pool's credential in the main home"},
	{"internal/app/app_agy_pool.go", "App.agyAppDataDir", homeKindCanonicalHome}:                        {1, "Antigravity is single-account and keeps its data in the main home"},
	{"internal/app/app_memory.go", "App.projectMemoryDir", homeKindUserHome}: {1, "Agent Overflow's own memory keys a project by its path from the user's home " +
		"as the boot spells it, not a provider path"},
	{"internal/app/app_thread_transfer_install.go", "App.transferInstallRoots", homeKindCanonicalHome}: {1, "the roots of the providers other than the thread's fence the " +
		"main home's data directories"},
}

// providerHomeSeamCheck holds provider-home resolution to its seam:
//
//   - in production code, each reference in providerHomeSites is counted
//     by file, enclosing function and kind, and held to its entry;
//   - no production file imports a package of providerHomeTestSupport:
//     providertest.Home is the home tests hand to provider launches, and
//     the other test-support packages may wrap it;
//   - no production file dot-imports internal/provider or providertest,
//     and none in a scan root dot-imports os, which would hide a
//     reference from the count.
//
// An isolated boot with AO_HARNESS_KEEP_HOME keeps the real HOME for
// provider child processes while the backend resolves its provider homes
// under the data root. A site that read HOME for itself would put the MCP
// config writer, a session-fork writer or an authenticated probe on the
// real provider home.
func providerHomeSeamCheck() goFileCheck {
	seam := newProviderHomeSeam()
	return goFileCheck{
		name:  "AppLayerResolvesProviderHomesThroughOneSeam",
		visit: seam.visit,
		report: func(t *testing.T) {
			for _, problem := range seam.problems() {
				t.Error(problem)
			}
		},
	}
}

// providerHomeSeam is what providerHomeSeamCheck has seen of the tree.
type providerHomeSeam struct {
	found      map[providerHomeSite][]int
	sources    map[string]int
	offenders  []string
	dotImports []string
}

func newProviderHomeSeam() *providerHomeSeam {
	return &providerHomeSeam{found: map[providerHomeSite][]int{}, sources: map[string]int{}}
}

func (s *providerHomeSeam) visit(fset *token.FileSet, rel string, file *ast.File) {
	if !isProductionGoFile(rel) {
		return
	}
	for _, root := range providerHomeSeamScanRoots {
		if strings.HasPrefix(rel, root) {
			s.sources[root]++
		}
	}
	for _, use := range testSupportImports(fset, file) {
		s.offenders = append(s.offenders, rel+": "+use)
	}
	inScanRoot := slices.ContainsFunc(providerHomeSeamScanRoots, func(root string) bool { return strings.HasPrefix(rel, root) })
	for _, use := range restrictedDotImports(fset, file, inScanRoot) {
		s.dotImports = append(s.dotImports, rel+": "+use)
	}
	for key, sites := range providerHomeRefs(rel, file) {
		key.file = rel
		for _, site := range sites {
			s.found[key] = append(s.found[key], fset.Position(site).Line)
		}
	}
}

// problems describes every way the tree breaks the seam.
func (s *providerHomeSeam) problems() []string {
	var out []string
	for _, root := range providerHomeSeamScanRoots {
		if s.sources[root] == 0 {
			out = append(out, "no Go sources under "+root)
		}
	}
	if len(s.offenders) > 0 {
		out = append(out, "production files import a test-support package:\n  "+
			strings.Join(s.offenders, "\n  ")+"\n"+
			"providertest.Home is the home tests hand to provider launches, and the test-support packages "+
			"may wrap it; production code takes the operation's home (App.threadHome) or the home its "+
			"caller hands it")
	}
	if len(s.dotImports) > 0 {
		out = append(out, "production files dot-import a package whose home resolution this check "+
			"counts:\n  "+strings.Join(s.dotImports, "\n  ")+"\n"+
			"import os and internal/provider by name, so each reference is seen")
	}
	for site, lines := range s.found {
		allowed, ok := providerHomeSites[site]
		switch {
		case !ok && site.kind == homeKindDirLiteral:
			out = append(out, fmt.Sprintf("%s: %s builds a provider path by hand (lines %v). Take it from the "+
				"operation's provider.Home (ClaudeConfigDir, ClaudeConfigJSON, ClaudeProjectsDir, CodexDir), "+
				"which derives it for the home's layout; a dedicated home has no .claude or .codex beneath it. "+
				"If the path is not under a provider home, add the site to providerHomeSites with the reason",
				site.file, site.function, lines))
		case !ok:
			out = append(out, fmt.Sprintf("%s: %s resolves a home through %s (lines %v). A thread's work "+
				"takes its home from App.threadHome where the operation is admitted, and a package under "+
				"internal/ takes the home it is handed. If this is not a thread's work, add the site to "+
				"providerHomeSites with the reason that home is the one meant",
				site.file, site.function, site.kind, lines))
		case len(lines) > allowed.count:
			out = append(out, fmt.Sprintf("%s: %s has %d %s references (lines %v), more than its %d",
				site.file, site.function, len(lines), site.kind, lines, allowed.count))
		case len(lines) < allowed.count:
			out = append(out, fmt.Sprintf("%s: %s has %d %s references, fewer than its %d; lower the entry",
				site.file, site.function, len(lines), site.kind, allowed.count))
		}
	}
	for site := range providerHomeSites {
		if _, ok := s.found[site]; !ok {
			out = append(out, fmt.Sprintf("%s: %s no longer references %s; remove its entry",
				site.file, site.function, site.kind))
		}
	}
	slices.Sort(out)
	return out
}

// providerHomeTestSupport are the test-support packages that may use the
// provider test helper and build a provider.Home of their own, and that no
// production file imports: the helper itself, the session-capable fixtures,
// the shared test utilities, and the store's test clones.
var providerHomeTestSupport = []string{
	"internal/provider/providertest/",
	"internal/kerneltest/",
	"internal/testutil/",
	"internal/store/storetest/",
}

// isProductionGoFile reports whether rel is compiled into a production
// binary's packages: not a test file, not test data, and not in a package
// of providerHomeTestSupport.
func isProductionGoFile(rel string) bool {
	if strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "/testdata/") {
		return false
	}
	return !slices.ContainsFunc(providerHomeTestSupport, func(owner string) bool { return strings.HasPrefix(rel, owner) })
}

// restrictedDotImports describes each dot import of a package whose
// references providerHomeRefs counts, which would hide them: the provider
// packages anywhere, and os in a scan root, where its references count.
func restrictedDotImports(fset *token.FileSet, file *ast.File, inScanRoot bool) []string {
	var found []string
	for _, spec := range file.Imports {
		p, local := importName(spec)
		if local == "." && (p == providerPkgPath || p == providerTestPkgPath || (inScanRoot && p == "os")) {
			found = append(found, "dot-imports "+p+" at line "+strconv.Itoa(fset.Position(spec.Pos()).Line))
		}
	}
	return found
}

// testSupportImports describes each import of a package of
// providerHomeTestSupport.
func testSupportImports(fset *token.FileSet, file *ast.File) []string {
	var found []string
	for _, spec := range file.Imports {
		p, _ := importName(spec)
		rel, ok := strings.CutPrefix(p, "agent-overflow/")
		if ok && slices.ContainsFunc(providerHomeTestSupport, func(owner string) bool {
			return rel+"/" == owner || strings.HasPrefix(rel, owner)
		}) {
			found = append(found, "imports "+p+" at line "+strconv.Itoa(fset.Position(spec.Pos()).Line))
		}
	}
	return found
}

// providerHomeRefs maps each function of the production file rel, with its
// kind, to the position of each provider-home resolution it holds. Package
// references go through the names the file imports them by.
func providerHomeRefs(rel string, file *ast.File) map[providerHomeSite][]token.Pos {
	osName := importAlias(file, "os")
	providerName := importAlias(file, providerPkgPath)
	inProvider := path.Dir(rel) == "internal/provider"
	inApp := path.Dir(rel) == "internal/app"
	ownsDedicatedHomes := slices.ContainsFunc(dedicatedHomeOwners, func(owner string) bool { return strings.HasPrefix(rel, owner) })
	inScanRoot := slices.ContainsFunc(providerHomeSeamScanRoots, func(root string) bool {
		return strings.HasPrefix(rel, root)
	})
	usable := func(name string) bool { return name != "" && name != "_" && name != "." }
	// isPkgSel reports whether x.sel is a reference to a function of the
	// package the file imports as pkg.
	isPkgSel := func(n ast.Node, pkg, sel string) bool {
		s, ok := n.(*ast.SelectorExpr)
		if !ok || !usable(pkg) || s.Sel.Name != sel {
			return false
		}
		x, ok := s.X.(*ast.Ident)
		return ok && x.Name == pkg
	}
	// envVar is the variable an os.Getenv or os.LookupEnv argument names,
	// when it is a string literal or a provider.ReservedEnv's Name().
	envVar := func(arg ast.Expr) string {
		if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			v, _ := strconv.Unquote(lit.Value)
			return v
		}
		call, ok := arg.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return ""
		}
		name, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || name.Sel.Name != "Name" {
			return ""
		}
		switch env := name.X.(type) {
		case *ast.SelectorExpr:
			if x, ok := env.X.(*ast.Ident); ok && usable(providerName) && x.Name == providerName {
				return homeReservedEnvs[env.Sel.Name]
			}
		case *ast.Ident:
			if inProvider {
				return homeReservedEnvs[env.Name]
			}
		}
		return ""
	}

	sites := map[providerHomeSite][]token.Pos{}
	collect := func(function string, node ast.Node) {
		add := func(kind string, pos token.Pos) {
			key := providerHomeSite{function: function, kind: kind}
			sites[key] = append(sites[key], pos)
		}
		// Selectors already counted as the function of an env read.
		envCalls := map[ast.Node]bool{}
		ast.Inspect(node, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if inScanRoot && len(n.Args) == 1 &&
					(isPkgSel(n.Fun, osName, "Getenv") || isPkgSel(n.Fun, osName, "LookupEnv")) {
					envCalls[n.Fun] = true
					if kind, ok := homeEnvKinds[envVar(n.Args[0])]; ok {
						add(kind, n.Pos())
					}
				}
			case *ast.SelectorExpr:
				switch {
				case inScanRoot && isPkgSel(n, osName, "UserHomeDir"):
					add(homeKindUserHomeDir, n.Pos())
				case inScanRoot && !envCalls[n] &&
					(isPkgSel(n, osName, "Getenv") || isPkgSel(n, osName, "LookupEnv")):
					add(homeKindEnvValue, n.Pos())
				case usable(providerName) && providerHomeConstructors[n.Sel.Name] && isPkgSel(n, providerName, n.Sel.Name):
					add(homeKindNewHome, n.Pos())
				case inApp && n.Sel.Name == "canonicalHome":
					add(homeKindCanonicalHome, n.Pos())
				case inApp && n.Sel.Name == "userHome":
					add(homeKindUserHome, n.Pos())
				case !ownsDedicatedHomes && dedicatedHomeMethods[n.Sel.Name] && !isPkgSel(n, providerName, n.Sel.Name):
					add(homeKindDedicatedHome, n.Pos())
				}
			case *ast.Ident:
				if inProvider && providerHomeConstructors[n.Name] {
					add(homeKindNewHome, n.Pos())
				}
			case *ast.BasicLit:
				if v, err := strconv.Unquote(n.Value); inScanRoot && n.Kind == token.STRING && err == nil && providerDirNames[v] {
					add(homeKindDirLiteral, n.Pos())
				}
			}
			return true
		})
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			collect("<package>", decl)
			continue
		}
		name := funcDeclName(fn)
		if inProvider && fn.Recv == nil && providerHomeConstructors[fn.Name.Name] {
			// The constructor's declaration names itself; only its body is
			// searched.
			if fn.Body != nil {
				collect(name, fn.Body)
			}
			continue
		}
		collect(name, fn)
	}
	return sites
}

// TestProviderHomeRefs pins what the seam check counts and what it does
// not, on source it parses.
func TestProviderHomeRefs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, rel, src string
		want           []string // "function|kind" per reference
	}{
		{"home dir call", "internal/app/a.go",
			`package app; import "os"; func f() { _, _ = os.UserHomeDir() }`,
			[]string{"f|os.UserHomeDir"}},
		{"home dir through an alias", "internal/app/a.go",
			`package app; import goos "os"; func f() { _, _ = goos.UserHomeDir() }`,
			[]string{"f|os.UserHomeDir"}},
		{"home dir as a value", "internal/mcpapp/a.go",
			`package mcpapp; import "os"; var homeDir = os.UserHomeDir`,
			[]string{"<package>|os.UserHomeDir"}},
		{"another package's UserHomeDir", "internal/app/a.go",
			`package app; import "agent-overflow/internal/x/os"; func f() { _, _ = os.UserHomeDir() }`,
			nil},
		{"home dir outside the scan roots", "internal/textgen/a.go",
			`package textgen; import "os"; func f() { _, _ = os.UserHomeDir() }`,
			nil},
		{"codex home by literal", "internal/provider/codex/a.go",
			`package codex; import "os"; func f() string { return os.Getenv("CODEX_HOME") }`,
			[]string{"f|env CODEX_HOME"}},
		{"claude config dir by lookup", "internal/claudeconfig/a.go",
			`package claudeconfig; import "os"; func f() bool { _, ok := os.LookupEnv("CLAUDE_CONFIG_DIR"); return ok }`,
			[]string{"f|env CLAUDE_CONFIG_DIR"}},
		{"codex home by reserved name", "internal/app/a.go",
			`package app; import ("os"; p "agent-overflow/internal/provider"); func f() string { return os.Getenv(p.CodexHomeEnv.Name()) }`,
			[]string{"f|env CODEX_HOME"}},
		{"home by reserved name inside the provider package", "internal/provider/a.go",
			`package provider; import "os"; func f() string { return os.Getenv(HomeEnv.Name()) }`,
			[]string{"f|env HOME"}},
		{"user profile", "internal/app/a.go",
			`package app; import "os"; func f() string { return os.Getenv("USERPROFILE") }`,
			[]string{"f|env USERPROFILE"}},
		{"HOME by its literal name, which the environment check owns", "internal/app/a.go",
			`package app; import "os"; func f() string { return os.Getenv("HOME") }`,
			nil},
		{"user home spelling", "internal/app/a.go",
			`package app; type App struct{}; func (a *App) userHome() {}; func (a *App) f() { a.userHome() }`,
			[]string{"App.f|App.userHome"}},
		{"another variable", "internal/app/a.go",
			`package app; import "os"; func f() string { return os.Getenv("PATH") }`,
			nil},
		{"env read as a value", "internal/app/a.go",
			`package app; import "os"; var lookup = os.LookupEnv`,
			[]string{"<package>|os.Getenv value"}},
		{"main home in a method", "internal/app/a.go",
			`package app; type App struct{}; func (a *App) canonicalHome() {}; func (a *App) f() { a.canonicalHome() }`,
			[]string{"App.f|App.canonicalHome"}},
		{"main home as a method value", "internal/app/a.go",
			`package app; type App struct{}; func (a *App) canonicalHome() {}; func (a *App) f() { g := a.canonicalHome; g() }`,
			[]string{"App.f|App.canonicalHome"}},
		{"main home as a method expression", "internal/app/a.go",
			`package app; type App struct{}; func (a *App) canonicalHome() {}; var g = (*App).canonicalHome`,
			[]string{"<package>|App.canonicalHome"}},
		{"home constructor through an alias", "internal/mcpapp/a.go",
			`package mcpapp; import ph "agent-overflow/internal/provider"; func f() { _, _ = ph.CanonicalHome("/x") }`,
			[]string{"f|provider home constructor"}},
		{"home constructor outside the scan roots", "internal/textgen/a.go",
			`package textgen; import "agent-overflow/internal/provider"; var f = provider.CanonicalHome`,
			[]string{"<package>|provider home constructor"}},
		{"home constructor's own declaration", "internal/provider/home.go",
			`package provider; type Home struct{}; func CanonicalHome(dir string) (Home, error) { return Home{}, nil }`,
			nil},
		{"the other home constructors", "internal/app/a.go",
			`package app; import "agent-overflow/internal/provider"; func f() { provider.NewUserHome("/x"); provider.DedicatedHome(provider.Claude, "/x") }`,
			[]string{"f|provider home constructor", "f|provider home constructor"}},
		{"a provider path joined by hand", "internal/app/a.go",
			`package app; import "path/filepath"; func f(h string) { _ = filepath.Join(h, ".claude", "projects"); _ = filepath.Join(h, ".codex") }`,
			[]string{"f|provider directory literal", "f|provider directory literal"}},
		{"a provider file named by hand", "internal/mcpapp/a.go",
			`package mcpapp; const configName = ".claude.json"`,
			[]string{"<package>|provider directory literal"}},
		{"a provider directory outside the scan roots", "internal/textgen/a.go",
			`package textgen; const dir = ".codex"`,
			nil},
		{"a name that only starts like one", "internal/app/a.go",
			`package app; const dir = ".claude-plugin"`,
			nil},
		{"the account manager's dedicated homes", "internal/app/a.go",
			`package app; type App struct{ m M }; func (a *App) f() { a.m.DedicatedHome("codex", "x"); a.m.UseDedicatedHome("codex", "x"); g := a.m.RetainedDedicatedHome; _ = g }`,
			[]string{"App.f|dedicated home", "App.f|dedicated home", "App.f|dedicated home"}},
		{"a dedicated home inside the account packages", "internal/provideraccountapp/a.go",
			`package provideraccountapp; func (m *Manager) f() { m.credentials.DedicatedHome("codex", "x") }`,
			nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "a.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for site, refs := range providerHomeRefs(tc.rel, file) {
				for range refs {
					got = append(got, site.function+"|"+site.kind)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("providerHomeRefs = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestProviderHomeSeamCheckFailsOnGrowth runs the whole check over
// fixtures: a new reference in a function that already holds an allowed
// one, a production file that uses the provider test helper, and the tests
// and test-support packages that may.
func TestProviderHomeSeamCheckFailsOnGrowth(t *testing.T) {
	t.Parallel()
	var allowed providerHomeSite
	for site, entry := range providerHomeSites {
		if site.kind == homeKindCanonicalHome && entry.count == 1 && site.function != "<package>" {
			allowed = site
			break
		}
	}
	if allowed == (providerHomeSite{}) {
		t.Fatal("no providerHomeSites entry of one App.canonicalHome reference to grow")
	}
	fixture := func(fn, body string) string {
		recv := ""
		if dot := strings.Index(fn, "."); dot >= 0 {
			recv, fn = "(a *"+fn[:dot]+") ", fn[dot+1:]
		}
		return "package app\nfunc " + recv + fn + "() {\n" + body + "\n}\n"
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"an insertion into an allowed function",
			map[string]string{allowed.file: fixture(allowed.function, "a.canonicalHome()\na.canonicalHome()")},
			"more than its 1"},
		{"the provider test helper in production",
			map[string]string{"internal/app/b.go": "package app\nimport \"agent-overflow/internal/provider/providertest\"\nvar h = providertest.Home()\n"},
			"production files import a test-support package"},
		{"a test-support package that may wrap the helper, in production",
			map[string]string{"internal/textgen/b.go": "package textgen\nimport \"agent-overflow/internal/kerneltest\"\nvar h = kerneltest.Home()\n"},
			"internal/textgen/b.go: imports agent-overflow/internal/kerneltest"},
		{"a dot import of the provider package outside the scan roots",
			map[string]string{"internal/textgen/b.go": "package textgen\nimport . \"agent-overflow/internal/provider\"\nvar h, _ = CanonicalHome(\"/x\")\n"},
			"internal/textgen/b.go: dot-imports agent-overflow/internal/provider"},
		{"the provider test helper in a package named for tests but not listed",
			map[string]string{"internal/sometest/b.go": "package sometest\nimport \"agent-overflow/internal/provider/providertest\"\nvar h = providertest.Home()\n"},
			"internal/sometest/b.go: imports"},
		{"a dot import of os where provider paths are built",
			map[string]string{"internal/mcpapp/b.go": "package mcpapp\nimport . \"os\"\nvar h, _ = UserHomeDir()\n"},
			"internal/mcpapp/b.go: dot-imports os"},
		{"a dot import of the provider package where provider paths are built",
			map[string]string{"internal/app/b.go": "package app\nimport . \"agent-overflow/internal/provider\"\nvar h, _ = CanonicalHome(\"/x\")\n"},
			"internal/app/b.go: dot-imports agent-overflow/internal/provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := runSeamCheck(t, tc.files)
			if !strings.Contains(out, tc.want) {
				t.Fatalf("check output does not report %q:\n%s", tc.want, out)
			}
		})
	}
	t.Run("the provider test helper in tests and test-support packages", func(t *testing.T) {
		t.Parallel()
		use := "import \"agent-overflow/internal/provider/providertest\"\nvar h = providertest.Home()\n"
		out := runSeamCheck(t, map[string]string{
			"internal/app/b_test.go":            "package app\n" + use,
			"internal/kerneltest/b.go":          "package kerneltest\n" + use,
			"internal/testutil/fixture/b.go":    "package fixture\n" + use,
			"internal/provider/codex/b_test.go": "package codex\n" + use,
		})
		if strings.Contains(out, "test-support package") {
			t.Fatalf("check reports a test's use of the provider test helper:\n%s", out)
		}
	})
}

// runSeamCheck runs the seam check over the fixture files plus one file
// under each scan root, and returns what it reports.
func runSeamCheck(t *testing.T, files map[string]string) string {
	t.Helper()
	seam := newProviderHomeSeam()
	fset := token.NewFileSet()
	all := map[string]string{}
	for _, root := range providerHomeSeamScanRoots {
		all[root+"z.go"] = "package " + path.Base(strings.TrimSuffix(root, "/")) + "\n"
	}
	for rel, src := range files {
		all[rel] = src
	}
	for rel, src := range all {
		file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		seam.visit(fset, rel, file)
	}
	return strings.Join(seam.problems(), "\n")
}
