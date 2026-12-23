package main

import (
	"encoding/json"
	"strings"
	"testing"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/harness/scenario"
	"agent-overflow/internal/provider/agy"
)

// A scenario names one of the app's servers as the app does. The agy mock
// calls it under the name and with the secret the session was given, and
// names the session in the call's metadata as agy does.
func TestAgyMcpCallNamesItsSession(t *testing.T) {
	server := startMcpTestServer(t)
	sc := &scenario.Scenario{
		Version:  scenario.CurrentVersion,
		Name:     "agy-mcp",
		Provider: scenario.ProviderAgy,
		Turns:    []scenario.Turn{{Steps: []scenario.Step{mcpCallStep("ao-thread-tools", "json_ok", `{"text":"x"}`)}}},
	}
	_, reports, env := mcpControl(t, sc)
	p := startMock(t, []string{"acp"}, env, t.TempDir())
	p.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	p.expectLineContaining(`"id":1`, testTimeout)
	wireName := agy.NewMCPServerName("ao-thread-tools", "l", true).String()
	p.send(mustJSON(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{
		"cwd": t.TempDir(),
		"mcpServers": []map[string]any{{
			"type": "http", "name": wireName, "url": server.url(),
			"headers": []map[string]string{{"name": mcpTestHeaderName, "value": mcpTestHeaderVal}},
		}},
	}}))
	var opened struct {
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(p.expectLineContaining(`"id":2`, testTimeout)), &opened); err != nil || opened.Result.SessionID == "" {
		t.Fatalf("session/new: %v, id %q", err, opened.Result.SessionID)
	}
	p.send(mustJSON(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": opened.Result.SessionID, "prompt": []map[string]string{{"type": "text", "text": "go"}},
	}}))
	if call := p.expectLineContaining(`"tool_call"`, testTimeout); !strings.Contains(call, `"mcp_`+wireName+`_json_ok"`) {
		t.Errorf("tool call: %s", call)
	}
	p.expectLineContaining(`"stopReason"`, testTimeout)

	seen, report := drainReports(t, reports, control.ReportMcpResult)
	if report.IsError || report.Detail != "ao-thread-tools/json_ok" {
		t.Errorf("mcp_result: %+v", report)
	}
	for _, r := range seen {
		if r.Kind == control.ReportSessionConfig && strings.Join(r.SessionConfig.MCPServers, ",") != "ao-thread-tools" {
			t.Errorf("reported servers: %v", r.SessionConfig.MCPServers)
		}
	}
	want := map[string]any{
		"antigravity.google/conversation_id":      opened.Result.SessionID,
		"antigravity.google/root_conversation_id": opened.Result.SessionID,
	}
	if meta := server.lastCallMeta(); mustJSON(meta) != mustJSON(want) {
		t.Errorf("tools/call _meta = %v, want %v", meta, want)
	}
	if _, _, header, _ := server.snapshot(); header != mcpTestHeaderVal {
		t.Error("the configured header was not sent")
	}
	assertNoMcpSecrets(t, p, seen, server.url())
	p.closeStdinAndExpectExit(0, testTimeout)
}
