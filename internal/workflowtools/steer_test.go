package workflowtools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/workflow/def"
)

// run_steer is a run-effect tool behind the start-run grant, like run_guide:
// a phase without the grant neither lists nor calls it, and a session confined
// to reads never does.
func TestRunSteerIsGatedLikeTheOtherRunActions(t *testing.T) {
	spec, ok := lookupTool("run_steer")
	if !ok {
		t.Fatal("run_steer is not in the tool table")
	}
	if spec.effect != effectRun || !slices.Equal(spec.grants, []def.Grant{def.GrantStartRun}) {
		t.Fatalf("run_steer effect/grants = %v/%v, want run/[start-run]", spec.effect, spec.grants)
	}
	if RunsReadOnly("run_steer") {
		t.Fatal("run_steer is offered to read-only sessions")
	}
	app := &fakeApp{}
	server := New(app)
	if slices.Contains(toolNames(server.Tools(phase(false))), "run_steer") {
		t.Fatal("a phase without start-run lists run_steer")
	}
	_, err := server.Call(context.Background(), phase(false, def.GrantIntrospect), "run_steer",
		json.RawMessage(`{"run_id":"r","text":"t"}`))
	if code, message := publicCode(t, err); code != CodeGrantRequired || !strings.Contains(message, `"start-run"`) {
		t.Fatalf("refusal = %s: %s", code, message)
	}
	if len(app.calls) != 0 {
		t.Fatalf("a refused steer reached the app: %v", app.calls)
	}
}

// The schema is closed, names its targeting fields, and requires only the run
// and the text.
func TestRunSteerSchema(t *testing.T) {
	schema := runSteerSchema()["inputSchema"].(map[string]any)
	if got := schema["required"].([]string); !slices.Equal(got, []string{"run_id", "text"}) {
		t.Fatalf("required = %v", got)
	}
	if schema["additionalProperties"] != false {
		t.Fatal("run_steer schema is open")
	}
	properties := schema["properties"].(map[string]any)
	for _, name := range []string{"run_id", "text", "unit_ids", "all_units", "fallback_to_guide"} {
		if _, ok := properties[name]; !ok {
			t.Fatalf("run_steer schema has no %q", name)
		}
	}
	if len(properties) != 5 {
		t.Fatalf("run_steer properties = %v", properties)
	}
}

// The arguments reach the app as typed, trimmed of nothing but the run id; a
// request naming units AND all units is refused before the app sees it.
func TestRunSteerPassesItsTargetingToTheApp(t *testing.T) {
	ctx := context.Background()
	app := &fakeApp{}
	server := New(app)
	if _, err := server.Call(ctx, interactive, "run_steer", json.RawMessage(
		`{"run_id":" r1 ","text":"prefer the smaller diff","unit_ids":["u1","u2"],"fallback_to_guide":true}`)); err != nil {
		t.Fatal(err)
	}
	want := SteerInput{RunID: "r1", Text: "prefer the smaller diff", UnitIDs: []string{"u1", "u2"}, FallbackToGuide: true}
	if app.steer.RunID != want.RunID || app.steer.Text != want.Text || !slices.Equal(app.steer.UnitIDs, want.UnitIDs) ||
		app.steer.AllUnits || !app.steer.FallbackToGuide {
		t.Fatalf("steer input = %+v, want %+v", app.steer, want)
	}

	app = &fakeApp{}
	server = New(app)
	_, err := server.Call(ctx, interactive, "run_steer", json.RawMessage(`{"run_id":"r","text":"t","unit_ids":["u"],"all_units":true}`))
	if code, message := publicCode(t, err); code != CodeInvalidRequest || !strings.Contains(message, "not both") {
		t.Fatalf("both selectors = %s: %s", code, message)
	}
	for name, args := range map[string]string{
		"no text":  `{"run_id":"r"}`,
		"no run":   `{"text":"t"}`,
		"unknown":  `{"run_id":"r","text":"t","unit":"u"}`,
		"bad type": `{"run_id":"r","text":"t","all_units":"yes"}`,
	} {
		if _, err := server.Call(ctx, interactive, "run_steer", json.RawMessage(args)); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if len(app.calls) != 0 {
		t.Fatalf("a refused steer reached the app: %v", app.calls)
	}
}
