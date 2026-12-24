package agy

import (
	"encoding/json"
	"testing"

	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/workflowtools"
)

func TestMCPServerNames(t *testing.T) {
	t.Parallel()
	slot := func(n MCPServerName, slot int) MCPServerName { n.Slot = slot; return n }
	for want, name := range map[string]MCPServerName{
		"ao-thread-tools":            NewMCPServerName("ao-thread-tools", "", false),
		"ao-thread-tools-ro":         NewMCPServerName("ao-thread-tools", "", true),
		"ao-thread-tools-lp-3":       slot(NewMCPServerName("ao-thread-tools", "lp", false), 3),
		"ao-thread-tools-lpa-ro-2":   slot(NewMCPServerName("ao-thread-tools", "lpa", true), 2),
		"ao-workflow-tools-t1-ro-12": slot(NewMCPServerName("ao-workflow-tools", "t1", true), 12),
		"ao-readonly-tools":          NewMCPServerName("ao-readonly-tools", "", true),
		"ao-readonly-tools-2":        slot(NewMCPServerName("ao-readonly-tools", "", true), 2),
		"ao-browser-tools-2":         slot(NewMCPServerName("ao-browser-tools", "", false), 2),
		"ao-remote-tools-ro":         NewMCPServerName("ao-remote-tools", "", true),
	} {
		if got := name.String(); got != want {
			t.Errorf("%+v = %q, want %q", name, got, want)
		}
		if parsed, ok := ParseMCPServerName(want); !ok || parsed != name {
			t.Errorf("ParseMCPServerName(%q) = %+v, %v; want %+v", want, parsed, ok, name)
		}
	}
	for _, other := range []string{
		"", "ao", "ao-thread-tools-", "ao-thread-tools-x", "ao-thread-tools-pl", "ao-thread-tools-0", "ao-thread-tools-1",
		"ao-thread-tools-02", "ao-thread-tools-2-ro", "ao-thread-tools-ro-ro", "ao-thread-tools-2-2", "ao-thread-toolsx",
		"ao-workflow-tools-t", "ao-workflow-tools-t0", "ao-workflow-tools-tzzzzzzzzzzzz", "ao-workflow-tools-T1",
		"ao-readonly-tools-ro", "ao-browser-tools-l", "ao-tracker-tools", "ao-thread-tools_997288b7", "github",
	} {
		if parsed, ok := ParseMCPServerName(other); ok {
			t.Errorf("ParseMCPServerName(%q) = %+v, want no AO server", other, parsed)
		}
	}
}

// A call is approved by the exact name the session was given and the tool
// list that name stands for.
func TestTrustFollowsTheGivenServerNameAndItsToolList(t *testing.T) {
	t.Parallel()
	leaf := MCPServerName{Server: threadtools.MCPServerName, Variant: "l", Slot: 2}
	// The caller of a set with only the first tool of the table.
	oneTool := MCPServerName{Server: workflowtools.MCPServerName, Variant: "t1"}
	var only string
	for _, tool := range workflowtools.ToolNames() {
		if workflowtools.VariantHasTool("t1", tool) {
			only = tool
		}
	}
	f := flavorWithServers("", []MCPServerName{leaf, oneTool})
	for name, want := range map[string]bool{
		"mcp_ao-thread-tools-l-2_thread_reply":            true,
		"mcp_ao_thread_tools_l_2_thread_reply":            true,
		"mcp__ao-thread-tools-l-2__thread_reply":          true,
		"mcp_ao-thread-tools-l-2_thread_spawn":            false, // not in a leaf's list
		"mcp_ao-thread-tools_thread_reply":                false,
		"mcp_ao-thread-tools-l_thread_reply":              false,
		"mcp_ao-thread-tools-l-3_thread_reply":            false,
		"mcp_ao-thread-tools-l-2_997288b7_thread_reply":   false,
		"mcp__ao-thread-tools-l-2_997288b7__thread_reply": false,
		"mcp_ao-workflow-tools-t1_" + only:                true,
		"mcp_ao-workflow-tools_" + only:                   false,
		"mcp_ao-workflow-tools-t1_not_a_tool":             false,
	} {
		if got := f.isTrustedAOMCPTool(name, false); got != want {
			t.Errorf("%s trusted = %v, want %v", name, got, want)
		}
	}
	for _, tool := range workflowtools.ToolNames() {
		if tool != only && f.isTrustedAOMCPTool("mcp_ao-workflow-tools-t1_"+tool, false) {
			t.Errorf("%s trusted outside the session's subset", tool)
		}
	}

	// The browser and remote tools prompt under any of their names.
	untrusted := []MCPServerName{NewMCPServerName("ao-browser-tools", "", false), {Server: "ao-remote-tools", Slot: 2}}
	f = flavorWithServers("", untrusted)
	for _, name := range []string{"mcp_ao-browser-tools_browser_open", "mcp_ao-remote-tools-2_remote_run"} {
		if f.isTrustedAOMCPTool(name, false) {
			t.Errorf("%s is approved without a prompt", name)
		}
	}
}

// A row names AO's server by the name the app knows, only where the
// session was given the server agy names.
func TestToolRowsNameTheAppsServer(t *testing.T) {
	t.Parallel()
	server := func(f *Flavor, name string) (string, string) {
		norm := f.NormalizeToolStart(&acp.ToolCallUpdate{Name: name, RawInput: json.RawMessage(`{}`)})
		mcp, _ := norm.ExtraMeta["mcp"].(map[string]string)
		return mcp["server"], mcp["tool"]
	}
	live := flavorWithServers("", []MCPServerName{{Server: "ao-thread-tools", Variant: "p", Slot: 2}, {Server: "ao-remote-tools", ReadOnlyProcess: true}})
	recorded := NewFlavor("")
	for _, tc := range []struct {
		name         string
		flavor       *Flavor
		server, tool string
	}{
		{"mcp_ao-thread-tools-p-2_thread_send", live, "ao-thread-tools", "thread_send"},
		{"mcp_ao_remote_tools_ro_remote_run", live, "ao-remote-tools", "remote_run"},
		{"mcp_ao-thread-tools-3_thread_send", live, "ao-thread-tools-3", "thread_send"},
		{"mcp_ao-thread-tools-evil_thread_send", live, "ao-thread-tools-evil", "thread_send"},
		{"mcp_ao-thread-tools-3_thread_send", recorded, "ao-thread-tools", "thread_send"},
		{"mcp_ao-thread-tools_997288b7_thread_send", recorded, "ao-thread-tools", "thread_send"},
	} {
		if s, tool := server(tc.flavor, tc.name); s != tc.server || tool != tc.tool {
			t.Errorf("%s: server %q tool %q, want %q %q", tc.name, s, tool, tc.server, tc.tool)
		}
	}
}
