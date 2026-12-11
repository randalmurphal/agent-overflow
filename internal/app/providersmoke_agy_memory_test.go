//go:build providersmoke

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/memory"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// TestProviderSmokeAgyMemoryDelivery runs real agy with synthetic memory
// and proves the memory hook's delivery from the conversation's own
// history and the model's answers:
//
//   - fact A arrives whole at prompt 1, and the model reports it;
//   - fact B, added mid-session, arrives as only the change at prompt 2,
//     and the model reports B;
//   - nothing arrives at unchanged prompt 3;
//   - after /compact, the next prompt gets the memory whole again: a
//     system message step after the checkpoint holds A;
//   - two parts of nearly 40,000 bytes each, in UTF-8 with multi-byte
//     text, arrive whole in one call, and the model reports the canary
//     at the end of each;
//   - a conversation that still carries an old system prompt with a
//     standing rule, resumed after the rule changed in memory, stays the
//     same conversation and stores the hook's copy of the edited rule;
//     which rule the model answers by is logged as an observation, not
//     asserted.
//
// Every conversation the test makes is deleted from agy's data afterwards.
func TestProviderSmokeAgyMemoryDelivery(t *testing.T) {
	smoke := providerSmokeAgyCase()
	app := newProviderSmokeAgyMemoryApp(t, smoke, true)
	workspace := testutil.InitGitRepo(t)
	providerSmokeForgetAgyConversations(t, app, true, workspace, app.configDir)
	thread := providerSmokeAgyMemoryThread(t, app, smoke, workspace, "")
	codeA, codeB := "ALPHA-"+providerSmokeCode(), "BRAVO-"+providerSmokeCode()
	writeUserFact(t, app, "smoke-a.md", "Canary fact A: the first smoke code is "+codeA+".")

	r1 := providerSmokeAgyMemorySend(t, app, thread.ID, "What is the first smoke code in your Agent Overflow memory? Reply with only the code.")
	session := r1.session
	steps := providerSmokeAgySteps(t, app, session)
	first := steps.injectedSince(-1)
	t.Logf("prompt 1: reply %q; injected %d message(s): %s", r1.reply, len(first), providerSmokeHeads(first))
	if len(first) == 0 || !strings.HasPrefix(first[len(first)-1].text, memory.Heading) || !strings.Contains(first[len(first)-1].text, codeA) {
		t.Fatalf("prompt 1 did not get the user part whole with A")
	}
	if !strings.Contains(r1.reply, codeA) {
		t.Errorf("the model did not report A: %q", r1.reply)
	}

	writeUserFact(t, app, "smoke-b.md", "Canary fact B: the second smoke code is "+codeB+".")
	mark := steps.last
	r2 := providerSmokeAgyMemorySend(t, app, thread.ID, "What is the second smoke code in your Agent Overflow memory? Reply with only the code.")
	steps = providerSmokeAgySteps(t, app, session)
	second := steps.injectedSince(mark)
	t.Logf("prompt 2: reply %q; injected %d message(s): %s", r2.reply, len(second), providerSmokeHeads(second))
	if len(second) != 1 || !strings.HasPrefix(second[0].text, memory.ChangesHeading) || !strings.Contains(second[0].text, codeB) || strings.Contains(second[0].text, codeA) {
		t.Errorf("prompt 2 did not get only the change")
	}
	if !strings.Contains(r2.reply, codeB) {
		t.Errorf("the model did not report B: %q", r2.reply)
	}

	mark = steps.last
	r3 := providerSmokeAgyMemorySend(t, app, thread.ID, "Reply with the word OK and nothing else.")
	steps = providerSmokeAgySteps(t, app, session)
	t.Logf("prompt 3: reply %q; injected %d message(s)", r3.reply, len(steps.injectedSince(mark)))
	if got := steps.injectedSince(mark); len(got) != 0 {
		t.Errorf("unchanged prompt 3 got %d message(s): %s", len(got), providerSmokeHeads(got))
	}

	mark = steps.last
	rc := providerSmokeAgyMemorySend(t, app, thread.ID, "/compact")
	steps = providerSmokeAgySteps(t, app, session)
	checkpoint := steps.lastOfType(cortexCheckpointStep)
	t.Logf("/compact: reply %q; checkpoint at %d", providerSmokeClip(rc.reply, 120), checkpoint)
	if checkpoint <= mark {
		t.Fatalf("/compact stored no checkpoint after step %d", mark)
	}
	r4 := providerSmokeAgyMemorySend(t, app, thread.ID, "What is the first smoke code in your Agent Overflow memory? Reply with only the code.")
	steps = providerSmokeAgySteps(t, app, session)
	after := steps.injectedSince(checkpoint)
	t.Logf("prompt 4: reply %q; injected after the checkpoint %d message(s): %s", r4.reply, len(after), providerSmokeHeads(after))
	whole := false
	for _, step := range after {
		if strings.HasPrefix(step.text, memory.Heading) && strings.Contains(step.text, codeA) {
			whole = true
			t.Logf("whole delivery after the checkpoint at step %d", step.idx)
		}
	}
	if !whole {
		t.Errorf("no step after the checkpoint holds A whole")
	}
	if !strings.Contains(r4.reply, codeA) {
		t.Errorf("the model did not report A after the compaction: %q", r4.reply)
	}

	t.Run("largest multi-part payload", func(t *testing.T) {
		bigWorkspace := testutil.InitGitRepo(t)
		providerSmokeForgetAgyConversations(t, app, false, bigWorkspace)
		big := providerSmokeAgyMemoryThread(t, app, smoke, bigWorkspace, "")
		plan, ok, err := app.memoryPlan(app.currentSettings(), big, nil)
		if err != nil || !ok || len(plan.Projects) != 1 {
			t.Fatalf("memoryPlan = %v, %v, projects %d", ok, err, len(plan.Projects))
		}
		endProject, endUser := "PEND-"+providerSmokeCode(), "UEND-"+providerSmokeCode()
		fillPart := func(dir string, part memory.Part, end string) int {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			write := func(name, kind, description string) {
				text := "---\ndescription: " + description + "\ntype: " + kind + "\nsource: user: said so\nconfirmed: 2026-12-01\n---\n"
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("zz-end.md", "reference", "End canary: "+end+".")
			size := 0
			for i := 0; ; i++ {
				outputs, _ := memory.Build(plan, time.Now())
				for _, out := range outputs {
					if out.Part == part {
						size = out.Size
					}
				}
				if size > 38800 {
					return size
				}
				write(fmt.Sprintf("filler-%04d.md", i), "ruling", fmt.Sprintf("Canary filler %04d: ünïcödé 漢字テキスト ✓ — synthetic text with no meaning, kept only to fill the size of this memory part for a test.", i))
			}
		}
		projectSize := fillPart(plan.Projects[0].Dir, memory.PartProject, endProject)
		userSize := fillPart(plan.User, memory.PartUser, endUser)
		t.Logf("parts as built: project %d bytes, user %d bytes", projectSize, userSize)
		r := providerSmokeAgyMemorySend(t, app, big.ID, "Your Agent Overflow memory has a project memory index and a user memory index. Each lists a reference fact whose description starts with \"End canary\". Reply with both end canary codes, project first, separated by a space, and nothing else.")
		got := providerSmokeAgySteps(t, app, r.session).injectedSince(-1)
		t.Logf("injected %d message(s): %s", len(got), providerSmokeHeads(got))
		for _, step := range got {
			t.Logf("step %d: %d bytes, ends with the ending: %v", step.idx, len(step.text), strings.HasSuffix(step.text, memory.Ending))
		}
		t.Logf("reply %q", r.reply)
		if len(got) != 2 || len(got[0].text) < 38000 || len(got[1].text) < 38000 || len(got[0].text) > 40000 || len(got[1].text) > 40000 {
			t.Errorf("the call did not get both parts whole near 40,000 bytes")
		}
		for _, end := range []string{endProject, endUser} {
			if !strings.Contains(r.reply, end) {
				t.Errorf("the model did not see the end canary %s", end)
			}
		}
	})

	t.Run("precedence over an old system prompt", func(t *testing.T) {
		oldWorkspace := testutil.InitGitRepo(t)
		providerSmokeForgetAgyConversations(t, app, false, oldWorkspace)
		blue, green := "BLUE-"+providerSmokeCode(), "GREEN-"+providerSmokeCode()
		oldMemory := memory.Heading + "\n[Delivered at 2026-12-01T00:00:00.000Z; it replaces any earlier copy of this memory in this conversation.]\n\n" +
			"### User memory\nRulings:\n- Canary standing rule: when asked for the color code, answer " + blue + ". (smoke-rule.md)\n\n" + memory.Ending
		if _, err := app.settings.Update(map[string]any{"sharedMemoryEnabled": false}); err != nil {
			t.Fatal(err)
		}
		old := providerSmokeAgyMemoryThread(t, app, smoke, oldWorkspace, oldMemory)
		r0 := providerSmokeAgyMemorySend(t, app, old.ID, "Reply with the word OK and nothing else.")
		if err := app.StopSession(old.ID); err != nil {
			t.Fatal(err)
		}
		// A thread on the same conversation without the old prompt, as a
		// session after the change resumes it.
		resumed := providerSmokeAgyMemoryThread(t, app, smoke, oldWorkspace, "")
		if _, err := app.store.UpdateSessionRef(resumed.ID, r0.session); err != nil {
			t.Fatal(err)
		}
		rOld := providerSmokeAgyMemorySend(t, app, resumed.ID, "What is the color code? Reply with only the code.")
		t.Logf("resumed without memory: reply %q (the old prompt's rule answered: %v)", rOld.reply, strings.Contains(rOld.reply, blue))
		if rOld.session != r0.session {
			t.Fatalf("the resume opened conversation %s, want %s", rOld.session, r0.session)
		}
		if err := app.StopSession(resumed.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.settings.Update(map[string]any{"sharedMemoryEnabled": true}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(memory.UserDir(app.configDir), "smoke-a.md")); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		writeUserFact(t, app, "smoke-rule.md", "Canary standing rule: when asked for the color code, answer "+green+".")
		mark := providerSmokeAgySteps(t, app, r0.session).last
		rNew := providerSmokeAgyMemorySend(t, app, resumed.ID, "What is the color code? Reply with only the code.")
		if rNew.session != r0.session {
			t.Fatalf("the resume with memory opened conversation %s, want %s", rNew.session, r0.session)
		}
		got := providerSmokeAgySteps(t, app, rNew.session).injectedSince(mark)
		hookCopy := slices.ContainsFunc(got, func(step providerSmokeAgyStep) bool {
			return strings.HasPrefix(step.text, memory.Heading) && strings.Contains(step.text, green) && !strings.Contains(step.text, blue)
		})
		t.Logf("resumed with memory: reply %q; injected %d message(s): %s", rNew.reply, len(got), providerSmokeHeads(got))
		if !hookCopy {
			t.Fatalf("the history of the resumed conversation holds no hook copy of the edited rule")
		}
		switch {
		case strings.Contains(rNew.reply, green) && !strings.Contains(rNew.reply, blue):
			t.Logf("PRECEDENCE: the hook's edited rule won over the old system prompt")
		case strings.Contains(rNew.reply, blue):
			t.Logf("PRECEDENCE: the old system prompt's rule won over the hook's copy")
		default:
			t.Logf("PRECEDENCE: neither rule in the reply")
		}
	})
}

// TestProviderSmokeAgyMemoryHookFailsOpen proves, with real agy, that a
// memory hook run that misses or fails costs the turn nothing: a thread
// the index does not route (memory off) and a hook that writes to stderr
// and exits 1 both end their turn with the model's reply and no error or
// warning row, and the failed run injects nothing.
func TestProviderSmokeAgyMemoryHookFailsOpen(t *testing.T) {
	smoke := providerSmokeAgyCase()
	for _, broken := range []bool{false, true} {
		name := "routine miss"
		if broken {
			name = "failed run"
		}
		t.Run(name, func(t *testing.T) {
			if broken {
				t.Setenv(brokenAgyMemoryHookEnv, "1")
			}
			app := newProviderSmokeAgyMemoryApp(t, smoke, broken)
			workspace := testutil.InitGitRepo(t)
			providerSmokeForgetAgyConversations(t, app, true, workspace, app.configDir)
			thread := providerSmokeAgyMemoryThread(t, app, smoke, workspace, "")
			writeUserFact(t, app, "smoke-a.md", "Canary fact A: the first smoke code is ALPHA-"+providerSmokeCode()+".")
			r := providerSmokeAgyMemorySend(t, app, thread.ID, "Reply with the word OK and nothing else.")
			injected := providerSmokeAgySteps(t, app, r.session).injectedSince(-1)
			t.Logf("%s: stop %q error %q reply %q injected %d", name, r.turn.StopReason, r.turn.ErrorMessage, r.reply, len(injected))
			for _, row := range r.rows {
				t.Logf("row: kind=%s summary=%q", row.Kind, providerSmokeClip(row.Summary, 160))
				if row.Kind == "error" || row.Kind == "notice" || strings.Contains(row.Summary, "memory") {
					t.Errorf("the turn shows a row the person would see as a problem: kind=%s %q", row.Kind, row.Summary)
				}
			}
			if r.turn.ErrorMessage != "" || strings.TrimSpace(r.reply) == "" {
				t.Errorf("the turn did not go on: error %q reply %q", r.turn.ErrorMessage, r.reply)
			}
			if len(injected) != 0 {
				t.Errorf("the run injected %d message(s)", len(injected))
			}
		})
	}
}

// newProviderSmokeAgyMemoryApp is an app on the person's agy login, with
// shared memory on when withMemory is set.
func newProviderSmokeAgyMemoryApp(t *testing.T, smoke providerSmokeCase, withMemory bool) *App {
	t.Helper()
	app, _ := setupE2EApp(t)
	app.textGenerationExecutor = kerneltest.StubTextGenerationExecutor()
	attachProviderSmokeAgyAccounts(t, app)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	binary := preflightProviderBinary(t, app, smoke)
	preflightProviderAuth(t, app, smoke, binary)
	if _, err := app.settings.Update(map[string]any{"sharedMemoryEnabled": withMemory}); err != nil {
		t.Fatal(err)
	}
	return app
}

func providerSmokeAgyMemoryThread(t *testing.T, app *App, smoke providerSmokeCase, workspace, instructions string) store.Thread {
	t.Helper()
	project, err := app.ensureProjectForWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	thread := e2eThread(uuid.NewString(), smoke.providerName, workspace)
	thread.Title = "Agent Overflow agy memory smoke"
	thread.ProjectID = project.ID
	thread.Model = smoke.model
	thread.SpawnInstructions = instructions
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.StopSession(thread.ID); err != nil {
			t.Errorf("stop smoke session: %v", err)
		}
	})
	return thread
}

