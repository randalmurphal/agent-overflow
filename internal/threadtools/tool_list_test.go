package threadtools

import (
	"encoding/json"
	"testing"
)

// Every shape's tool list is exactly the one its ToolList names: nothing
// else about a shape (which computers, providers, profiles or level) reaches
// a schema, and no two lists share a name.
func TestToolsFollowTheToolListAlone(t *testing.T) {
	t.Parallel()
	server := New(nil)
	encode := func(tools []map[string]any) string {
		t.Helper()
		data, err := json.Marshal(tools)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	names := map[string]ToolList{}
	lists := map[string]string{}
	for _, computers := range [][]Computer{nil, {{ID: "one", Name: "One"}}, {{ID: "two", Name: "Two"}, {ID: "three", Name: "Three"}}} {
		for _, spawn := range []SpawnShape{{}, {Level: 1, Limit: 3, Providers: []string{"claude"}}, {Level: 2, Limit: 3, Profiles: []string{"Profile"}}, {Level: 3, Limit: 3}, {Level: 1, Limit: 1, Providers: []string{"codex", "agy"}}} {
			for _, off := range []bool{false, true} {
				shape := Shape{Computers: computers, Spawn: spawn, AssistantsOff: off, MaxWaitSeconds: 150}
				toolList := shape.ToolList()
				variant := toolList.Variant()
				if parsed, ok := ParseVariant(variant); !ok || parsed != toolList {
					t.Fatalf("ParseVariant(%q) = %+v, %v; want %+v", variant, parsed, ok, toolList)
				}
				if other, seen := names[variant]; seen && other != toolList {
					t.Fatalf("%+v and %+v are both named %q", other, toolList, variant)
				}
				names[variant] = toolList
				got := encode(server.Tools(shape))
				if want := encode(server.ListTools(toolList, 150)); got != want {
					t.Fatalf("shape %+v has other tools than its list %q", shape, variant)
				}
				lists[got] = variant
			}
		}
	}
	if len(names) != 8 || len(lists) != 8 {
		t.Fatalf("%d names and %d distinct lists, want 8 of each", len(names), len(lists))
	}
	if (ToolList{}).Variant() != "" {
		t.Fatal("the standard list has a variant name")
	}
	for _, bad := range []string{"x", "pl", "ll", "ro", "2", "L", "l-p"} {
		if _, ok := ParseVariant(bad); ok || VariantHasTool(bad, "thread_send") {
			t.Errorf("%q was read as a variant", bad)
		}
	}
	for _, tc := range []struct {
		variant, tool string
		want          bool
	}{
		{"", "thread_spawn", true}, {"l", "thread_spawn", false}, {"p", "thread_spawn", true},
		{"a", "thread_watch", true}, {"", "thread_watch", false}, {"lpa", "thread_reply", true},
		{"", "thread_nope", false},
	} {
		if got := VariantHasTool(tc.variant, tc.tool); got != tc.want {
			t.Errorf("VariantHasTool(%q, %q) = %v", tc.variant, tc.tool, got)
		}
	}
}
