package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// racePrimitivePackages are the concurrency primitives whose tests are the
// proof of their synchronization, so `make test-race` must run them.
var racePrimitivePackages = []string{
	"internal/boundedcache",
	"internal/coalescer",
	"internal/serialqueue",
	"internal/workgroup",
}

const workgroupImport = "agent-overflow/internal/workgroup"

// racePkgsCoverageCheck keeps the Makefile's RACE_PKGS over the concurrency
// primitives and over every package whose production code imports
// internal/workgroup, so a package that joins goroutines through it, such as
// a service moved out of internal/app, keeps its -race run.
func racePkgsCoverageCheck() goFileCheck {
	importers := map[string]bool{}
	return goFileCheck{
		name: "RacePkgsCoverConcurrencyPackages",
		visit: func(_ *token.FileSet, rel string, file *ast.File) {
			if !strings.HasPrefix(rel, "internal/") || strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "/testdata/") {
				return
			}
			for _, spec := range file.Imports {
				if importPath, _ := strconv.Unquote(spec.Path.Value); importPath == workgroupImport {
					importers[path.Dir(rel)] = true
				}
			}
		},
		report: func(t *testing.T) {
			makefile, err := os.ReadFile(reporoot.Path(t, "Makefile"))
			if err != nil {
				t.Fatalf("read Makefile: %v", err)
			}
			patterns, err := racePkgPatterns(string(makefile))
			if err != nil {
				t.Fatal(err)
			}
			required := slices.Clone(racePrimitivePackages)
			for dir := range importers {
				required = append(required, dir)
			}
			slices.Sort(required)
			for _, dir := range slices.Compact(required) {
				if !racePkgsCover(patterns, dir) {
					t.Errorf("RACE_PKGS in the Makefile does not cover ./%s, a concurrency primitive or an importer of %s; add it", dir, workgroupImport)
				}
			}
		},
	}
}

// racePkgPatterns reads the package patterns of the `RACE_PKGS ?= ...` line.
// Make ends the value at a `#` comment.
func racePkgPatterns(makefile string) ([]string, error) {
	for line := range strings.Lines(makefile) {
		if value, ok := strings.CutPrefix(line, "RACE_PKGS ?= "); ok {
			value, _, _ = strings.Cut(value, "#")
			return strings.Fields(value), nil
		}
	}
	return nil, fmt.Errorf("the Makefile has no \"RACE_PKGS ?=\" line")
}

// racePkgsCover reports whether a pattern names the package in dir: "./dir"
// itself, or "./root/..." for dir at or under root.
func racePkgsCover(patterns []string, dir string) bool {
	for _, pattern := range patterns {
		pattern = strings.TrimPrefix(pattern, "./")
		if root, tree := strings.CutSuffix(pattern, "/..."); tree {
			if dir == root || strings.HasPrefix(dir, root+"/") {
				return true
			}
		} else if pattern == dir {
			return true
		}
	}
	return false
}

func TestRacePkgsCover(t *testing.T) {
	t.Parallel()
	patterns, err := racePkgPatterns("X ?= y\nRACE_PKGS ?= ./internal/provider/... ./internal/workgroup . # ./internal/app\n")
	if err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{
		"internal/provider":          true,
		"internal/provider/codex":    true,
		"internal/workgroup":         true,
		"internal/workgroup/sub":     false,
		"internal/providerlifecycle": false,
		"internal/serialqueue":       false,
		"internal/app":               false,
	} {
		if got := racePkgsCover(patterns, dir); got != want {
			t.Errorf("racePkgsCover(%s) = %v, want %v", dir, got, want)
		}
	}
	if _, err := racePkgPatterns("TEST_PKGS ?= ./x\n"); err == nil {
		t.Error("a Makefile without RACE_PKGS was accepted")
	}
}