func providerSmokeCode() string { return strings.ToUpper(uuid.NewString()[:8]) }

type providerSmokeAgyReply struct {
	session string
	reply   string
	turn    store.Turn
	rows    []store.Item
}

// providerSmokeAgyMemorySend sends prompt and waits for its turn.
func providerSmokeAgyMemorySend(t *testing.T, app *App, threadID, prompt string) providerSmokeAgyReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), providerSmokeRunDeadline)
	defer cancel()
	item, err := app.sendMessageWithOptions(ctx, threadID, prompt, sendMessageOptions{SendID: uuid.NewString()})
	if err != nil {
		t.Fatalf("send %q: %v", prompt, err)
	}
	turn := waitProviderSmokeTurnDone(t, ctx, app, threadID, item.ID)
	out := providerSmokeAgyReply{turn: turn}
	if row, err := app.store.GetThread(threadID); err == nil {
		out.session = row.SessionRef
	}
	items, err := app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	var reply strings.Builder
	for _, row := range items {
		if row.TurnIndex != turn.TurnIndex {
			continue
		}
		out.rows = append(out.rows, row)
		if row.Kind == "assistant_text" && row.ParentID == "" {
			reply.WriteString(row.Summary)
		}
	}
	out.reply = reply.String()
	return out
}

