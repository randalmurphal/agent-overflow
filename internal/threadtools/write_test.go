package threadtools

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/agenthome"
)

func spawnApp() *fakeApp {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: "caller-thread", Title: "Caller", Provider: "claude", Model: "opus-5"})
	app.ack = RequestAck{RequestState: RequestState{Token: "tok-1", ThreadID: localThreadID, Title: "New work", State: StateRunning, Revision: 1}, Outcome: OutcomeBackgrounded}
	return app
}

// TestSpawnPassesThePromptAndSettingsThrough and answers with the token
// and what to do with it.
func TestSpawnPassesThePromptAndSettingsThrough(t *testing.T) {
	app := spawnApp()
	result := call(t, New(app), localCaller(), "thread_spawn", `{"prompt":"port the parser","title":"Port","project_id":"4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51","provider":"codex","model":"gpt-5","effort":"high","mode":"plan","runtime_mode":"read-only","worktree":"port","base":"release/2.4","base_local":true,"group":"Port sweep","wait_seconds":120,"notify":true}`)

	if len(app.spawns) != 1 {
		t.Fatalf("spawns = %v", app.spawns)
	}
	spawn := app.spawns[0]
	if spawn.Prompt != "port the parser" || spawn.Title != "Port" || spawn.ProjectID != "4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51" {
		t.Fatalf("spawn = %+v", spawn)
	}
	if spawn.Provider != "codex" || spawn.Model != "gpt-5" || spawn.Effort != "high" || spawn.Mode != "plan" || spawn.RuntimeMode != "read-only" {
		t.Fatalf("settings did not reach the app: %+v", spawn)
	}
	if spawn.WorktreeBranch != "port" || spawn.Group != "Port sweep" || spawn.WaitSeconds != 120 || !spawn.Notify {
		t.Fatalf("spawn = %+v", spawn)
	}
	if spawn.WorktreeBase != "release/2.4" || !spawn.WorktreeBaseLocal {
		t.Fatalf("worktree base did not reach the app: %+v", spawn)
	}
	if result["token"] != "tok-1" || result["kind"] != "spawn" || result["outcome"] != OutcomeBackgrounded {
		t.Fatalf("result = %v", result)
	}
	if note, _ := result["note"].(string); !strings.Contains(note, "arrive in this thread as a message") {
		t.Errorf("note = %q", note)
	}
}

// TestSpawnPassesATagThrough: a tag spelled refs/tags/<name>, as worktree
// or base, reaches the app as written, which resolves it; the guide says
// what a tag name does.
func TestSpawnPassesATagThrough(t *testing.T) {
	app := spawnApp()
	call(t, New(app), localCaller(), "thread_spawn", `{"prompt":"look","project_id":"4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51","worktree":"refs/tags/v1.0"}`)
	call(t, New(app), localCaller(), "thread_spawn", `{"prompt":"fix","project_id":"4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51","worktree":"hotfix","base":"refs/tags/v1.0"}`)
	if len(app.spawns) != 2 {
		t.Fatalf("spawns = %v", app.spawns)
	}
	if got := app.spawns[0].WorktreeBranch; got != "refs/tags/v1.0" {
		t.Errorf("worktree = %q, want the tag as written", got)
	}
	if got := app.spawns[1]; got.WorktreeBranch != "hotfix" || got.WorktreeBase != "refs/tags/v1.0" {
		t.Errorf("spawn = %+v, want base as written", got)
	}
}

// TestSpawnValidatesEverythingItCan, so a bad call costs one refusal and
// never a half-started thread.
func TestSpawnValidatesEverythingItCan(t *testing.T) {
	server := New(spawnApp())
	for name, args := range map[string]string{
		"blank prompt":          `{"prompt":"   "}`,
		"missing prompt":        `{"title":"x"}`,
		"bad mode":              `{"prompt":"go","mode":"planning"}`,
		"bad runtime mode":      `{"prompt":"go","runtime_mode":"yolo"}`,
		"workspace and tree":    `{"prompt":"go","workspace_path":"/src/x","worktree":"feature"}`,
		"worktree not a string": `{"prompt":"go","worktree":true}`,
		"base without worktree": `{"prompt":"go","base":"main"}`,
		"base_local alone":      `{"prompt":"go","base_local":true}`,
		"wait too long":         `{"prompt":"go","wait_seconds":100000}`,
		"negative wait":         `{"prompt":"go","wait_seconds":-1}`,
		"long title":            `{"prompt":"go","title":"` + strings.Repeat("t", MaxTitleRunes+1) + `"}`,
		"unknown field":         `{"prompt":"go","nickname":"bob"}`,
	} {
		t.Run(name, func(t *testing.T) {
			callErr(t, server, localCaller(), "thread_spawn", args, CodeInvalidRequest)
		})
	}
}

// TestSpawnOnAnotherComputerNeedsAProjectAndTheRefusalListsThem: projects
// are registered per computer and cannot be inherited.
func TestSpawnOnAnotherComputerNeedsAProjectAndTheRefusalListsThem(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	p.remote.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	p.remote.catalog = catalogOf("studio")

	p.remote.catalog.Projects[0].Workspaces = append(p.remote.catalog.Projects[0].Workspaces,
		WorkspaceOption{Path: "/src/studio-wt/a", Branch: "a", Worktree: true},
		WorkspaceOption{Path: "/src/studio-wt/b", Branch: "b", Worktree: true})
	p.remote.catalog.Projects[0].WorktreeCount = new(2)
	message := callErr(t, p.server, localCaller(), "thread_spawn", `{"prompt":"go","computer_id":"studio"}`, CodeInvalidRequest)
	if !strings.Contains(message, "needs project_id") || !strings.Contains(message, "studio repo (p1) at /src/studio with 2 worktrees, listed by thread_options with its project_id") {
		t.Fatalf("the refusal does not list that computer's projects: %q", message)
	}
	// The roots are the paths a spawn wants; a project's worktrees can run
	// to dozens and are counted, not dumped.
	if strings.Contains(message, "/src/studio-wt") {
		t.Fatalf("the refusal dumps worktree paths: %q", message)
	}
	if len(p.remote.spawns) != 0 {
		t.Fatal("a refused spawn still reached the destination")
	}
	if len(p.remote.catalogs) != 1 || p.remote.catalogs[0] != (CatalogQuery{What: OptionsProjects}) {
		t.Fatalf("the refusal read %+v there, want the projects alone", p.remote.catalogs)
	}

	p.local.ack = RequestAck{RequestState: RequestState{Token: "tok-9", ComputerID: "studio", Computer: "Studio", State: StateRunning}, Outcome: OutcomeBackgrounded}
	result := call(t, p.server, localCaller(), "thread_spawn", `{"prompt":"go","computer_id":"studio","project_id":"4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51"}`)
	if p.local.spawns[0].ComputerID != "studio" {
		t.Fatalf("the destination was lost: %+v", p.local.spawns[0])
	}
	if result["computer_id"] != "studio" {
		t.Fatalf("result = %v", result)
	}
}

