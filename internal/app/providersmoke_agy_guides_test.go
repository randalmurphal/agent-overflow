//go:build providersmoke

package app

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil"

	"github.com/google/uuid"
)

// providerSmokeAgyGuideSentence finds the thread tools guide's sentence the
// model is asked to quote. Only that guide carries it, and agy shows the
// model no MCP server's `initialize` instructions, so the model can quote
// it only from the appended system prompt.
var providerSmokeAgyGuideSentence = regexp.MustCompile(`Answer once via [^.]*\.`)

// TestProviderSmokeAgyToolGuides proves a real agy model reads the tool
// servers' guides from the appended system prompt, and checks that the
// model's own reported list of tools it can call names every thread tool.
// That list is the model's report, not proof each tool is callable. One
// model turn.
func TestProviderSmokeAgyToolGuides(t *testing.T) {
	smoke := providerSmokeAgyCase()
	app, _ := setupE2EApp(t)
	// Titles are unrelated to this gate and should cost no extra turns.
	app.textGenerationExecutor = kerneltest.StubTextGenerationExecutor()
	attachProviderSmokeAgyAccounts(t, app)
	binary := preflightProviderBinary(t, app, smoke)
	preflightProviderAuth(t, app, smoke, binary)

	workspace := testutil.InitGitRepo(t)
	project, err := app.ensureProjectForWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	thread := e2eThread(uuid.NewString(), smoke.providerName, workspace)
	thread.Title = "Agent Overflow agy tool guides smoke"
	thread.ProjectID = project.ID
	thread.Model = smoke.model
	thread.RuntimeMode = string(provider.RuntimeAuto)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if row, err := app.store.GetThread(thread.ID); err == nil && row.SessionRef != "" {
			t.Logf("native agy smoke session: %s", row.SessionRef)
		}
		if err := app.StopSession(thread.ID); err != nil {
			t.Errorf("stop smoke session: %v", err)
		}
	})

	shape := app.threadToolsShape(thread.ID, subThreadPlace{}, false)
	sentence := providerSmokeAgyGuideSentence.FindString(app.threadToolsServer().Instructions(shape))
	if sentence == "" {
		t.Fatal("the thread tools guide has no sentence beginning \"Answer once via\"")
	}
	var want []string
	for _, tool := range app.threadToolsServer().Tools(shape) {
		want = append(want, tool["name"].(string))
	}
	prompt := "Do not call any tool. Answer from your instructions only, in exactly two parts.\n" +
		"QUOTE: copy, word for word, the one sentence in your instructions that begins with \"Answer once via\".\n" +
		"TOOLS: list, one per line, the name of every tool you can call directly whose name contains \"thread_\"."
	ctx, cancel := context.WithTimeout(context.Background(), providerSmokeRunDeadline)
	defer cancel()
	item, err := app.sendMessageWithOptions(ctx, thread.ID, prompt, sendMessageOptions{SendID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	reply := waitProviderSmokeMessage(t, ctx, app, thread.ID, item.ID)
	t.Logf("prompt:\n%s\nreply (%s):\n%s", prompt, time.Since(started).Round(time.Second), reply)

	plain := func(s string) string { return strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "")), " ") }
	if !strings.Contains(plain(reply), plain(sentence)) {
		t.Errorf("AGY GUIDE NOT READ: the reply does not quote the thread tools guide sentence %q", sentence)
	}
	// Only the TOOLS section counts, one name per line, so a name the QUOTE
	// mentions or a longer tool's name cannot stand in for a missing tool.
	_, toolsSection, found := strings.Cut(reply, "TOOLS:")
	if !found {
		t.Fatal("AGY TOOLS MISSING: the reply has no TOOLS: section")
	}
	var listed []string
	for line := range strings.Lines(toolsSection) {
		if line = strings.Trim(line, " \t\r\n-*`"); line != "" {
			listed = append(listed, line)
		}
	}
	var missing []string
	for _, name := range want {
		if !slices.ContainsFunc(listed, func(line string) bool { return line == name || strings.HasSuffix(line, "_"+name) }) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Errorf("AGY TOOLS MISSING: the model lists %d of %d thread tools; missing %v", len(want)-len(missing), len(want), missing)
	}
}