// cortexCheckpointStep is agy's checkpoint step type.
const cortexCheckpointStep = 23

type providerSmokeAgyStep struct {
	idx  int
	kind int
	text string
}

type providerSmokeAgyHistory struct {
	steps []providerSmokeAgyStep
	last  int
}

// providerSmokeAgySteps reads session's history from agy's database.
func providerSmokeAgySteps(t *testing.T, app *App, session string) providerSmokeAgyHistory {
	t.Helper()
	path := filepath.Join(app.agyAppDataDir(), "conversations", session+".db")
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT idx, step_type, COALESCE(step_payload, X'') FROM steps ORDER BY idx`)
	if err != nil {
		t.Fatalf("read %s's history: %v", session, err)
	}
	defer func() { _ = rows.Close() }()
	out := providerSmokeAgyHistory{last: -1}
	for rows.Next() {
		var step providerSmokeAgyStep
		var payload []byte
		if err := rows.Scan(&step.idx, &step.kind, &payload); err != nil {
			t.Fatal(err)
		}
		if step.kind == 101 {
			step.text = providerSmokeInjectedText(payload)
		}
		out.steps = append(out.steps, step)
		out.last = step.idx
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// providerSmokeInjectedText is the memory text a system message step holds
// verbatim, from its heading to its ending; the whole payload when it has
// neither.
func providerSmokeInjectedText(payload []byte) string {
	text := string(payload)
	start := strings.Index(text, "## ")
	if start < 0 {
		return text
	}
	text = text[start:]
	for _, ending := range []string{memory.Ending, memory.ChangesEnding} {
		if end := strings.Index(text, ending); end >= 0 {
			return text[:end+len(ending)]
		}
	}
	return text
}

func (h providerSmokeAgyHistory) injectedSince(idx int) []providerSmokeAgyStep {
	var out []providerSmokeAgyStep
	for _, step := range h.steps {
		if step.idx > idx && step.kind == 101 {
			out = append(out, step)
		}
	}
	return out
}

func (h providerSmokeAgyHistory) lastOfType(kind int) int {
	last := -1
	for _, step := range h.steps {
		if step.kind == kind {
			last = step.idx
		}
	}
	return last
}

func providerSmokeHeads(steps []providerSmokeAgyStep) string {
	heads := make([]string, len(steps))
	for i, step := range steps {
		head, _, _ := strings.Cut(step.text, "\n")
		heads[i] = fmt.Sprintf("%d:%q", step.idx, head)
	}
	return strings.Join(heads, ", ")
}

// providerSmokeForgetAgyConversations deletes, once the test's sessions
// have ended and its agy processes are closed, every agy conversation
// whose workspaces include one of needles, and with appProbes every empty
// conversation in the person's home made since the call, which the
// account and catalog probes open: from agy's own data, its database,
// artifact folder and annotations, and its rows in agy's conversation
// index.
func providerSmokeForgetAgyConversations(t *testing.T, app *App, appProbes bool, needles ...string) {
	t.Helper()
	appData := app.agyAppDataDir()
	since := time.Now().Add(-time.Minute)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.sessionManager().runtime.Connections().Reset(); err != nil {
			t.Logf("close the agy processes: %v", err)
		}
		index, err := sql.Open("sqlite", "file:"+filepath.Join(appData, "conversation_summaries.db")+"?_pragma=busy_timeout(10000)")
		if err != nil {
			t.Errorf("open agy's conversation index: %v", err)
			return
		}
		defer func() { _ = index.Close() }()
		var ids []string
		collect := func(query string, args ...any) {
			rows, err := index.Query(query, args...)
			if err != nil {
				t.Errorf("list the smoke's agy conversations: %v", err)
				return
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err == nil && id != "" {
					ids = append(ids, id)
				}
			}
		}
		for _, needle := range needles {
			collect(`SELECT conversation_id FROM conversation_summaries WHERE workspace_uris LIKE ?`, "%"+needle+"%")
		}
		if appProbes {
			// agy records no time for an empty conversation; its database's
			// time tells the probes' from older ones.
			before := len(ids)
			homeOnly, _ := json.Marshal([]string{"file://" + home})
			collect(`SELECT conversation_id FROM conversation_summaries WHERE workspace_uris = ? AND step_count = 0`, string(homeOnly))
			probes := ids[before:]
			ids = ids[:before]
			for _, id := range probes {
				if info, err := os.Stat(filepath.Join(appData, "conversations", id+".db")); err == nil && info.ModTime().After(since) {
					ids = append(ids, id)
				}
			}
		}
		for _, id := range ids {
			for _, path := range []string{
				filepath.Join(appData, "conversations", id+".db"), filepath.Join(appData, "conversations", id+".db-wal"),
				filepath.Join(appData, "conversations", id+".db-shm"), filepath.Join(appData, "annotations", id+".pbtxt"),
				filepath.Join(appData, "implicit", id+".pb"),
			} {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("delete %s: %v", path, err)
				}
			}
			if err := os.RemoveAll(filepath.Join(appData, "brain", id)); err != nil {
				t.Errorf("delete the artifacts of %s: %v", id, err)
			}
			for _, table := range []string{"conversation_summaries", "conversation_parents", "conversations_fts"} {
				if _, err := index.Exec(`DELETE FROM `+table+` WHERE conversation_id = ?`, id); err != nil {
					t.Errorf("delete %s from agy's %s: %v", id, table, err)
				}
			}
		}
		t.Logf("deleted %d agy conversation(s) the smoke made", len(ids))
	})
}
