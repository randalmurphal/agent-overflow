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
// resolve a provider home for themselves. They are the three places a
// `~/.claude` or `~/.codex` path is actually built: the App layer, the
// provider packages, and the two shared-config adapters that WRITE into a
// provider home.
var providerHomeSeamScanRoots = []string{
	"internal/app",
	"internal/provider",
	"internal/claudeconfig",
	"internal/codexconfig",
	"internal/agyconfig",
}

// providerHomeSeamAllowlist names the files whose os.UserHomeDir() call was
// individually verified NOT to be a provider-home resolution. Each entry
// carries the reason, because an unexplained entry is how an allowlist stops
// being a review.
//
// Adding a file here is a claim that the call resolves something else
// entirely. If it resolves `<home>/.claude` or `<home>/.codex`, it belongs on
// App.providerHome() instead (internal/app/app_provider_home.go).
var providerHomeSeamAllowlist = map[string]string{
	"app_startup.go": "the config-dir fallback (~/ as the data root when os.UserConfigDir fails), " +
		"not a provider home — the provider credential home two blocks below it goes through providerHome()",
	"app_threads.go": "the cwd a terminal thread opens in when it has no project, " +
		"a working directory rather than a provider path",
	"app_provider_account_env.go": "providerProbeWorkDir: the project-free cwd every account probe is " +
		"pinned to. A cwd, not a provider home — the probe's own home comes from its ProbeConfig",
	"app_provider_home.go": "the seam itself",
	"app_downloads.go": "downloadsDir: the user's Downloads folder a saved file lands in, not a provider home; " +
		"an isolated boot (downloadsIsolated) never reads it",
}

// providerHomeSeamCheck fails on a bare os.UserHomeDir() (or
// os.Getenv("HOME") / os.Getenv("USERPROFILE")) in the code that builds
// provider paths.
//
// The rule exists because AO_HARNESS_KEEP_HOME is documented as READ-ONLY
// WIDENING: an isolated boot keeps the real `$HOME` so provider CHILD
// processes see it, while the backend's own resolution stays pinned under
// `<dataRoot>/home`. A call site that read `$HOME` instead would put the
// MCP config writer, the Claude memory-directory mkdir, the session-fork
// writer or an authenticated rate-limit probe on the developer's real
// provider home.
//
// A found call is not automatically a bug; it is automatically a REVIEW. Move
// it onto App.providerHome() (or inject the home, for a package under
// internal/), or add the file to providerHomeSeamAllowlist with the reason.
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
						"provider-home seam (App.providerHome / an injected home parameter):\n  %s\n\n"+
						"AO_HARNESS_KEEP_HOME leaves the real $HOME in place for provider CHILD processes; the "+
						"backend's own `~/.claude` / `~/.codex` resolution must stay pinned under the isolated "+
						"data root, or an isolated boot writes into the developer's real provider state. "+
						"Route it through App.providerHome(), inject the home (internal/AGENTS.md: \"Provider "+
						"homes are injected, never resolved here\"), or add the file to "+
						"providerHomeSeamAllowlist with the reason it is not a provider path.",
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
