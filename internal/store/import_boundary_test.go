package store

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The store imports neither settings nor buildvariant: buildvariant's files
// differ under -tags noremote, so either import would put this package and
// every package that links it in `make go-test-noremote`, whose
// GO_NOREMOTE_SAME guard checks the transitive graph. Shared setting bounds
// live in leaf packages such as internal/runwindow.
func TestStoreDoesNotImportSettings(t *testing.T) {
	t.Parallel()
	forbidden := map[string]bool{
		"agent-overflow/internal/settings":     true,
		"agent-overflow/internal/buildvariant": true,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no Go files in the package directory")
	}
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, spec := range parsed.Imports {
			if path, err := strconv.Unquote(spec.Path.Value); err == nil && forbidden[path] {
				t.Errorf("%s imports %s", file, path)
			}
		}
	}
}
