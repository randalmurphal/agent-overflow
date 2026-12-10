package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// rawEnvReadExempt are the packages that read the process environment by
// design: the process root's boot modes, the login-shell environment, and
// diagenv, through which every diagnostic switch is read.
var rawEnvReadExempt = []string{
	"internal/boot/",
	"internal/diagenv/",
	"internal/shellenv/",
}

// rawEnvReadBudgets is how many os.Getenv and os.LookupEnv references each
// production file under internal/ may hold (rawEnvReadsCheck): the reads of
// OS, platform and provider variables that remain. Lower an entry when a
// read moves behind diagenv.Value or an injected lookup; never raise one.
var rawEnvReadBudgets = map[string]int{
	"internal/aocli/run.go":                          1,
	"internal/app/app_codex_binary.go":               2,
	"internal/app/app_memory_settings.go":            1,
	"internal/app/app_remote_environment.go":         1,
	"internal/appupdate/wsl.go":                      1,
	"internal/browser/user_downloads.go":             1,
	"internal/editor/detect.go":                      1,
	"internal/forgeapi/source.go":                    2,
	"internal/git/forge_hosts.go":                    1,
	"internal/git/github.go":                         2,
	"internal/git/status_tracked_context.go":         1,
	"internal/git/watch_roots.go":                    1,
	"internal/goenvfile/goenvfile.go":                2,
	"internal/harness/control/client.go":             2,
	"internal/kerneltest/isolate.go":                 3,
	"internal/netisolate/gowork_linux.go":            1,
	"internal/netisolate/netisolate_linux.go":        1,
	"internal/orphanreaper/client.go":                1,
	"internal/provider/claudetui/hookcmd.go":         2,
	"internal/provideraccounts/claude_keychain.go":   1,
	"internal/testutil/providerpath/providerpath.go": 1,
	"internal/testutil/testparallel/testparallel.go": 1,
	"internal/webview2host/envscrub.go":              1,
	"internal/workflow/profile/secrets.go":           1,
	"internal/wsldistro/path.go":                     1,
	"internal/wsldistro/path_windows.go":             1,
}

// rawEnvReadsCheck freezes the raw environment reads in production code
// under internal/. A diagnostic or harness switch is named in diagenv and
// read through diagenv.Value; any other variable a package needs is read
// by its caller and passed in, or through an injected lookup a test can
// replace without setting the process environment. Each file may hold at
// most its budget, and a file below its budget must lower it.
func rawEnvReadsCheck() goFileCheck {
	counts := map[string][]int{} // path -> line of each read
	return goFileCheck{
		name: "RawEnvReadsDoNotGrow",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if !strings.HasPrefix(path, "internal/") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/testdata/") {
				return
			}
			if slices.ContainsFunc(rawEnvReadExempt, func(prefix string) bool { return strings.HasPrefix(path, prefix) }) {
				return
			}
			for _, site := range rawEnvReads(file) {
				counts[path] = append(counts[path], fset.Position(site).Line)
			}
		},
		report: func(t *testing.T) {
			for path, lines := range counts {
				budget := rawEnvReadBudgets[path]
				if len(lines) > budget {
					sites := make([]string, len(lines))
					for i, line := range lines {
						sites[i] = fmt.Sprintf("%s:%d", path, line)
					}
					t.Errorf("%s: %d os.Getenv or os.LookupEnv references exceed budget %d (%s). Name a diagnostic "+
						"or harness switch in internal/diagenv and read it through diagenv.Value; take any other "+
						"variable from the caller or an injected lookup", path, len(lines), budget, strings.Join(sites, ", "))
				}
				if len(lines) < budget {
					t.Errorf("%s: %d os.Getenv or os.LookupEnv references below budget %d; lower or remove the entry",
						path, len(lines), budget)
				}
			}
			for path, budget := range rawEnvReadBudgets {
				if _, ok := counts[path]; !ok {
					t.Errorf("%s: no os.Getenv or os.LookupEnv reference left (budget %d); remove the entry", path, budget)
				}
			}
		},
	}
}

// rawEnvReads returns the position of every reference to os.Getenv or
// os.LookupEnv in file, called or passed as a value, through the name file
// imports package os by.
func rawEnvReads(file *ast.File) []token.Pos {
	name := importAlias(file, "os")
	if name == "" || name == "_" || name == "." {
		return nil
	}
	var sites []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == name {
			sites = append(sites, sel.Pos())
		}
		return true
	})
	return sites
}

func TestRawEnvReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"getenv", `package p; import "os"; func f() string { return os.Getenv("X") }`, 1},
		{"lookupenv", `package p; import "os"; func f() bool { _, ok := os.LookupEnv("X"); return ok }`, 1},
		{"function value", `package p; import "os"; var lookup = os.LookupEnv`, 1},
		{"passed as argument", `package p; import "os"; func g(func(string) (string, bool)) {}; func f() { g(os.LookupEnv) }`, 1},
		{"aliased os", `package p; import goos "os"; func f() string { return goos.Getenv("X") }`, 1},
		{"other os function", `package p; import "os"; func f() []string { return os.Environ() }`, 0},
		{"another package's Getenv", `package p; import "agent-overflow/internal/x/os"; func f() string { return os.Getenv("X") }`, 0},
		{"no os import", `package p; type T struct{}; func (T) Getenv(string) string { return "" }; var os T; func f() string { return os.Getenv("X") }`, 0},
		{"both", `package p; import "os"; func f() { _ = os.Getenv("A"); _, _ = os.LookupEnv("B") }`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(rawEnvReads(file)); got != tc.want {
				t.Fatalf("rawEnvReads = %d, want %d", got, tc.want)
			}
		})
	}
}
