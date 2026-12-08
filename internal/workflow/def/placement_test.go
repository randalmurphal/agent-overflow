package def

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

const (
	computerA = "6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f"
	computerB = "0b8e7d6c-5a4b-4f3e-8d2c-1b0a9f8e7d6c"
)

func TestEffectiveComputerPrefersTheMostSpecificDeclaration(t *testing.T) {
	phase := Phase{ID: "port", Shape: ShapeFanOut, Computer: computerA}
	pinned := Unit{ID: "pinned", Computer: computerB}
	open := Unit{ID: "open"}
	cases := []struct {
		name      string
		phase     Phase
		unit      *Unit
		inherited string
		want      string
	}{
		{"run owner by default", Phase{ID: "solo"}, nil, "", ""},
		{"inherited from the call edge", Phase{ID: "solo"}, nil, computerB, computerB},
		{"phase over inherited", Phase{ID: "solo", Computer: computerA}, nil, computerB, computerA},
		{"fan-out default for a unit", phase, &open, computerB, computerA},
		{"unit over fan-out default", phase, &pinned, "", computerB},
		{"unit over inherited", Phase{ID: "port", Shape: ShapeFanOut}, &pinned, computerA, computerB},
		{"unit without declarations inherits", Phase{ID: "port", Shape: ShapeFanOut}, &open, computerA, computerA},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := EffectiveComputer(test.phase, test.unit, test.inherited); got != test.want {
				t.Fatalf("EffectiveComputer = %q, want %q", got, test.want)
			}
		})
	}
}

func TestValidatePlacementRefusesAnythingButAComputerID(t *testing.T) {
	for _, value := range []string{
		"macaroni-air", "linux", "${inputs.computer}",
		strings.ToUpper(computerA), "{" + computerA + "}",
		// A version 1 UUID is not an ID a backend mints.
		"6f1c2a1e-8d4b-1c7a-9e2f-1a2b3c4d5e6f",
	} {
		t.Run(value, func(t *testing.T) {
			resolved := validResolved(t)
			resolved.Workflow.Phases[0].Computer = value
			result := Validate(resolved, validBindings(), nil)
			_ = requireFinding(t, result, "placement.computer", "is not a computer ID")
		})
	}
	t.Run("valid id", func(t *testing.T) {
		resolved := validResolved(t)
		resolved.Workflow.Phases[0].Computer = computerA
		requireValid(t, Validate(resolved, validBindings(), nil))
	})
}

func TestValidatePlacementChecksEveryUnitRole(t *testing.T) {
	t.Run("static units and join", func(t *testing.T) {
		workflow := staticFanOutWorkflow()
		workflow.Phases[1].Computer = computerA
		workflow.Phases[1].FanOut[0].Computer = computerB
		workflow.Phases[1].FanOut[1].Computer = "beta-box"
		workflow.Phases[1].Join.Computer = "join-box"
		result := Validate(fanOutFixture(t, workflow, fanOutPrompts()), validBindings(), nil)
		_ = requireFinding(t, result, "placement.computer", `"beta-box"`)
		_ = requireFinding(t, result, "placement.computer", `"join-box"`)
		if got := len(findingsWithCode(result, "placement.computer")); got != 2 {
			t.Fatalf("placement findings = %d, want 2:\n%s", got, formatFindings(result.Findings))
		}
	})
	t.Run("dynamic template", func(t *testing.T) {
		workflow := dynamicFanOutWorkflow()
		workflow.Phases[1].Unit.Computer = "gpu"
		result := Validate(fanOutFixture(t, workflow, fanOutPrompts()), validBindings(), nil)
		finding := requireFinding(t, result, "placement.computer", `"gpu"`)
		if !strings.Contains(finding.Element, unitRoleTemplate) {
			t.Fatalf("finding element %q does not name the unit template", finding.Element)
		}
	})
	t.Run("valid ids on every role", func(t *testing.T) {
		workflow := dynamicFanOutWorkflow()
		workflow.Phases[1].Computer = computerA
		workflow.Phases[1].Unit.Computer = computerB
		workflow.Phases[1].Join.Computer = computerA
		requireValid(t, Validate(fanOutFixture(t, workflow, fanOutPrompts()), validBindings(), nil))
	})
}

func TestValidatePlacementRefusesGrantsOnARemoteElement(t *testing.T) {
	t.Run("single phase", func(t *testing.T) {
		resolved := validResolved(t)
		resolved.Workflow.Phases[0].Computer = computerA
		resolved.Workflow.Phases[0].Grants = []string{string(GrantIntrospect)}
		_ = requireFinding(t, Validate(resolved, validBindings(), nil), "placement.grants", "scoped to the run on this computer")
	})
	t.Run("fan-out unit placed by its own declaration", func(t *testing.T) {
		workflow := dynamicFanOutWorkflow()
		workflow.Phases[1].Grants = []string{string(GrantIntrospect)}
		workflow.Phases[1].Unit.Computer = computerB
		_ = requireFinding(t, Validate(fanOutFixture(t, workflow, fanOutPrompts()), validBindings(), nil), "placement.grants", "")
	})
	t.Run("granted phase on this computer", func(t *testing.T) {
		workflow := dynamicFanOutWorkflow()
		workflow.Phases[1].Grants = []string{string(GrantIntrospect)}
		requireValid(t, Validate(fanOutFixture(t, workflow, fanOutPrompts()), validBindings(), nil))
	})
}

