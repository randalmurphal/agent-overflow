package transport

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/testutil/reporoot"
)

// The correspondence gate between the two halves of one table: the
// SPELLING (internal/eventchan's constants, which every emit site is
// typed against) and the POLICY (channelPolicies here, which decides
// audience + retention). Either half missing its counterpart is the
// failure this file exists to catch:
//
//   - a constant with no row emits onto the fail-closed loopback-only
//     default, so a remote client silently stops receiving it, and
//     nobody decided that;
//   - a row with no constant is a policy for a channel no emit site can
//     name, which means either a deleted channel or a typo one side of.
//
// The constants are enumerated by parsing the eventchan package's source
// rather than from a hand-maintained All() slice, so there is no third
// list to forget. The technique mirrors
// internal/store/migrate_freeze_test.go.

// eventChannelConstants parses internal/eventchan and returns every
// Channel-typed constant as name → value. Failing the test on a parse
// error is deliberate: silently returning nothing would make both
// directions pass vacuously.
func eventChannelConstants(t *testing.T) map[string]eventchan.Channel {
	t.Helper()

	// The package's own sources: eventchan has no build-constrained files,
	// and its tests declare no channels.
	fset := token.NewFileSet()
	var files []*ast.File
	for _, rel := range reporoot.Files(t, "internal/eventchan", "*.go") {
		if strings.HasSuffix(rel, "_test.go") {
			continue
		}
		file, err := reporoot.ParseGoFile(t, fset, rel, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		if file.Name.Name != "eventchan" {
			t.Fatalf("%s declares package %s, want eventchan", rel, file.Name.Name)
		}
		files = append(files, file)
	}

	constants := make(map[string]eventchan.Channel)
	byValue := make(map[eventchan.Channel]string)
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			// A grouped const carries its type forward when a spec omits
			// it, so track the last one seen rather than reading each spec
			// in isolation.
			var groupType string
			for _, spec := range gen.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if ident, ok := value.Type.(*ast.Ident); ok {
					groupType = ident.Name
				}
				if groupType != "Channel" {
					continue
				}
				for i, name := range value.Names {
					if i >= len(value.Values) {
						continue
					}
					lit, ok := value.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Errorf("eventchan.%s is not a plain string literal; the registry cross-check cannot read it", name.Name)
						continue
					}
					unquoted, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Errorf("eventchan.%s has an unquotable value %s", name.Name, lit.Value)
						continue
					}
					channel := eventchan.Channel(unquoted)
					if first, dup := byValue[channel]; dup {
						t.Errorf("eventchan.%s and eventchan.%s are both %q — one channel, one constant", first, name.Name, unquoted)
					}
					byValue[channel] = name.Name
					constants[name.Name] = channel
				}
			}
		}
	}
	if len(constants) == 0 {
		t.Fatal("parsed no Channel constants out of internal/eventchan; the cross-check would pass vacuously")
	}
	return constants
}

// TestEventChannelPolicyCorrespondence verifies the 1-to-1 bijection between
// internal/eventchan constants and channelPolicies in a single AST parse:
//   - every constant must have a ChannelPolicy row (no accidental fallback to
//     unregisteredChannelPolicy);
//   - every ChannelPolicy row must name a declared constant (no stale rows);
//   - counts must match as an arithmetic backstop.
func TestEventChannelPolicyCorrespondence(t *testing.T) {
	constants := eventChannelConstants(t)

	known := make(map[eventchan.Channel]string, len(constants))
	for _, name := range slices.Sorted(maps.Keys(constants)) {
		channel := constants[name]
		known[channel] = name
		if _, registered := policyForChannel(string(channel)); !registered {
			t.Errorf("eventchan.%s (%q) has no ChannelPolicy row: add one in event_channels.go deciding its Audience and Retention", name, channel)
		}
	}
	for _, policy := range channelPolicies {
		if _, ok := known[policy.Channel]; !ok {
			t.Errorf("channelPolicies row %q has no internal/eventchan constant: add one, or delete the row if the channel is gone", policy.Channel)
		}
	}
	if got, want := len(constants), len(channelPolicies); got != want {
		t.Errorf("internal/eventchan declares %d channels, channelPolicies holds %d rows", got, want)
	}
}