// TestSpawnFromAThreadRunsWhereThatThreadLives: a fork runs on its own
// computer, so naming a different one is a contradiction.
func TestSpawnFromAThreadRunsWhereThatThreadLives(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: "caller-thread", Provider: "claude"})
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Origin"})
	p.local.ack = RequestAck{RequestState: RequestState{Token: "tok-2", ComputerID: "studio", Computer: "Studio", State: StateRunning}, Outcome: OutcomeBackgrounded}

	call(t, p.server, localCaller(), "thread_spawn", `{"prompt":"continue","from_thread":"`+remoteThreadID+`"}`)
	spawn := p.local.spawns[0]
	if spawn.FromThread != remoteThreadID || spawn.FromThreadComputer != "studio" || spawn.ComputerID != "studio" {
		t.Fatalf("fork = %+v", spawn)
	}

	message := callErr(t, p.server, localCaller(), "thread_spawn", `{"prompt":"continue","from_thread":"`+remoteThreadID+`","computer_id":"laptop"}`, CodeInvalidRequest)
	if !strings.Contains(message, "a fork runs on its own computer") {
		t.Errorf("message = %q", message)
	}
}

// TestSendAndAskRefuseTheCallersOwnThread: a thread cannot send to
// itself, and the refusal names what to do instead.
func TestSendAndAskRefuseTheCallersOwnThread(t *testing.T) {
	app := spawnApp()
	server := New(app)
	message := callErr(t, server, localCaller(), "thread_send", `{"thread_id":"caller-thread","message":"hello"}`, CodeSelfSend)
	if !strings.Contains(message, "thread_remind") {
		t.Errorf("message = %q", message)
	}
	callErr(t, server, localCaller(), "thread_ask", `{"thread_id":"caller-thread","question":"who am i"}`, CodeSelfSend)
	if message := callErr(t, server, localCaller(), "thread_status", `{"thread_ids":["caller-thread"]}`, CodeSelfSend); !strings.Contains(message, "cannot read its own status") {
		t.Errorf("message = %q", message)
	}
	if len(app.sends)+len(app.asks) != 0 {
		t.Fatal("a self-send reached the app")
	}
}

// TestAskWaitsByDefaultAndSendDoesNot.
func TestAskWaitsByDefaultAndSendDoesNot(t *testing.T) {
	app := spawnApp()
	app.addThread(Thread{ID: localThreadID, Title: "Worker"})
	server := New(app)

	call(t, server, localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"go"}`)
	if app.sends[0].WaitSeconds != 0 {
		t.Errorf("send wait = %d, want 0", app.sends[0].WaitSeconds)
	}
	call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"status?"}`)
	if app.asks[0].WaitSeconds != DefaultAskWaitSeconds {
		t.Errorf("ask wait = %d, want %d", app.asks[0].WaitSeconds, DefaultAskWaitSeconds)
	}
	call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"status?","wait_seconds":0}`)
	if app.asks[1].WaitSeconds != 0 {
		t.Errorf("an explicit zero wait was overridden: %d", app.asks[1].WaitSeconds)
	}
	callErr(t, server, localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"go","wait_seconds":901}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"  "}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`"}`, CodeInvalidRequest)
}

// TestAckNotesMatchTheOutcome, because the note is the recovery hint.
func TestAckNotesMatchTheOutcome(t *testing.T) {
	app := spawnApp()
	app.addThread(Thread{ID: localThreadID, Title: "Worker"})
	server := New(app)

	app.ack = RequestAck{RequestState: RequestState{Token: "t1", AnswerKind: AnswerReply, Answer: "done", State: RequestReplied}, Outcome: OutcomeSettled}
	settled := call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"q"}`)
	if note := settled["note"].(string); !strings.Contains(note, "no message will arrive") {
		t.Errorf("settled note = %q", note)
	}

	app.ack = RequestAck{RequestState: RequestState{Token: "t2", AnswerKind: AnswerFinal, Answer: "I started", State: RequestReplied}, Outcome: OutcomeSettled}
	final := call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"q"}`)
	if note := final["note"].(string); !strings.Contains(note, "without calling thread_reply") {
		t.Errorf("final note = %q", note)
	}

	app.ack = RequestAck{RequestState: RequestState{Token: "t3", State: RequestRunning}, Outcome: OutcomeBlocked}
	blocked := call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"q"}`)
	if note := blocked["note"].(string); !strings.Contains(note, "waiting on the user") {
		t.Errorf("blocked note = %q", note)
	}

	app.ack = RequestAck{RequestState: RequestState{Token: "t4", State: RequestUnconfirmed}, Outcome: OutcomeUnconfirmed}
	unconfirmed := call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"q"}`)
	if note := unconfirmed["note"].(string); !strings.Contains(note, "Do NOT start it again") {
		t.Errorf("unconfirmed note = %q", note)
	}
}