func TestValidatePlacementFollowsTheCallEdge(t *testing.T) {
	child := auditChild()
	child.Phases[0] = Phase{
		ID: "inspect", Driver: DriverAgent, Provider: "codex", Model: "test-model", Prompt: "inline prompt",
		Grants: []string{string(GrantIntrospect)}, Outputs: child.Phases[0].Outputs,
		Gate: Gate{Routes: []Route{{To: "done"}}},
	}
	caller := callerOf("child-audit", map[string]string{"subject": "prepare.target"}, nil)
	caller.Phases[1].Computer = computerA
	result := Validate(resolvedFor(caller), nil, callsFor(child))
	finding := requireFinding(t, result, "placement.grants", `phase "inspect" declares grants`)
	if !strings.Contains(finding.Element, `phase "audit"`) {
		t.Fatalf("finding names %q, want the call phase", finding.Element)
	}

	// The child's own computer: keeps its grants off this edge's placement,
	// but it is the child's own declaration the child's validation refuses.
	caller.Phases[1].Computer = ""
	if got := findingsWithCode(Validate(resolvedFor(caller), nil, callsFor(child)), "placement.grants"); len(got) != 0 {
		t.Fatalf("an unplaced call edge reported placement findings: %+v", got)
	}
}

func TestPlacementParsesFromYAMLAndOldSnapshotsDecode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "placed.yaml")
	writeFile(t, path, `id: placed
name: Placed
phases:
  - id: build
    driver: tool
    command: report
    computer: `+computerA+`
    gate:
      routes:
        - to: port
  - id: port
    shape: fan-out
    computer: `+computerA+`
    fan_out:
      - id: alpha
        command: report
        computer: `+computerB+`
      - id: beta
        command: report
    join:
      id: merge
      command: report
    gate:
      routes:
        - to: done
`)
	workflow, err := ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if workflow.Phases[0].Computer != computerA || workflow.Phases[1].FanOut[0].Computer != computerB {
		t.Fatalf("computer fields were not parsed: %+v", workflow.Phases)
	}
	encoded, err := json.Marshal(workflow)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Workflow
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := EffectiveComputer(decoded.Phases[1], &decoded.Phases[1].FanOut[1], ""); got != computerA {
		t.Fatalf("round-tripped fan-out default = %q, want %q", got, computerA)
	}

	// A snapshot frozen before placement existed has no `computer` key at all.
	legacy := []byte(`{"id":"old","name":"Old","phases":[{"id":"a","driver":"tool","check":"test","gate":{"routes":[{"to":"done"}]}}]}`)
	var old Workflow
	if err := json.Unmarshal(legacy, &old); err != nil {
		t.Fatalf("decode legacy snapshot: %v", err)
	}
	if got := EffectiveComputer(old.Phases[0], nil, ""); got != "" {
		t.Fatalf("legacy snapshot placed on %q", got)
	}
	// And a snapshot without placement encodes without the key, so an older
	// build reading a newer snapshot sees what it always saw.
	if again, _ := json.Marshal(old); bytes.Contains(again, []byte(`"computer"`)) {
		t.Fatalf("an unplaced snapshot encodes a computer key: %s", again)
	}
}

func TestAuthoringSchemaAcceptsOnlyComputerIDs(t *testing.T) {
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(AuthoringSchema()))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("workflow.schema.json", document); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile("workflow.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	authored := func(phaseComputer, unitComputer string) any {
		source := `id: placed
name: Placed
phases:
  - id: port
    shape: fan-out
    computer: "` + phaseComputer + `"
    fan_out:
      - id: alpha
        command: report
        computer: "` + unitComputer + `"
    join:
      id: merge
      command: report
    gate:
      routes:
        - to: done
`
		var value any
		if err := yaml.Unmarshal([]byte(source), &value); err != nil {
			t.Fatal(err)
		}
		// Round-trip through JSON so the instance has JSON's types.
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
		if err != nil {
			t.Fatal(err)
		}
		return instance
	}
	if err := compiled.Validate(authored(computerA, computerB)); err != nil {
		t.Fatalf("schema refused computer IDs: %v", err)
	}
	if err := compiled.Validate(authored("macaroni-air", computerB)); err == nil {
		t.Fatal("schema accepted a computer name on a phase")
	}
	if err := compiled.Validate(authored(computerA, strings.ToUpper(computerB))); err == nil {
		t.Fatal("schema accepted a non-canonical ID on a unit")
	}
}
