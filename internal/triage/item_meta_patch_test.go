package triage

import (
	"encoding/json"
	"testing"
)

func TestMergeItemMetaJSONPatchesInOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		patches  []string
		want     string
	}{
		{"no patches keep the blob verbatim", `{ "a" : 1 }`, nil, `{ "a" : 1 }`},
		{"empty and malformed patches keep the blob verbatim", `{ "a" : 1 }`, []string{"", "{", "[1]", "null"}, `{ "a" : 1 }`},
		{"a patch re-encodes even when nothing differs", `{ "a" : 1 }`, []string{`{}`}, `{"a":1}`},
		{"later patches win", `{"a":1}`, []string{`{"a":2}`, `{"a":3}`}, `{"a":3}`},
		{"objects merge recursively", `{"b":{"c":1,"d":2}}`, []string{`{"b":{"c":3}}`, `{"b":{"e":[1, 2]}}`}, `{"b":{"c":3,"d":2,"e":[1,2]}}`},
		{"a scalar replaces an object", `{"b":{"c":1}}`, []string{`{"b":"s"}`}, `{"b":"s"}`},
		{"an object replaces a scalar", `{"b":"s"}`, []string{`{"b":{"c":1}}`}, `{"b":{"c":1}}`},
		{"a malformed blob is edited as empty", `{`, []string{`{"a":1}`}, `{"a":1}`},
		{"a null blob is edited as empty", `null`, []string{`{"a":1}`}, `{"a":1}`},
		{"a malformed patch is skipped among valid ones", `{"a":1}`, []string{`{"b":2}`, `{`, `{"c":3}`}, `{"a":1,"b":2,"c":3}`},
		{"HTML stays escaped", `{}`, []string{`{"h":"<b>&"}`}, `{"h":"\u003cb\u003e\u0026"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := make([]json.RawMessage, len(tc.patches))
			for i, patch := range tc.patches {
				patches[i] = json.RawMessage(patch)
			}
			if got := mergeItemMetaJSON(tc.existing, patches...); got != tc.want {
				t.Fatalf("mergeItemMetaJSON(%q, %q) = %q, want %q", tc.existing, tc.patches, got, tc.want)
			}
			chained := tc.existing
			for _, patch := range patches {
				chained = mergeItemMetaJSON(chained, patch)
			}
			if chained != tc.want {
				t.Fatalf("one patch per call gave %q, want %q", chained, tc.want)
			}
		})
	}
}

func TestItemMetaPatchMergeThenCorrelation(t *testing.T) {
	fields := itemMetaCorrelationFields{TaskID: "task-1", ParentToolUseID: "parent-1"}
	for _, tc := range []struct {
		name, existing, incoming, want string
	}{
		{"merge and fields in one blob", `{"a":1}`, `{"b":2}`, `{"a":1,"b":2,"parent_tool_use_id":"parent-1","task_id":"task-1"}`},
		{"unchanged fields after no patch keep the blob verbatim", `{ "task_id":"task-1", "parent_tool_use_id":"parent-1" }`, ``, `{ "task_id":"task-1", "parent_tool_use_id":"parent-1" }`},
		{"a patch that sets a field leaves nothing for the field to change", `{}`, `{"task_id":"task-1","parent_tool_use_id":"parent-1"}`, `{"parent_tool_use_id":"parent-1","task_id":"task-1"}`},
		{"a malformed blob is rebuilt", `{`, ``, `{"parent_tool_use_id":"parent-1","task_id":"task-1"}`},
		{"a null blob is rebuilt", `null`, ``, `{"parent_tool_use_id":"parent-1","task_id":"task-1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patch := newItemMetaPatch(tc.existing)
			patch.merge(json.RawMessage(tc.incoming))
			if err := patch.setCorrelation(fields); err != nil {
				t.Fatal(err)
			}
			got, err := patch.encode()
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			chained, err := mergeItemMetaCorrelationFields(mergeItemMetaJSON(tc.existing, json.RawMessage(tc.incoming)), fields)
			if err != nil {
				t.Fatal(err)
			}
			if chained != tc.want {
				t.Fatalf("one step per call gave %q, want %q", chained, tc.want)
			}
		})
	}
}

// Patches given together decode and encode the blob once; given one per
// call, every call round-trips the whole blob again.
func TestMergeItemMetaJSONBatchesTheRoundTrip(t *testing.T) {
	existing := benchLaunchMeta()
	patches := []json.RawMessage{
		json.RawMessage(`{"item_status":"completed"}`),
		json.RawMessage(`{"codex_live_projection":false}`),
		json.RawMessage(`{"subagentProgress":{"toolUses":14}}`),
	}
	batched := testing.AllocsPerRun(20, func() { mergeItemMetaJSON(existing, patches...) })
	chained := testing.AllocsPerRun(20, func() {
		meta := existing
		for _, patch := range patches {
			meta = mergeItemMetaJSON(meta, patch)
		}
	})
	if batched >= chained*2/3 {
		t.Fatalf("batched merge allocated %v times, one-per-call %v: the blob is not decoded once", batched, chained)
	}
}
