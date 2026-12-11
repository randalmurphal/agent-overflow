package treecheck

import (
	"go/ast"
	"go/token"
	"path"
	"strconv"
	"strings"
	"testing"
)

// providerHomeSeamScanRoots are the trees whose non-test Go files may not
// resolve a provider home for themselves. They are the places a `~/.claude`
// or `~/.codex` path is actually built: the App layer, the provider
// packages, the shared-config adapters that WRITE into a provider home, and
// the MCP service that reads and writes those settings.
var providerHomeSeamScanRoots = []string{
	"internal/app",
	"internal/provider",
	"internal/claudeconfig",
	"internal/codexconfig",
	"internal/agyconfig",
	"internal/mcpapp",
}

// providerHomeSeamAllowlist names the files whose os.UserHomeDir() call was
// individually verified NOT to be a provider-home resolution. Each entry
// carries the reason, because an unexplained entry is how an allowlist stops
// being a review.
//
// Adding a file here is a claim that the call resolves something else
// entirely. If it resolves `<home>/.claude` or `<home>/.codex`, it belongs on
// the seam instead (internal/app/app_provider_home.go).
var providerHomeSeamAllowlist = map[string]string{
	"app_startup.go": "the config-dir fallback (~/ as the data root when os.UserConfigDir fails), " +
		"not a provider home — the provider credential home two blocks below it goes through canonicalHome()",
	"app_threads.go": "the cwd a terminal thread opens in when it has no project, " +
		"a working directory rather than a provider path",
	"app_provider_account_env.go": "providerProbeWorkDir: the project-free cwd every account probe is " +
		"pinned to. A cwd, not a provider home — the probe's own home comes from its ProbeConfig",
	"app_provider_home.go": "the seam itself",
	"app_downloads.go": "downloadsDir: the user's Downloads folder a saved file lands in, not a provider home; " +
		"an isolated boot (downloadsIsolated) never reads it",
}

// canonicalHomeCallers names the internal/app files that may take the main
// provider home (App.canonicalHome) rather than a thread's home
// (App.threadAccount), each with the reason the main home is the one meant.
// Work on a thread resolves its home once, where the operation is admitted,
// through threadAccount; a file that takes canonicalHome for it would run
// that thread in the main home after its thread is given another one.
var canonicalHomeCallers = map[string]string{
	"app_provider_home.go": "the seam itself: threadAccount resolves every thread to the main home",
	"app_startup.go": "the account manager's credential store and the boot sweep of its ephemeral homes " +
		"belong to the main home",
	"app_session_import.go":  "the external session import scan lists the main home's transcripts",
	"app_mcp_bindings.go":    "MCP servers are global provider settings, read and written in the main home",
	"app_memory_settings.go": "native memory status reads the global provider settings files",
	"app_claude_retention.go": "launches that are not a thread's session (probes, updates, text generation, " +
		"MCP sign-in) run in the main home, and the storage settings page reports its settings file",
	"app_provider_services.go": "the Claude rate-limit probe reads the account pool's credential in the main home",
	"app_agy_pool.go":          "Antigravity is single-account and keeps its data in the main home",
	"app_memory.go": "Agent Overflow's own memory keys a project by its path from the user's home, " +
		"not a provider path",
}

// providerHomeConstructors names the non-test files that may build a
// provider.Home (provider.CanonicalHome), with the reason.
var providerHomeConstructors = map[string]string{
	"internal/app/app_provider_home.go": "the seam: canonicalHome builds the main home",
	"internal/provider/providertest/home.go": "the home tests hand to provider launches; " +
		"production code must not import the package",
}