// TestReplyNeedsATokenAndText and says what happened to it.
func TestReplyNeedsATokenAndText(t *testing.T) {
	app := newFakeApp("Laptop")
	app.replyAck = ReplyAck{Token: "tok-1", Accepted: true, State: RequestReplied, Revision: 3, SourceThreadID: remoteThreadID, SourceComputer: "Studio"}
	server := New(app)

	result := call(t, server, localCaller(), "thread_reply", `{"token":"tok-1","text":"the parser is done"}`)
	if app.replies[0].Token != "tok-1" || app.replies[0].Text != "the parser is done" {
		t.Fatalf("reply = %+v", app.replies[0])
	}
	if result["accepted"] != true || result["source_thread_id"] != remoteThreadID {
		t.Fatalf("result = %v", result)
	}
	if note := result["note"].(string); !strings.Contains(note, "even if its computer is unreachable") {
		t.Errorf("note = %q", note)
	}

	app.replyAck = ReplyAck{Token: "tok-1", Accepted: false, State: RequestReplied}
	repeat := call(t, server, localCaller(), "thread_reply", `{"token":"tok-1","text":"the parser is done"}`)
	if note := repeat["note"].(string); !strings.Contains(note, "already answered") {
		t.Errorf("note = %q", note)
	}

	app.replyAck = ReplyAck{Token: "tok-1", Accepted: true, Late: true}
	late := call(t, server, localCaller(), "thread_reply", `{"token":"tok-1","text":"one more thing"}`)
	if note := late["note"].(string); !strings.Contains(note, "follow-up") {
		t.Errorf("note = %q", note)
	}

	callErr(t, server, localCaller(), "thread_reply", `{"text":"hello"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_reply", `{"token":"tok-1","text":"  "}`, CodeInvalidRequest)
}

// TestStatusTakesTokensOrThreadIdsButNotBoth, and at most eight.
func TestStatusTakesTokensOrThreadIdsButNotBoth(t *testing.T) {
	app := newFakeApp("Laptop")
	server := New(app)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["a"],"thread_ids":["`+localThreadID+`"]}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["a","b","c","d","e","f","g","h","i"]}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["a","a"]}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["  "]}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["a"],"wait_seconds":30}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["a"],"after_revision":3}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"tokens":["a","b"],"to_file":true}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_status", `{"to_file":true}`, CodeInvalidRequest)

	app.addThread(Thread{ID: localThreadID, Title: "One"})
	app.addThread(Thread{ID: twinThreadID, Title: "Two"})
	callErr(t, server, localCaller(), "thread_status", `{"thread_ids":["`+localThreadID+`","`+localThreadID+`"]}`, CodeInvalidRequest)
}

// TestStatusNotifyTakesExactlyOneTokenAndNothingElse: notify arms one open
// request's delivery, so a call naming no token, several, threads, a file
// or a page is refused before the app is asked anything.
func TestStatusNotifyTakesExactlyOneTokenAndNothingElse(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: localThreadID, Title: "One"})
	server := New(app)
	for name, args := range map[string]string{
		"two tokens": `{"tokens":["a","b"],"notify":true}`,
		"thread ids": `{"thread_ids":["` + localThreadID + `"],"notify":true}`,
		"to_file":    `{"tokens":["a"],"to_file":true,"notify":true}`,
		"cursor":     `{"tokens":["a"],"cursor":"abc","notify":true}`,
		"listing":    `{"notify":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			message := callErr(t, server, localCaller(), "thread_status", args, CodeInvalidRequest)
			if !strings.Contains(message, "notify arms delivery for one open request") {
				t.Errorf("message = %q", message)
			}
		})
	}
	if len(app.states)+len(app.lists) != 0 {
		t.Fatalf("a refused notify reached the app: states %+v, lists %+v", app.states, app.lists)
	}
}

// TestStatusNotifySaysWhatItDid: notify on one token reaches the app, and
// the note says whether delivery is now armed or the request had already
// settled. A read without notify carries neither note.
func TestStatusNotifySaysWhatItDid(t *testing.T) {
	const armedNote = "Delivery is armed: the outcome arrives in this thread as a message when the request settles. You do not need to poll."
	const settledNote = "That request had already settled, so its answer is here and notify changed nothing."
	app := newFakeApp("Laptop")
	server := New(app)

	app.status = StatusReport{Requests: []RequestState{{Token: "tok-1", Kind: "spawn", State: RequestRunning}}}
	armed := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"],"notify":true}`)
	if len(app.states) != 1 || !app.states[0].Notify || !slices.Equal(app.states[0].Tokens, []string{"tok-1"}) {
		t.Fatalf("status call = %+v, want notify on tok-1", app.states)
	}
	if note, _ := armed["note"].(string); note != armedNote {
		t.Errorf("open request note = %q, want %q", note, armedNote)
	}

	app.status = StatusReport{Requests: []RequestState{{Token: "tok-1", Kind: "spawn", State: RequestFinished, Answer: "done"}}}
	settled := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"],"notify":true}`)
	if note, _ := settled["note"].(string); note != settledNote {
		t.Errorf("settled request note = %q, want %q", note, settledNote)
	}

	plain := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"]}`)
	if app.states[2].Notify {
		t.Fatalf("a read without notify asked for it: %+v", app.states[2])
	}
	if note, _ := plain["note"].(string); strings.Contains(note, "notify") || strings.Contains(note, "Delivery is armed") {
		t.Errorf("a read without notify carried a notify note: %q", note)
	}
}

