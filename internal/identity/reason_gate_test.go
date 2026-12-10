package identity

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestReasonSetIsClosed reads reason.go itself rather than the compiled
// values, because the property under test is about the SOURCE: a constant
// added to the block without a code, or a code added without a constant,
// both compile. The first produces an empty wire spelling that reads as
// "admitted"; the second is an entry nothing can ever emit, which the
// frontend would carry forever without showing it.
func TestReasonSetIsClosed(t *testing.T) {
	constants := reasonConstantsInOrder(t)
	if len(constants) != len(reasonCodes) {
		t.Fatalf("reason.go declares %d constants but %d codes: %v",
			len(constants), len(reasonCodes), constants)
	}
	for ordinal, name := range constants {
		code := reasonCodes[ordinal]
		if name == "ReasonNone" {
			if code != "" {
				t.Fatalf("ReasonNone carries the code %q; the admitted case has no code", code)
			}
			continue
		}
		if code == "" {
			t.Fatalf("%s (ordinal %d) has no wire code, so a refusal would read as admitted",
				name, ordinal)
		}
		if Reason(ordinal).Code() != code {
			t.Fatalf("%s resolves to %q but the table holds %q",
				name, Reason(ordinal).Code(), code)
		}
	}
}

// TestReasonCodesAreUniqueAndWireShaped — two constants sharing a code
// would make the code ambiguous, and a code with prose or capitals in
// it would not survive being a stable token in a log, an audit row, and a
// client bundle at once. An empty code, which is what a gap in the
// ordinal-indexed reasonCodes would be, fails the shape and would
// otherwise make Code() report a real refusal as admitted.
func TestReasonCodesAreUniqueAndWireShaped(t *testing.T) {
	shape := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	seen := map[string]Reason{}
	for ordinal, code := range reasonCodes {
		reason := Reason(ordinal)
		if reason == ReasonNone {
			continue
		}
		if !shape.MatchString(code) {
			t.Fatalf("%s has the code %q, which is not a lower_snake token", reason, code)
		}
		if prior, ok := seen[code]; ok {
			t.Fatalf("%s and %s share the code %q", prior, reason, code)
		}
		seen[code] = reason
	}
}

// TestOutOfRangeReasonNeverReadsAsAdmitted covers the value nobody writes
// on purpose: a Reason built from an integer, or one that outlived a
// truncated table.
func TestOutOfRangeReasonNeverReadsAsAdmitted(t *testing.T) {
	beyond := Reason(len(reasonCodes) + 7)
	if beyond.Code() == "" {
		t.Fatal("an out-of-range Reason produced an empty code")
	}
	if !beyond.Refused() {
		t.Fatal("an out-of-range Reason reported itself as admitted")
	}
}

// reasonConstantsInOrder parses reason.go and returns the Reason
// constants in declaration order, which is their ordinal order because
// the block is an iota run.
func reasonConstantsInOrder(t *testing.T) []string {
	t.Helper()
	source, err := os.ReadFile("reason.go")
	if err != nil {
		t.Fatalf("read reason.go: %v", err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "reason.go", source, 0)
	if err != nil {
		t.Fatalf("parse reason.go: %v", err)
	}
	var names []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range value.Names {
				if strings.HasPrefix(name.Name, "Reason") {
					names = append(names, name.Name)
				}
			}
		}
	}
	if len(names) == 0 {
		t.Fatal("reason.go declares no Reason constants; the gate is reading the wrong file")
	}
	return names
}