// providerHomeSeamCheck fails on a bare os.UserHomeDir() (or
// os.Getenv("HOME") / os.Getenv("USERPROFILE")) in the code that builds
// provider paths, on a use of App.canonicalHome from an internal/app file not
// in canonicalHomeCallers, and on a provider.CanonicalHome call from a file
// not in providerHomeConstructors.
//
// The rule exists because AO_HARNESS_KEEP_HOME is documented as READ-ONLY
// WIDENING: an isolated boot keeps the real `$HOME` so provider CHILD
// processes see it, while the backend's own resolution stays pinned under
// `<dataRoot>/home`. A call site that read `$HOME` instead would put the
// MCP config writer, the Claude memory-directory mkdir, the session-fork
// writer or an authenticated rate-limit probe on the developer's real
// provider home.
//
// A found call is not automatically a bug; it is automatically a REVIEW. Take
// the home from the operation's App.threadAccount (or inject the home, for a
// package under internal/), or add the file to the matching list with the
// reason.
//
// The sibling enforcement is TestMockedBootModesShareOneIsolationHelper
// (main_soak_test.go), which pins the isolation itself; this one pins who is
// allowed to look past it.
func providerHomeSeamCheck() goFileCheck {
	sources := map[string]int{}
	var offenders []string
	return goFileCheck{
		name: "AppLayerResolvesProviderHomesThroughOneSeam",
		visit: func(fset *token.FileSet, rel string, file *ast.File) {
			if strings.HasSuffix(rel, "_test.go") {
				return
			}
			if _, ok := providerHomeConstructors[rel]; !ok {
				for _, use := range selectorUses(fset, file, "provider", "CanonicalHome") {
					offenders = append(offenders, rel+": provider.CanonicalHome "+use+
						" (not in providerHomeConstructors)")
				}
			}
			if path.Dir(rel) == "internal/app" {
				if _, ok := canonicalHomeCallers[path.Base(rel)]; !ok {
					for _, use := range selectorUses(fset, file, "", "canonicalHome") {
						offenders = append(offenders, rel+": canonicalHome "+use+
							" (not in canonicalHomeCallers; a thread's work takes App.threadAccount)")
					}
				}
			}
			for _, root := range providerHomeSeamScanRoots {
				if !strings.HasPrefix(rel, root+"/") {
					continue
				}
				sources[root]++
				if _, ok := providerHomeSeamAllowlist[path.Base(rel)]; ok {
					continue
				}
				for _, call := range homeResolvingCalls(fset, file) {
					offenders = append(offenders, rel+": "+call)
				}
			}
		},
		report: func(t *testing.T) {
			for _, root := range providerHomeSeamScanRoots {
				if sources[root] == 0 {
					t.Fatalf("no Go sources under %s", root)
				}
			}
			if len(offenders) > 0 {
				t.Errorf(
					"these files resolve a home directory for themselves instead of going through the one "+
						"provider-home seam (App.threadAccount, App.canonicalHome, or an injected home "+
						"parameter):\n  %s\n\n"+
						"AO_HARNESS_KEEP_HOME leaves the real $HOME in place for provider CHILD processes; the "+
						"backend's own `~/.claude` / `~/.codex` resolution must stay pinned under the isolated "+
						"data root, or an isolated boot writes into the developer's real provider state. "+
						"Take the home from the operation's App.threadAccount, inject the home (internal/AGENTS.md: "+
						"\"Provider homes are injected, never resolved here\"), or add the file to "+
						"providerHomeSeamAllowlist, canonicalHomeCallers or providerHomeConstructors with the reason.",
					strings.Join(offenders, "\n  "),
				)
			}
		},
	}
}

// homeResolvingCalls returns a description of every home-resolving call in
// one file. Comments are deliberately NOT scanned: several of these files
// explain the seam in prose and must be able to name the function.
func homeResolvingCalls(fset *token.FileSet, file *ast.File) []string {
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "os" {
			return true
		}
		line := strconv.Itoa(fset.Position(call.Pos()).Line)
		switch sel.Sel.Name {
		case "UserHomeDir":
			found = append(found, "os.UserHomeDir() at line "+line)
		case "Getenv":
			if len(call.Args) != 1 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			switch lit.Value {
			case `"HOME"`, `"USERPROFILE"`:
				found = append(found, "os.Getenv("+lit.Value+") at line "+line)
			}
		}
		return true
	})
	return found
}

// selectorUses returns the position of every `<x>.<name>` selector in one
// file, called or not, where x is the identifier pkg, or any expression when
// pkg is empty.
func selectorUses(fset *token.FileSet, file *ast.File, pkg, name string) []string {
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return true
		}
		if pkg != "" {
			if x, ok := sel.X.(*ast.Ident); !ok || x.Name != pkg {
				return true
			}
		}
		found = append(found, "at line "+strconv.Itoa(fset.Position(sel.Pos()).Line))
		return true
	})
	return found
}
