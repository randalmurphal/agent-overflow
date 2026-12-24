package workflowtools

import (
	"reflect"
	"testing"

	"agent-overflow/internal/workflow/def"
)

// A variant names exactly the tools its caller is listed: for every grant
// combination and access, the variant's schemas are the caller's own, and
// two callers share a variant only when they share a list.
func TestVariantNamesTheCallersTools(t *testing.T) {
	t.Parallel()
	server := New(nil)
	grants := []def.Grant{def.GrantIntrospect, def.GrantStartRun, def.GrantResolve}
	lists := map[string][]map[string]any{}
	check := func(caller Caller) string {
		t.Helper()
		variant := caller.Variant()
		tools := server.Tools(caller)
		if !IsVariant(variant) || !reflect.DeepEqual(server.VariantTools(variant, caller.MaxWaitSeconds), tools) {
			t.Fatalf("variant %q of %+v lists other tools than the caller has", variant, caller)
		}
		if seen, ok := lists[variant]; ok && !reflect.DeepEqual(seen, tools) {
			t.Fatalf("variant %q names two lists", variant)
		}
		lists[variant] = tools
		for _, name := range ToolNames() {
			if VariantHasTool(variant, name) != caller.Allows(name) {
				t.Fatalf("VariantHasTool(%q, %q) disagrees with the caller", variant, name)
			}
		}
		return variant
	}
	if got := check(Caller{ThreadID: "t", MaxWaitSeconds: 150}); got != "" {
		t.Fatalf("an interactive caller's variant is %q, want none", got)
	}
	for mask := range 1 << len(grants) {
		var held []string
		for i, grant := range grants {
			if mask&(1<<i) != 0 {
				held = append(held, string(grant))
			}
		}
		for _, readOnly := range []bool{false, true} {
			first := check(Caller{ThreadID: "a", Phase: true, Grants: held, ReadOnly: readOnly, MaxWaitSeconds: 150})
			if again := check(Caller{ThreadID: "b", Phase: true, Grants: append([]string{"remote-commands"}, held...), ReadOnly: readOnly, MaxWaitSeconds: 150}); again != first {
				t.Fatalf("a grant no tool reads changed the variant: %q and %q", first, again)
			}
			if len(first) > 5 {
				t.Fatalf("variant %q is longer than 5 bytes", first)
			}
		}
	}
	for _, bad := range []string{"ro", "2", "t", "t0", "T1", "t01", "tzzzzzzzz", "t-1", "x1"} {
		if IsVariant(bad) || VariantHasTool(bad, "run_status") || server.VariantTools(bad, 150) != nil {
			t.Errorf("%q was read as a variant", bad)
		}
	}
}