// TestStatusToFileSaysWhenTheAnswersMessageIsQueued: a file written while a
// message carrying the same answer is on its way says so, as a read does,
// and the reply carries the file, not the row.
func TestStatusToFileSaysWhenTheAnswersMessageIsQueued(t *testing.T) {
	app := newFakeApp("Laptop")
	app.export = ExportFile{Path: "/data/answers/tok-1.txt", Size: 12}
	server := New(app)

	app.status = StatusReport{Requests: []RequestState{{Token: "tok-1", Kind: "spawn", State: RequestFinished, Answer: "done", WakeQueued: true}}}
	queued := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"],"to_file":true}`)
	if note, _ := queued["note"].(string); !strings.Contains(note, wakeQueuedNote) {
		t.Errorf("note = %q, want it to say the message is queued", note)
	}
	if queued["requests"] != nil || queued["file"] == nil {
		t.Errorf("reply = %v, want the file and no rows", queued)
	}

	app.status = StatusReport{Requests: []RequestState{{Token: "tok-1", Kind: "spawn", State: RequestFinished, Answer: "done"}}}
	plain := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"],"to_file":true}`)
	if note, _ := plain["note"].(string); strings.Contains(note, wakeQueuedNote) {
		t.Errorf("note = %q, want no queued notice without a queued message", note)
	}
}

// TestStatusWithNoArgumentsListsTheCallersRequests, so a lost token is
// never a dead end.
func TestStatusWithNoArgumentsListsTheCallersRequests(t *testing.T) {
	app := newFakeApp("Laptop")
	app.listing = RequestListing{Requests: []RequestState{{Token: "tok-1", Kind: "ask", State: RequestRunning}}, More: true}
	server := New(app)

	result := call(t, server, localCaller(), "thread_status", `{}`)
	if len(rows(t, result["requests"])) != 1 || result["cursor"] == nil {
		t.Fatalf("result = %v", result)
	}
	if note := result["note"].(string); !strings.Contains(note, "never have to remember a token") {
		t.Errorf("note = %q", note)
	}
	next := call(t, server, localCaller(), "thread_status", mustJSON(t, map[string]any{"cursor": result["cursor"]}))
	if app.lists[1].Offset != 1 {
		t.Fatalf("the second page asked for offset %d", app.lists[1].Offset)
	}
	_ = next
}

// TestStatusClipsALongAnswerAndOffersTheRestOfIt.
func TestStatusClipsALongAnswerAndOffersTheRestOfIt(t *testing.T) {
	app := newFakeApp("Laptop")
	app.status = StatusReport{Requests: []RequestState{{Token: "tok-1", Kind: "ask", State: RequestReplied, Answer: strings.Repeat("a", 40_000)}}}
	server := New(app)

	result := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"],"max_bytes":2048}`)
	answer := field(t, rows(t, result["requests"])[0], "answer").(string)
	if len(answer) > 2048 {
		t.Fatalf("answer is %d bytes, over the budget", len(answer))
	}
	if result["more"] != true || result["cursor"] == nil {
		t.Fatalf("a clipped answer must offer the rest: %v", result)
	}
	if note := result["note"].(string); !strings.Contains(note, "to_file") {
		t.Errorf("note = %q", note)
	}

	// The cursor continues the same answer where the page stopped.
	second := call(t, server, localCaller(), "thread_status", mustJSON(t, map[string]any{"tokens": []string{"tok-1"}, "max_bytes": 2048, "cursor": result["cursor"]}))
	if got := field(t, rows(t, second["requests"])[0], "answer").(string); len(got) == 0 || len(got) > 2048 {
		t.Fatalf("the second page carried %d bytes", len(got))
	}

	app.export = ExportFile{Path: "/data/answers/tok-1.txt", Size: 40_000}
	file := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-1"],"to_file":true}`)
	if field(t, file["file"], "path") != "/data/answers/tok-1.txt" {
		t.Fatalf("file = %v", file["file"])
	}

	// An answer that fitted whole is never offered a continuation.
	app.status = StatusReport{Requests: []RequestState{{Token: "tok-2", Kind: "ask", State: RequestReplied, Answer: "short"}}}
	whole := call(t, server, localCaller(), "thread_status", `{"tokens":["tok-2"]}`)
	if whole["cursor"] != nil || whole["more"] != nil {
		t.Fatalf("a complete answer was offered a continuation: %v", whole)
	}
}

// TestStatusOnThreadsDerivesRestingFromTheState, so a row cannot report a
// state and a restedness that disagree.
func TestStatusOnThreadsDerivesRestingFromTheState(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: localThreadID, Title: "Worker"})
	app.status = StatusReport{Threads: []ThreadState{{ThreadID: localThreadID, State: StateRunning, Resting: true}}}

	result := call(t, New(app), localCaller(), "thread_status", `{"thread_ids":["`+localThreadID+`"]}`)
	row := rows(t, result["threads"])[0].(map[string]any)
	if row["resting"] != false {
		t.Fatalf("a running thread was reported as resting: %v", row)
	}
	if len(app.states) != 1 || !slices.Equal(app.states[0].ThreadIDs, []string{localThreadID}) {
		t.Fatalf("status call = %+v", app.states)
	}
}

