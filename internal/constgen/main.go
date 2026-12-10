// constgen writes the TypeScript modules under frontend/src/lib/generated/
// that restate Go constants and literal tables the frontend must agree with:
// wire vocabularies, limits, bridge names, error codes and fold tables.
//
// It type-checks the packages that declare them and reads each value from
// the declaration itself: a constant by go/types' exact value, a package
// variable by evaluating its composite literal, whose leaves must be
// constants. specs.go lists every export and the Go declaration it comes
// from. A table that is computed at run time, or a leaf that is not a
// constant, is a generation error, never a guess.
//
// Usage:
//
//	go run ./internal/constgen
//	go run ./internal/constgen -root . -out /tmp/generated
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

// generatedDir is where every module is written, relative to the root.
const generatedDir = "frontend/src/lib/generated"

func main() {
	rootFlag := flag.String("root", ".", "repository root directory")
	outFlag := flag.String("out", generatedDir, "output directory for the generated modules")
	flag.Parse()

	root, err := filepath.Abs(*rootFlag)
	if err != nil {
		fatalf("resolve root: %v", err)
	}
	out := *outFlag
	if !filepath.IsAbs(out) {
		out = filepath.Join(root, out)
	}
	files, err := generate(root)
	if err != nil {
		fatalf("%v", err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		fatalf("create %s: %v", out, err)
	}
	for _, file := range files {
		path := filepath.Join(out, file.Name)
		if err := os.WriteFile(path, file.Source, 0o644); err != nil {
			fatalf("write %s: %v", path, err)
		}
	}
	fmt.Printf("constgen: wrote %d modules to %s\n", len(files), out)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "constgen: "+format+"\n", args...)
	os.Exit(1)
}

// generatedFile is one module: its name inside generatedDir and its text.
type generatedFile struct {
	Name   string
	Source []byte
}

// generate loads the declaring packages under root and renders every module.
func generate(root string) ([]generatedFile, error) {
	prog, err := loadProgram(root, specPackages())
	if err != nil {
		return nil, err
	}
	return renderModules(prog, modules)
}
