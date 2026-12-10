package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
)

// Every phase-channel event carries the engine's own event time, so a consumer
// patching a live view never has to stamp its own clock. The stamp is the
// emitter's, not the caller's, which is what makes "one emit site forgot it"
// unreachable — the assertions below cover the phase half and the unit half of
// the same channel.

func requireStampedPhaseEvents(t *testing.T, events []PhaseEvent, want int) {
	t.Helper()
	if len(events) != want {
		t.Fatalf("phase events = %d, want %d: %+v", len(events), want, events)
	}
	previous := int64(0)
	for _, event := range events {
		if event.OccurredAt <= previous {
			t.Fatalf("phase event %+v occurredAt = %d, want strictly after %d", event, event.OccurredAt, previous)
		}
		previous = event.OccurredAt
	}
}

func TestPhaseEventsCarryTheEngineEventTime(t *testing.T) {
	workflow := def.Workflow{ID: "stamped", Phases: []def.Phase{
		agentPhase("work", nil, []def.Route{{To: "wrap"}}),
		agentPhase("wrap", nil, []def.Route{{To: "done"}}),
	}}
	h := newHarness(t, Config{}, map[string]def.Workflow{"stamped": workflow}, []string{"project"}, nil)
	item := testItem("stamped-run", "project", "stamped", 0)
	if err := h.engine.StartItem(item); err != nil {
		t.Fatal(err)
	}
	h.runner.complete(t, item.ID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	h.runner.complete(t, item.ID, Outcome{Kind: OutcomeDone, Envelope: doneEnvelope(true)})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item.ID, StateDone, "")

	// running(work), completed(work), running(wrap), completed(wrap).
	requireStampedPhaseEvents(t, h.emitter.phaseEvents(item.ID), 4)
}

func TestUnitPhaseEventsCarryTheEngineEventTime(t *testing.T) {
	h := newHarness(t, Config{}, map[string]def.Workflow{"fan": fanOutWorkflow("fan", 1)}, []string{"project"}, nil)
	item := testItem("fan-run", "project", "fan", 0)
	if err := h.engine.StartItem(item); err != nil {
		t.Fatal(err)
	}
	h.runner.completeRun(t, unitKey(item.ID, "work", 1, "work-unit-0"), Outcome{
		Kind: OutcomeDone, Envelope: doneEnvelope(true),
	})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	h.runner.completeRun(t, unitKey(item.ID, "work", 1, "work-join"), Outcome{
		Kind: OutcomeDone, Envelope: doneEnvelope(true),
	})
	if err := h.engine.Sync(); err != nil {
		t.Fatal(err)
	}
	requireItemState(t, h.store, item.ID, StateDone, "")

	events := h.emitter.phaseEvents(item.ID)
	units := make([]PhaseEvent, 0, len(events))
	for _, event := range events {
		if event.UnitID != "" {
			units = append(units, event)
		}
	}
	if len(units) == 0 {
		t.Fatalf("no unit events on the phase channel: %+v", events)
	}
	requireStampedPhaseEvents(t, events, len(events))
	requireStampedPhaseEvents(t, units, len(units))
}

// TestPhaseStateEventsHaveOneConstructionPath is the structural half of the
// stamp invariant. The two tests above prove the events this engine emits today
// carry a time; this one proves a NEW emit site cannot skip the path that
// guarantees it — the failure mode the whole design is arranged against, and
// the one no behavioral test can see, because a second emitter's events are
// simply not in the stream the assertions above read.
//
// It parses this package's own sources rather than grepping so a channel name
// inside a comment or a test fixture cannot fail it, in the style of the
// frontend's architecture.test.ts.
//
// The walk is over the whole FILE, not over function bodies: a package-level
// `const phaseStateChannel = eventchan.WorkflowPhaseState` plus
// `emitter.Emit(phaseStateChannel, …)` is a second construction path that no
// body-scoped scan can see, and it is the exact shape a future refactor
// reaches for. So EVERY occurrence of the channel counts — const, var,
// composite literal, the `eventchan` constant, or a string fragment
// concatenated into its wire name — and the only occurrence this package
// tolerates is the one inside `emitPhaseState`.
//
// Naming the channel through internal/eventchan does NOT retire this test.
// The constant is the spelling every emit site in the repo shares; what this
// package must not grow is a SECOND place that hands it to the emitter, which
// is exactly what a shared local alias would be.
func TestPhaseStateEventsHaveOneConstructionPath(t *testing.T) {
	// The unit half of the channel rides the same emitter, so there is one
	// channel to police rather than two. A future unit-only channel joins this
	// list and gets the same treatment.
	for _, channel := range []eventchan.Channel{eventchan.WorkflowPhaseState} {
		requireSingleChannelSite(t, channel, "WorkflowPhaseState", "phaseStateChannel", "emitPhaseState")
	}
}