// TestCancelTakesExactlyOneSelector.
func TestCancelTakesExactlyOneSelector(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: localThreadID, Title: "Worker"})
	app.addThread(Thread{ID: "caller-thread", Title: "Caller"})
	app.cancelled = CancelReport{Token: "tok-1", State: RequestCancelled, Effect: "turn_interrupted"}
	server := New(app)

	callErr(t, server, localCaller(), "thread_cancel", `{}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_cancel", `{"token":"tok-1","thread_id":"`+localThreadID+`"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_cancel", `{"thread_id":"caller-thread"}`, CodeInvalidRequest)

	result := call(t, server, localCaller(), "thread_cancel", `{"token":"tok-1"}`)
	if app.cancels[0].Token != "tok-1" || app.cancels[0].ThreadID != "" {
		t.Fatalf("cancel = %+v", app.cancels[0])
	}
	if result["effect"] != "turn_interrupted" {
		t.Fatalf("result = %v", result)
	}
	if note := result["note"].(string); !strings.Contains(note, "did not undo anything") {
		t.Errorf("note = %q", note)
	}

	call(t, server, localCaller(), "thread_cancel", `{"thread_id":"`+localThreadID+`"}`)
	if app.cancels[1].ThreadID != localThreadID {
		t.Fatalf("cancel = %+v", app.cancels[1])
	}
}

// TestRemindTakesExactlyOneClockAndResolvesItAgainstNow.
func TestRemindTakesExactlyOneClockAndResolvesItAgainstNow(t *testing.T) {
	app := newFakeApp("Laptop")
	app.ack = RequestAck{RequestState: RequestState{Token: "tok-r", Kind: "remind", State: RequestAccepted}, Outcome: OutcomeBackgrounded}
	server := New(app)
	fixed := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	server.now = func() time.Time { return fixed }

	result := call(t, server, localCaller(), "thread_remind", `{"after_seconds":600,"note":"check the deploy"}`)
	if app.rem[0].DueAtUnixMs != fixed.Add(10*time.Minute).UnixMilli() || app.rem[0].Note != "check the deploy" {
		t.Fatalf("remind = %+v", app.rem[0])
	}
	if note := result["note"].(string); !strings.Contains(note, "2026-09-19T12:10:00Z") ||
		!strings.Contains(note, "in 10m0s") ||
		!strings.Contains(note, "server now 2026-09-19T12:00:00Z") ||
		!strings.Contains(note, "thread_cancel token tok-r") {
		t.Errorf("note = %q", note)
	}
	if next, _ := result["next_fire"].(string); next != "2026-09-19T12:10:00Z" {
		t.Errorf("next_fire = %q, want the due time", next)
	}

	call(t, server, localCaller(), "thread_remind", `{"at":"2026-09-20T09:00:00Z","note":"standup"}`)
	if app.rem[1].DueAtUnixMs != time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("at did not parse: %d", app.rem[1].DueAtUnixMs)
	}

	call(t, server, localCaller(), "thread_remind", `{"after_seconds":60,"note":"`+strings.Repeat("n", 4000)+`"}`)
	if len(app.rem) != 3 || len(app.rem[2].Note) != 4000 {
		t.Fatalf("4000-char reminder note was not accepted: %+v", app.rem)
	}

	callErr(t, server, localCaller(), "thread_remind", `{"note":"soon"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_remind", `{"after_seconds":60,"at":"2026-09-20T09:00:00Z","note":"soon"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_remind", `{"after_seconds":60}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_remind", `{"at":"tomorrow","note":"soon"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_remind", `{"after_seconds":60,"note":"`+strings.Repeat("n", MaxNoteRunes+1)+`"}`, CodeInvalidRequest)
}

// TestUpdateValidatesThePatchOnceBeforeTouchingAnything.
func TestUpdateValidatesThePatchOnceBeforeTouchingAnything(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: localThreadID, Title: "One"})
	server := New(app)

	callErr(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"]}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"title":"   "}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"pin":"middle"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_update", `{"thread_ids":[],"archived":true}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"group":"  "}`, CodeInvalidRequest)
	if len(app.updates) != 0 {
		t.Fatal("a refused patch reached the app")
	}

	call(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"title":"  Renamed  ","archived":false}`)
	patch := app.updates[0]
	if patch.Title == nil || *patch.Title != "Renamed" || patch.Archived == nil || *patch.Archived {
		t.Fatalf("patch = %+v", patch)
	}

	// A group and a pin together reach the app as one patch: the group
	// move applies first and the pin lands inside the group.
	call(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"group":"Release","pin":"back"}`)
	both := app.updates[1]
	if both.Group == nil || *both.Group != "Release" || both.Pin == nil || *both.Pin != PinBack {
		t.Fatalf("group and pin patch = %+v", both)
	}
}

// TestUpdateTellsAnExplicitNullGroupFromAnAbsentOne: null ungroups,
// absent leaves the group alone.
func TestUpdateTellsAnExplicitNullGroupFromAnAbsentOne(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: localThreadID, Title: "One"})
	server := New(app)

	call(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"group":null}`)
	if group := app.updates[0].Group; group == nil || *group != "" {
		t.Fatalf("null group = %v, want the empty ungroup marker", group)
	}
	call(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"group":"Release"}`)
	if group := app.updates[1].Group; group == nil || *group != "Release" {
		t.Fatalf("group = %v", group)
	}
	call(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"archived":true}`)
	if app.updates[2].Group != nil {
		t.Fatalf("an absent group became %v", app.updates[2].Group)
	}
}

// TestUpdateRefusesPerIdAndStillAppliesTheRest.
func TestUpdateRefusesPerIdAndStillAppliesTheRest(t *testing.T) {
	app := newFakeApp("Laptop")
	app.addThread(Thread{ID: localThreadID, Title: "One"})
	app.addThread(Thread{ID: "caller-thread", Title: "Caller"})
	server := New(app)

	result := call(t, server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`","caller-thread","99999999-9999-4999-8999-999999999999"],"archived":true}`)
	list := rows(t, result["results"])
	if len(list) != 3 {
		t.Fatalf("results = %v", result["results"])
	}
	if field(t, list[0], "updated") != true {
		t.Errorf("the valid thread was not updated: %v", list[0])
	}
	if field(t, list[1], "error_code") != CodeIsCaller {
		t.Errorf("a thread archiving itself was allowed: %v", list[1])
	}
	if field(t, list[2], "error_code") != CodeNotFound {
		t.Errorf("an unknown id = %v", list[2])
	}
	if note, _ := result["note"].(string); !strings.Contains(note, "left untouched") {
		t.Errorf("note = %q", note)
	}
	if ids := app.updates[0].ThreadIDs; len(ids) != 1 || ids[0] != localThreadID {
		t.Fatalf("the app was given %v, want only the thread that passed", ids)
	}
}

