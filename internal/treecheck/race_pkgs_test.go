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

// racePkgPatterns reads the package patterns of the `RACE_PKGS ?= ...`
// definition. As make does, it joins lines that end in a backslash into one
// logical line and ends the value at a `#` comment.
func racePkgPatterns(makefile string) ([]string, error) {
	var value strings.Builder
	found := false
	for line := range strings.Lines(makefile) {
		line = strings.TrimRight(line, "\r\n")
		if !found {
			rest, ok := strings.CutPrefix(line, "RACE_PKGS ?=")
			if !ok {
				continue
			}
			found, line = true, rest
		}
		body, continued := strings.CutSuffix(line, "\\")
		value.WriteString(body)
		value.WriteByte(' ')
		if !continued {
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("the Makefile has no \"RACE_PKGS ?=\" line")
	}
	patterns, _, _ := strings.Cut(value.String(), "#")
	return strings.Fields(patterns), nil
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

func TestRacePkgPatternsJoinsContinuationLines(t *testing.T) {
	t.Parallel()
	makefile := "X ?= y\n" +
		"RACE_PKGS ?= \\\n" +
		"\t. \\\r\n" +
		"\t./internal/provider/... \\\n" +
		"\t./internal/workgroup # ./internal/app \\\n" +
		"\t./internal/coalescer\n" +
		"RACE_EXCLUDE ?= ./internal/serialqueue\n"
	patterns, err := racePkgPatterns(makefile)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".", "./internal/provider/...", "./internal/workgroup"}
	if !slices.Equal(patterns, want) {
		t.Fatalf("racePkgPatterns = %q, want %q", patterns, want)
	}
	// A package missing from the continued definition, one inside its
	// trailing comment and one on the next variable are not covered.
	for _, dir := range []string{"internal/boundedcache", "internal/app", "internal/coalescer", "internal/serialqueue"} {
		if racePkgsCover(patterns, dir) {
			t.Errorf("racePkgsCover(%s) = true, want false", dir)
		}
	}
}
