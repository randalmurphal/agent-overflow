package treecheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// goFileCheck is a check over every Go file the build compiles. visit sees
// each file once, as reporoot.GoFiles lists them, with the file set its
// positions are in; report runs once every file has been seen.
type goFileCheck struct {
	name   string
	visit  func(fset *token.FileSet, path string, file *ast.File)
	report func(t *testing.T)
}

// TestEveryGoFile lists and parses the Go tree once and hands each file to
// every check, which reports as a subtest of its own. A check that reads
// the whole tree joins this list rather than walking it again.
func TestEveryGoFile(t *testing.T) {
	t.Parallel()
	checks := []goFileCheck{
		testSleepBudgetCheck(),
		providerQueueCheck(),
		wirePayloadCheck(),
		emitSiteCheck(),
		rawEventEmissionCheck(),
		windowBoundaryCheck(),
		jiraDevDataCheck(),
		libraryExitCheck(),
		containerListCheck(),
		boundedCacheBudgetCheck(),
		sharedStringHelpersCheck(),
		databaseSQLBoundaryCheck(),
		sortedKeysCheck(),
		localWaitForCheck(),
		noDiscardedJSONOrSensitiveChmodCheck(),
		rawFileWritesCheck(),
		homeFromEnvironmentCheck(),
		surfacesGateCheck(),
		keychainSeamCheck(),
		claudeConfigDirCheck(),
		gitSpawnCheck(),
		forksTripwireCheck(reporoot.Dir(t)),
		providerHomeSeamCheck(),
		threadOriginCheck(),
		sessionEndLinksCheck(),
		pageCookieOriginCheck(),
		cookieNamedByHandCheck(),
		trackerStringTagCheck(),
		wholeTreeReadersCheck(),
		frontendSourceReadsCheck(),
		rawGoroutineBudgetCheck(),
		contextBackgroundBudgetCheck(),
		racePkgsCoverageCheck(),
		providerKindComparisonCheck(),
		packageHookVarsCheck(),
		rawEnvReadsCheck(),
		compatExpireCheck(appVersion(t)),
		retiredCompatCheck(),
		wireCapabilityFlagsCheck(),
	}
	fset := token.NewFileSet()
	for _, path := range reporoot.GoFiles(t) {
		file, err := reporoot.ParseGoFile(t, fset, path, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, check := range checks {
			check.visit(fset, path, file)
		}
	}
	for _, check := range checks {
		t.Run(check.name, check.report)
	}
}

func sortedKeysCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "SortedKeys",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if !strings.HasPrefix(path, "internal/") && !strings.HasPrefix(path, "cmd/") {
				return
			}
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "sortedKeys" {
					offenders = append(offenders, fmt.Sprintf("%s:%d", path, fset.Position(fn.Pos()).Line))
				}
			}
		},
		report: func(t *testing.T) {
			if len(offenders) != 0 {
				t.Fatalf("use stdlib slices.Sorted(maps.Keys(m)) instead of a local sortedKeys helper:\n  %s", strings.Join(offenders, "\n  "))
			}
		},
	}
}

// sharedStringHelpersCheck keeps production copies of shared helpers out of
// the tree: the stringsx string helpers and the appdirs private-path helpers.
func sharedStringHelpersCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "SharedStringHelpers",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "internal/stringsx/") {
				return
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				switch fn.Name.Name {
				case "firstNonEmpty", "firstNonEmptyTrimmed", "firstNonBlank", "shellQuote", "ensurePrivateDir", "chmodSensitiveFile":
					pos := fset.Position(fn.Pos())
					offenders = append(offenders, fmt.Sprintf("%s:%d: %s", path, pos.Line, fn.Name.Name))
				}
			}
		},
		report: func(t *testing.T) {
			if len(offenders) != 0 {
				t.Fatalf("use internal/stringsx.FirstNonEmpty / FirstNonEmptyTrimmed / FirstNonBlank / ShellQuote and internal/appdirs.EnsurePrivateDir / ChmodSensitiveFile instead of local helpers:\n  %s", strings.Join(offenders, "\n  "))
			}
		},
	}
}