// TestUpdateGroupsIdsByTheComputerThatHoldsThem, so one unreachable
// computer fails only its own ids.
func TestUpdateGroupsIdsByTheComputerThatHoldsThem(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: localThreadID, Title: "Local"})
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})

	result := call(t, p.server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"],"pin":"front"}`)
	list := rows(t, result["results"])
	if len(list) != 2 || field(t, list[0], "updated") != true || field(t, list[1], "updated") != true {
		t.Fatalf("results = %v", result["results"])
	}
	if field(t, list[1], "computer_id") != "studio" {
		t.Fatalf("a remote row is not stamped: %v", list[1])
	}
	if len(p.local.updates) != 1 || len(p.remote.updates) != 1 {
		t.Fatalf("calls: local %d, remote %d", len(p.local.updates), len(p.remote.updates))
	}
	if ids := p.remote.updates[0].ThreadIDs; len(ids) != 1 || ids[0] != remoteThreadID {
		t.Fatalf("the destination received %v", ids)
	}
	if pin := p.remote.updates[0].Pin; pin == nil || *pin != PinFront {
		t.Fatalf("the patch did not survive forwarding: %v", pin)
	}
	if len(p.peer.invokes) != 1 || p.peer.invokes[0] != "thread_update" {
		t.Fatalf("invokes = %v", p.peer.invokes)
	}
}

// TestUpdateReportsWorkersAnArchiveLeftOpen on this computer and on
// another: the owner's row is updated and names each worker and why.
func TestUpdateReportsWorkersAnArchiveLeftOpen(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: localThreadID, Title: "Local"})
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
	left := []WorkerNotArchived{{ThreadID: "worker", Error: "That change could not be applied on this computer, and nothing was changed."}}
	p.local.updated = []ThreadUpdateResult{{ThreadID: localThreadID, Updated: true, WorkersNotArchived: left}}
	cleanup := "The thread was archived, but its browser pages could not all be closed."
	p.remote.updated = []ThreadUpdateResult{{ThreadID: remoteThreadID, Updated: true, WorkersNotArchived: left, Error: cleanup, ErrorCode: CodeCleanupFailed}}

	result := call(t, p.server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"],"archived":true}`)
	list := rows(t, result["results"])
	if len(list) != 2 {
		t.Fatalf("results = %v", result["results"])
	}
	for _, row := range list {
		workers, _ := row.(map[string]any)["workers_not_archived"].([]any)
		if field(t, row, "updated") != true || len(workers) != 1 || field(t, workers[0], "thread_id") != "worker" {
			t.Errorf("row = %v, want updated and naming the worker", row)
		}
	}
	if field(t, list[1], "error") != cleanup || field(t, list[1], "error_code") != CodeCleanupFailed {
		t.Errorf("the forwarded cleanup error was dropped: %v", list[1])
	}
	if note, _ := result["note"].(string); !strings.Contains(note, "workers_not_archived") || strings.Contains(note, "left untouched") || !strings.Contains(note, "tell the user") {
		t.Errorf("note = %q", note)
	}
}

// TestUpdateSaysAPendingWorkerElsewhereIsSentAgain: a worker on another
// computer that has not taken the archive yet is named pending with its
// computer, and the note says the archive is sent again, not to retry it.
func TestUpdateSaysAPendingWorkerElsewhereIsSentAgain(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: localThreadID, Title: "Local"})
	pending := []WorkerNotArchived{{ThreadID: "worker", Error: "Desk did not answer in time", Computer: "Desk", Pending: true}}
	p.local.updated = []ThreadUpdateResult{{ThreadID: localThreadID, Updated: true, WorkersNotArchived: pending}}

	result := call(t, p.server, localCaller(), "thread_update", `{"thread_ids":["`+localThreadID+`"],"archived":true}`)
	list := rows(t, result["results"])
	workers, _ := list[0].(map[string]any)["workers_not_archived"].([]any)
	if len(workers) != 1 || field(t, workers[0], "pending") != true || field(t, workers[0], "computer") != "Desk" {
		t.Fatalf("row = %v, want the worker pending on Desk", list[0])
	}
	note, _ := result["note"].(string)
	if !strings.Contains(note, "sent again until") || strings.Contains(note, "Archive them again") {
		t.Errorf("note = %q", note)
	}
}