// requireSingleChannelSite fails unless the channel's eventchan constant is
// bound once at package level in event_channels.go (as the unexported typed
// channel token) and that token is used solely inside the named emitter
// function, with no bare string literal spelling of the channel anywhere else.
func requireSingleChannelSite(t *testing.T, channel eventchan.Channel, constant, tokenName, emitter string) {
	t.Helper()
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("list engine package files: %v", err)
	}
	channelDeclSites := map[string][]string{}
	tokenUseSites := map[string][]string{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse engine package: %v", err)
		}
		for _, hit := range channelSites(file, channel, constant) {
			owner := enclosingFunc(file, hit)
			channelDeclSites[owner] = append(channelDeclSites[owner], fset.Position(hit).String())
		}
		for _, hit := range tokenSites(file, tokenName) {
			owner := enclosingFunc(file, hit)
			tokenUseSites[owner] = append(tokenUseSites[owner], fset.Position(hit).String())
		}
	}
	if len(channelDeclSites) != 1 || len(channelDeclSites["(package level)"]) != 1 {
		t.Fatalf(
			"%q occurs in %v, want exactly one package-level declaration (%s)",
			channel, channelDeclSites, tokenName,
		)
	}
	if len(tokenUseSites) != 1 || len(tokenUseSites[emitter]) != 1 {
		t.Fatalf(
			"%s is referenced in %v, want %s alone — route the new site through it so its OccurredAt cannot be forgotten",
			tokenName, tokenUseSites, emitter,
		)
	}
}

// tokenSites reports every reference to the unexported typed channel identifier
// outside its own const declaration ValueSpec.
func tokenSites(file *ast.File, tokenName string) []token.Pos {
	var hits []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		if spec, ok := node.(*ast.ValueSpec); ok {
			for _, name := range spec.Names {
				if name.Name == tokenName {
					// Walk Values (in case something references it) without counting the declared name.
					for _, val := range spec.Values {
						ast.Inspect(val, func(n ast.Node) bool {
							if id, ok := n.(*ast.Ident); ok && id.Name == tokenName {
								hits = append(hits, id.Pos())
							}
							return true
						})
					}
					return false
				}
			}
		}
		if id, ok := node.(*ast.Ident); ok && id.Name == tokenName {
			hits = append(hits, id.Pos())
		}
		return true
	})
	return hits
}

// channelSites reports every position in one file where the channel is named:
// the `eventchan.<constant>` selector, or its wire string written whole or
// assembled from constant fragments.
func channelSites(file *ast.File, channel eventchan.Channel, constant string) []token.Pos {
	var hits []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.SelectorExpr:
			// `eventchan.WorkflowPhaseState`. Matched on the package
			// identifier so a same-named field on some other type does not
			// trip it.
			pkg, ok := typed.X.(*ast.Ident)
			if ok && pkg.Name == "eventchan" && typed.Sel.Name == constant {
				hits = append(hits, typed.Pos())
				return false
			}
		case *ast.BinaryExpr:
			// `"workflow:" + "phase-state"` is the same channel, spelled to slip
			// past an equality check. Folded here, and its operands are not
			// descended into afterwards.
			if folded, ok := foldStringConcat(typed); ok {
				if folded == channel.String() {
					hits = append(hits, typed.Pos())
				}
				return false
			}
		case *ast.BasicLit:
			if typed.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(typed.Value); err == nil && value == channel.String() {
				hits = append(hits, typed.Pos())
			}
		}
		return true
	})
	return hits
}

// foldStringConcat evaluates a `+` tree of string literals, reporting false for
// anything that is not one (a variable operand, arithmetic, a call).
func foldStringConcat(expr ast.Expr) (string, bool) {
	switch typed := expr.(type) {
	case *ast.BasicLit:
		if typed.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(typed.Value)
		return value, err == nil
	case *ast.ParenExpr:
		return foldStringConcat(typed.X)
	case *ast.BinaryExpr:
		if typed.Op != token.ADD {
			return "", false
		}
		left, leftOK := foldStringConcat(typed.X)
		right, rightOK := foldStringConcat(typed.Y)
		if !leftOK || !rightOK {
			return "", false
		}
		return left + right, true
	}
	return "", false
}

// enclosingFunc names the function a position sits in — the declaration's whole
// range, so a literal inside a nested closure or a package-level `const` block
// is attributed to whatever actually contains it.
func enclosingFunc(file *ast.File, pos token.Pos) string {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || pos < fn.Pos() || pos > fn.End() {
			continue
		}
		return fn.Name.Name
	}
	return "(package level)"
}

// TestUnitStateEmitRefusesAnUnstampedTime is the other half of "an emit beside a
// store write passes the time that write PERSISTED": `emitUnitStateAt` exists to
// carry that value, so a caller reaching it without one is an engine bug, and
// the guard has to be loud rather than quietly substituting a clock. It is not
// fatal — a status transition the UI never hears about leaves a node stuck
// mid-flight forever, which is worse than a stamp one tick late — so the event
// still ships, stamped and reported.
func TestUnitStateEmitRefusesAnUnstampedTime(t *testing.T) {
	sink := &recordingLog{}
	h := newHarness(t, Config{Log: sink}, map[string]def.Workflow{"fan": fanOutWorkflow("fan", 1)}, []string{"project"}, nil)
	item := &runtimeItem{
		item:    store.WorkItem{ID: "unstamped-run", ProjectID: "project"},
		phaseID: "work", attempt: 1,
	}
	unit := &unitRun{id: "work-unit-0", index: 0, kind: UnitWork, status: "pending"}

	h.engine.emitUnitStateAt(item, unit, 0)

	events := h.emitter.phaseEvents("unstamped-run")
	if len(events) != 1 {
		t.Fatalf("unstamped emit produced %d events, want the transition to ship anyway: %+v", len(events), events)
	}
	if events[0].OccurredAt <= 0 {
		t.Fatalf("unstamped emit reached the wire unstamped: %+v", events[0])
	}
	if reported := sink.matching(LogEventEmitTimeMissing); len(reported) != 1 ||
		reported[0].ItemID != "unstamped-run" {
		t.Fatalf("an emit with no persisted time was corrected silently: %+v", reported)
	}
}