// TestGroupNamesOneGroupAndDoesOneThingToIt.
func TestGroupNamesOneGroupAndDoesOneThingToIt(t *testing.T) {
	app := newFakeApp("Laptop")
	app.groupRes = GroupReport{GroupID: "g1", Group: "Release", Action: "renamed"}
	server := New(app)

	callErr(t, server, localCaller(), "thread_group", `{"rename":"Later"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_group", `{"group":"Release","group_id":"g1","rename":"Later"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_group", `{"group_id":"g1"}`, CodeInvalidRequest)
	callErr(t, server, localCaller(), "thread_group", `{"group_id":"g1","rename":"Later","delete":true}`, CodeInvalidRequest)
	// A group is not pinned: the schema offers no pin, and the argument
	// is refused as unknown.
	if message := callErr(t, server, localCaller(), "thread_group", `{"group_id":"g1","pin":"front"}`, CodeInvalidRequest); !strings.Contains(message, "Unknown argument") {
		t.Errorf("pin on thread_group = %q, want an unknown-argument refusal", message)
	}
	if len(app.gcalls) != 0 {
		t.Fatal("a refused group call reached the app")
	}

	result := call(t, server, localCaller(), "thread_group", `{"group_id":"g1","rename":"Later"}`)
	if app.gcalls[0].GroupID != "g1" || app.gcalls[0].Rename != "Later" {
		t.Fatalf("group call = %+v", app.gcalls[0])
	}
	if result["action"] != "renamed" || result["group"] != "Release" {
		t.Fatalf("result = %v", result)
	}

	app.groupRes = GroupReport{GroupID: "g1", Group: "Release", Action: "deleted", Ungrouped: 4}
	deleted := call(t, server, localCaller(), "thread_group", `{"group":"Release","project_id":"4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51","delete":true}`)
	if note := deleted["note"].(string); !strings.Contains(note, "ungrouped, not deleted") {
		t.Errorf("note = %q", note)
	}
	if deleted["ungrouped"] != float64(4) {
		t.Errorf("ungrouped = %v", deleted["ungrouped"])
	}
}

// TestGroupOnAnotherComputerRunsThere.
func TestGroupOnAnotherComputerRunsThere(t *testing.T) {
	p := newPair(t)
	p.remote.groupRes = GroupReport{GroupID: "g9", Group: "Later", Action: "renamed"}

	result := call(t, p.server, localCaller(), "thread_group", `{"group_id":"g9","rename":"Later","computer_id":"studio"}`)
	if len(p.remote.gcalls) != 1 || p.remote.gcalls[0].Rename != "Later" {
		t.Fatalf("the destination received %+v", p.remote.gcalls)
	}
	if result["computer_id"] != "studio" || result["computer"] != "Studio" {
		t.Fatalf("result = %v", result)
	}
}

// TestLocalDestinationIsEmptyWhileComputersArePaired: in the paired shape
// every resolved row carries the computer that owns it, this one included.
// A send, ask or cancel against a thread on the caller's own computer must
// still reach the App with no destination, because a computer is not paired
// with itself and asking for a peer by its own id names nothing.
func TestLocalDestinationIsEmptyWhileComputersArePaired(t *testing.T) {
	p := newPair(t)
	p.local.addThread(Thread{ID: "caller-thread", Title: "Caller", Provider: "claude"})
	p.local.addThread(Thread{ID: localThreadID, Title: "Worker"})
	p.local.ack = RequestAck{RequestState: RequestState{Token: "tok-1", ThreadID: localThreadID, State: StateRunning}, Outcome: OutcomeBackgrounded}
	p.local.cancelled = CancelReport{Token: "tok-1", ThreadID: localThreadID, State: RequestCancelled, Effect: "turn_interrupted"}

	target, err := p.session().resolve(context.Background(), localThreadID, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !target.Local || target.ComputerID != "laptop" {
		t.Fatalf("target = %+v, want the local thread stamped with this computer", target)
	}
	if destination := target.Destination(); destination != "" {
		t.Fatalf("destination = %q, want none for a thread on this computer", destination)
	}

	call(t, p.server, localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"go"}`)
	if len(p.local.sends) != 1 || p.local.sends[0].ComputerID != "" {
		t.Fatalf("send = %+v, want no destination", p.local.sends)
	}
	call(t, p.server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"status?"}`)
	if len(p.local.asks) != 1 || p.local.asks[0].ComputerID != "" {
		t.Fatalf("ask = %+v, want no destination", p.local.asks)
	}
	call(t, p.server, localCaller(), "thread_cancel", `{"thread_id":"`+localThreadID+`"}`)
	if len(p.local.cancels) != 1 || p.local.cancels[0].ComputerID != "" {
		t.Fatalf("cancel = %+v, want no destination", p.local.cancels)
	}

	// A fork of a local thread runs here too, however the row names this
	// computer.
	call(t, p.server, localCaller(), "thread_spawn", `{"prompt":"continue","from_thread":"`+localThreadID+`"}`)
	if len(p.local.spawns) != 1 || p.local.spawns[0].ComputerID != "" {
		t.Fatalf("spawn = %+v, want no destination", p.local.spawns)
	}

	// The destination of a thread on the paired computer is unchanged.
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
	call(t, p.server, localCaller(), "thread_send", `{"thread_id":"`+remoteThreadID+`","message":"go"}`)
	if len(p.local.sends) != 2 || p.local.sends[1].ComputerID != "studio" {
		t.Fatalf("remote send = %+v, want the paired computer", p.local.sends)
	}
}

// TestStatusListingClipsItsAnswersToo. A listing carries thirty rows, so
// an unclipped answer on one of them would spend the whole reply and the
// other twenty-nine would never be read.
func TestStatusListingClipsItsAnswersToo(t *testing.T) {
	app := newFakeApp("Laptop")
	rowsIn := make([]RequestState, 0, 4)
	for _, token := range []string{"tok-1", "tok-2", "tok-3", "tok-4"} {
		rowsIn = append(rowsIn, RequestState{Token: token, Kind: "ask", State: RequestReplied, Answer: strings.Repeat("a", 40_000)})
	}
	app.listing = RequestListing{Requests: rowsIn}

	result := call(t, New(app), localCaller(), "thread_status", `{"max_bytes":8192}`)
	listed := rows(t, result["requests"])
	if len(listed) != 4 {
		t.Fatalf("requests = %v", listed)
	}
	total := 0
	for _, row := range listed {
		answer := field(t, row, "answer").(string)
		if len(answer) > 8192 {
			t.Fatalf("one answer is %d bytes, over the whole budget", len(answer))
		}
		total += len(answer)
	}
	// Each row gets an equal share of the budget, with MinShowBytes as the
	// floor a row is always allowed.
	if want := 4 * max(8192/4, MinShowBytes); total > want {
		t.Fatalf("the listing carried %d bytes of answers, over the %d the shares allow", total, want)
	}
	note, _ := result["note"].(string)
	if !strings.Contains(note, "thread_status token tok-1") || !strings.Contains(note, "to_file") {
		t.Errorf("note = %q", note)
	}
}

// TestBackgroundedAckSaysWhetherAnythingWillWakeTheThread. The default
// branch of the note is read by an agent deciding whether to end its turn,
// so it may not promise a message that no notify will ever send.
func TestBackgroundedAckSaysWhetherAnythingWillWakeTheThread(t *testing.T) {
	server := New(spawnApp())

	armed := call(t, server, localCaller(), "thread_spawn", `{"prompt":"go","notify":true}`)
	if note := armed["note"].(string); note != "Still working. The answer will arrive in this thread as a message; you do not need to poll." {
		t.Errorf("notify note = %q", note)
	}

	unattended := call(t, server, localCaller(), "thread_spawn", `{"prompt":"go","notify":false}`)
	if note := unattended["note"].(string); note != "Still working. With no wait and no notify, this thread hears back only if that thread calls thread_reply; its last message is not delivered when its turn ends. To have the outcome delivered either way, call thread_status with token tok-1 and notify: true." {
		t.Errorf("unattended note = %q", note)
	}
}

// TestSpawnNotifiesUnlessTold: a spawn that says nothing about notify has its
// outcome delivered, one that says false does not, and the resolved value is
// what reaches the app, for a paired computer too. A send and an ask that say
// nothing stay off.
func TestSpawnNotifiesUnlessTold(t *testing.T) {
	const project = `"project_id":"4f1c2b9e-5d3a-4c7e-9b1a-2e6f8d0c3a51"`
	for _, where := range []string{"", `"computer_id":"studio",`} {
		p := newPair(t)
		p.local.addThread(Thread{ID: "caller-thread", Provider: "claude"})
		for _, tc := range []struct {
			args string
			want bool
		}{
			{``, true},
			{`,"notify":null`, true},
			{`,"notify":true`, true},
			{`,"notify":false`, false},
			{`,"wait_seconds":5`, true},
			{`,"wait_seconds":5,"notify":false`, false},
		} {
			call(t, p.server, localCaller(), "thread_spawn", `{"prompt":"go",`+where+project+tc.args+`}`)
			if got := p.local.spawns[len(p.local.spawns)-1].Notify; got != tc.want {
				t.Errorf("spawn {%s%s}: notify = %v, want %v", where, tc.args, got, tc.want)
			}
		}
	}

	app := spawnApp()
	app.addThread(Thread{ID: localThreadID, Title: "Other"})
	server := New(app)
	call(t, server, localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"hi"}`)
	call(t, server, localCaller(), "thread_ask", `{"thread_id":"`+localThreadID+`","question":"why?"}`)
	if app.sends[0].Notify || app.asks[0].Notify {
		t.Errorf("send notify = %v, ask notify = %v; want both off unless asked for", app.sends[0].Notify, app.asks[0].Notify)
	}
}

// TestSpawnRefusesAForkThatAlsoPicksACheckout: a fork runs in its source's
// workspace, so a placement argument would be silently ignored.
func TestSpawnRefusesAForkThatAlsoPicksACheckout(t *testing.T) {
	app := spawnApp()
	app.addThread(Thread{ID: localThreadID, Title: "Source"})
	server := New(app)
	for name, args := range map[string]string{
		"workspace_path": `{"prompt":"go","from_thread":"` + localThreadID + `","workspace_path":"/src/x"}`,
		"worktree":       `{"prompt":"go","from_thread":"` + localThreadID + `","worktree":"feature"}`,
		"base":           `{"prompt":"go","from_thread":"` + localThreadID + `","worktree":"feature","base":"main"}`,
		"base_local":     `{"prompt":"go","from_thread":"` + localThreadID + `","base_local":true}`,
	} {
		message := callErr(t, server, localCaller(), "thread_spawn", args, CodeInvalidRequest)
		if !strings.Contains(message, "a fork runs in its source's workspace") {
			t.Errorf("%s: message = %q", name, message)
		}
	}
	// from_thread on its own is still a fork, not a refusal.
	call(t, server, localCaller(), "thread_spawn", `{"prompt":"go","from_thread":"`+localThreadID+`"}`)
}

// TestHomeFilesReachTheAppTrimmed on a spawn and a send, and a bad list
// is refused before the app is called.
func TestHomeFilesReachTheAppTrimmed(t *testing.T) {
	app := spawnApp()
	call(t, New(app), localCaller(), "thread_spawn", `{"prompt":"go","home_files":[" verification.md ","memory/rule.md"]}`)
	if len(app.spawns) != 1 || strings.Join(app.spawns[0].HomeFiles, "|") != "verification.md|memory/rule.md" {
		t.Fatalf("spawns = %+v", app.spawns)
	}
	app.addThread(Thread{ID: localThreadID, Title: "Worker"})
	call(t, New(app), localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"go","home_files":["verification.md"]}`)
	if len(app.sends) != 1 || strings.Join(app.sends[0].HomeFiles, "|") != "verification.md" {
		t.Fatalf("sends = %+v", app.sends)
	}
	callErr(t, New(app), localCaller(), "thread_send", `{"thread_id":"`+localThreadID+`","message":"go","home_files":[""]}`, CodeInvalidRequest)
	server := New(spawnApp())
	many := `["` + strings.TrimSuffix(strings.Repeat(`a.md","`, agenthome.MaxHomeFiles+1), `","`) + `"]`
	for name, args := range map[string]string{
		"blank":      `{"prompt":"go","home_files":["  "]}`,
		"too many":   `{"prompt":"go","home_files":` + many + `}`,
		"not a list": `{"prompt":"go","home_files":"verification.md"}`,
	} {
		t.Run(name, func(t *testing.T) {
			callErr(t, server, localCaller(), "thread_spawn", args, CodeInvalidRequest)
		})
	}
}

// A request another computer reported nothing_to_stop for may have been left
// running or unread there, so its note claims neither that nothing was
// running nor an interruption. A local nothing_to_stop keeps its own words.
func TestCancelNoteOfARemoteRequestsNothingToStop(t *testing.T) {
	t.Parallel()
	remote := cancelNote(EffectNothing, true)
	if remote != "Nothing could be stopped for this request from here; its message may still be read by that thread." {
		t.Errorf("remote note = %q", remote)
	}
	if local := cancelNote(EffectNothing, false); !strings.Contains(local, "Nothing was running or queued") {
		t.Errorf("local note = %q", local)
	}
	if note := cancelNote(EffectInterrupted, true); !strings.Contains(note, "This interrupted the work") {
		t.Errorf("a remote interruption's note = %q, want it reported as one", note)
	}
}

// A cancel that left a turn alone says so, and never claims an interruption.
func TestCancelNoteOfAnEffectThatLeavesATurnAlone(t *testing.T) {
	t.Parallel()
	for effect, want := range map[string]string{
		EffectLeftRunning: "keeps working on its current turn",
		EffectLeftUnread:  "cancelled before the thread read it",
	} {
		note := cancelNote(effect, false)
		if !strings.Contains(note, want) || !strings.Contains(note, "interrupted") || strings.Contains(note, "This interrupted") {
			t.Errorf("cancelNote(%q) = %q, want it to say %q and that nothing was interrupted", effect, note, want)
		}
	}
}
