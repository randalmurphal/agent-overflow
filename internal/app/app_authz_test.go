package app

import (
	"context"
	"go/ast"
	"os"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/reporoot"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"

	"github.com/google/uuid"
)

// The argument-dependent rechecks (docs/specs/remote-access.md §16 phase 3).
//
// Each one has three cases and they are the contract: a session holding the
// scope is ADMITTED, a session without it is REFUSED with the typed code,
// and a call with no session behind it — every in-process caller and every
// launch-credential connection — passes untouched.

// threadInMode mints a thread already running in mode, which is what the
// drive paths resolve their effective mode from.
func threadInMode(t *testing.T, app *App, mode provider.RuntimeMode) store.Thread {
	t.Helper()
	thread, err := createTestThread(t, app, "claude", t.TempDir(), "claude-sonnet-4-6", "")
	if err != nil {
		t.Fatalf("createTestThread: %v", err)
	}
	updated, err := app.UpdateThreadRuntimeMode(context.Background(), thread.ID, string(mode))
	if err != nil {
		t.Fatalf("UpdateThreadRuntimeMode(%s): %v", mode, err)
	}
	return updated
}

// autonomyApp is an identity-wired App plus the two sessions every recheck
// test compares: one holding threads:autonomy and one that does not.
func autonomyApp(t *testing.T) (app *App, withScope, withoutScope string) {
	t.Helper()
	app = identityApp(t)
	full := pairSessionWithScopes(t, app, "thumb-full", identity.Scopes)
	limited := pairSessionWithScopes(t, app, "thumb-limited", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate,
	})
	return app, full.ID, limited.ID
}

// TestRequireAutonomyFollowsTheSelectedMode walks the whole runtime-mode
// vocabulary rather than a sample, so a tier added to
// provider.AllRuntimeModes has to be classified here before this passes.
func TestRequireAutonomyFollowsTheSelectedMode(t *testing.T) {
	t.Parallel()
	app, granted, ungranted := autonomyApp(t)

	for _, mode := range provider.AllRuntimeModes {
		needsScope := mode != provider.RuntimeReadOnly && mode != provider.RuntimeApprovalRequired

		if err := app.requireAutonomy(callFrom(granted, false), string(mode)); err != nil {
			t.Errorf("a session holding threads:autonomy selecting %s: %v", mode, err)
		}
		err := app.requireAutonomy(callFrom(ungranted, false), string(mode))
		if needsScope {
			wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
		} else if err != nil {
			t.Errorf("selecting %s needs no grant, got %v", mode, err)
		}
	}
}

// TestRequireAutonomyIgnoresWhatIsNotASelection: an empty mode is "whatever
// this thread already resolves to", and an unparseable one is a bad argument
// the method's own validator explains. Neither is a capability request, and
// answering scope_required for either would be a false instruction.
func TestRequireAutonomyIgnoresWhatIsNotASelection(t *testing.T) {
	t.Parallel()
	app, _, ungranted := autonomyApp(t)

	for _, mode := range []string{"", "   ", "yolo"} {
		if err := app.requireAutonomy(callFrom(ungranted, false), mode); err != nil {
			t.Errorf("requireAutonomy(%q) = %v, want admitted", mode, err)
		}
	}
}

// TestRequireAutonomyRefusesARevokedSession. The pre-call gate ran on this
// connection microseconds ago; a revocation landing in between must refuse
// on THIS answer rather than on the next watchdog tick (§4 "Revocation").
func TestRequireAutonomyRefusesARevokedSession(t *testing.T) {
	t.Parallel()
	app, granted, _ := autonomyApp(t)
	if _, err := app.identityState().sessions.RevokeSession(granted); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}

	err := app.requireAutonomy(callFrom(granted, false), string(provider.RuntimeFullAccess))
	frame, ok := transport.AuthzFrame(err)
	if !ok {
		t.Fatalf("err = %v, want a typed authorization refusal", err)
	}
	if frame.Code != transport.ErrCodeAuthFailed {
		t.Errorf("code = %q, want %q — a revoked session is not a missing scope",
			frame.Code, transport.ErrCodeAuthFailed)
	}
	if frame.Reason == "" {
		t.Error("the refusal carries no reason; authReason.ts has nothing to present")
	}
}

// TestCreateThreadJudgesTheResolvedMode is the headline of the
// resolved-mode rule: the SAME call, with no mode argument at all, is
// refused or admitted depending only on what the install's default
// resolves to. §5 draws the boundary by outcome, so an omitted argument
// that lands in full-access is an autonomy act.
func TestCreateThreadJudgesTheResolvedMode(t *testing.T) {
	t.Parallel()
	app, granted, ungranted := autonomyApp(t)
	project, err := app.ensureProjectForWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("ensureProjectForWorkspace: %v", err)
	}
	noModeSelected := CreateThreadOptions{ProjectID: project.ID}

	// The precondition, asserted rather than assumed: with no profile
	// saved, a create with no mode argument lands in full-access
	// (provider.DefaultRuntimeMode). This is the thread a session without
	// threads:autonomy must not be able to mint.
	seeded, err := app.CreateThread(context.Background(), noModeSelected)
	if err != nil {
		t.Fatalf("CreateThread (sessionless): %v", err)
	}
	if seeded.RuntimeMode != string(provider.RuntimeFullAccess) {
		t.Fatalf("the unset default resolved to %q, want full-access — this test "+
			"no longer covers what it was written for", seeded.RuntimeMode)
	}

	wantScopeRefusal(t, mustErr(app.CreateThread(callFrom(ungranted, false), noModeSelected)),
		transport.ScopeThreadsAutonomy)
	if _, err := app.CreateThread(callFrom(granted, false), noModeSelected); err != nil {
		t.Fatalf("a session holding threads:autonomy was refused: %v", err)
	}

	// Now move the install default to approval-required. The identical
	// call — still selecting nothing — must be admitted, because the
	// thread it produces no longer acts without a human.
	if _, err := app.UpdateNewThreadDefaults(context.Background(), NewThreadDefaultsUpdate{
		ProjectID:   project.ID,
		RuntimeMode: string(provider.RuntimeApprovalRequired),
	}); err != nil {
		t.Fatalf("UpdateNewThreadDefaults: %v", err)
	}
	created, err := app.CreateThread(callFrom(ungranted, false), noModeSelected)
	if err != nil {
		t.Fatalf("creating an approval-required thread was refused: %v", err)
	}
	if created.RuntimeMode != string(provider.RuntimeApprovalRequired) {
		t.Fatalf("resolved mode = %q, want approval-required", created.RuntimeMode)
	}
}

// threadDrivingCalls is one call of every bound method that drives an
// existing thread, each selecting no mode. TestEveryThreadDrivingMethodIsListed
// keeps it the set the code has.
func threadDrivingCalls(app *App) map[string]func(t *testing.T, ctx context.Context, threadID string) error {
	return map[string]func(t *testing.T, ctx context.Context, threadID string) error{
		"SendMessageWithOptions": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.SendMessageWithOptions(ctx, id, "hi", pageSendOptions(uuid.NewString()))
			return err
		},
		"RegisterQueueItem": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.RegisterQueueItem(ctx, id, "hi", SendMessageOptions{})
			return err
		},
		"RevertConversationAndResendMessage": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.RevertConversationAndResendMessage(ctx, id, "item", RevertAndResendOptions{Content: "hi"})
			return err
		},
		"SubmitAsyncAnswers": func(_ *testing.T, ctx context.Context, id string) error {
			return app.SubmitAsyncAnswers(ctx, id, "send", nil)
		},
		"SendPlanRevisionComments": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.SendPlanRevisionComments(ctx, id, "plan", []string{"comment"})
			return err
		},
		"SendDiffReviewComments": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.SendDiffReviewComments(ctx, id, "", "", []string{"comment"}, SendDiffReviewCommentsInput{})
			return err
		},
		"SendPRDiffReviewComments": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.SendPRDiffReviewComments(ctx, gitops.PRReference{}, id, "", "", []string{"comment"}, SendDiffReviewCommentsInput{})
			return err
		},
		"RunThreadShellCommand": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.RunThreadShellCommand(ctx, id, ShellCommandRequest{RunID: "run", Command: "true"})
			return err
		},
		"SendExternalThreadMessage": func(_ *testing.T, ctx context.Context, id string) error {
			_, err := app.SendExternalThreadMessage(ctx, id, "a script says hello")
			return err
		},
		"WakeThreadWakeNow": func(_ *testing.T, ctx context.Context, id string) error {
			return app.WakeThreadWakeNow(ctx, id, threadWakeKindReminder, "reminder")
		},
	}
}

// threadDrivingProvenElsewhere are bound methods that drive a thread and
// check autonomy, whose refusal a named test proves on the path they share.
var threadDrivingProvenElsewhere = map[string]string{
	"ThreadToolCall":  "TestThreadToolsWritesNeedAutonomyForAnAutonomousThread",
	"ThreadToolQuery": "TestThreadToolQueryRunsOnlyReadTools",
	// A hosted element's thread is created for the dispatch; the mode it
	// runs in is the one judged.
	"WorkflowRemoteDispatch": "TestRemoteWorkflowDispatchIsAuthorizedByTheCallersScopes",
}

// TestThreadToolQueryRunsOnlyReadTools. ThreadToolQuery shares the forwarded
// tool path that spawns and sends, under a read floor, so its tool list is
// what keeps a threads:read peer from starting work.
func TestThreadToolQueryRunsOnlyReadTools(t *testing.T) {
	t.Parallel()
	app, granted, _ := autonomyApp(t)
	before := threadIDsInStore(t, app)
	for _, tool := range []string{"thread_spawn", "thread_send", "thread_ask", "thread_cancel", "thread_update", "thread_group"} {
		_, err := app.ThreadToolQuery(callFrom(granted, false), ThreadPeerCall{Tool: tool, Args: []byte(`{"prompt":"go"}`)})
		if code, _, ok := errorsx.PublicDetails(err); !ok || code != threadtools.CodeInvalidRequest {
			t.Errorf("ThreadToolQuery(%s) = %v, want %s", tool, err, threadtools.CodeInvalidRequest)
		}
	}
	if after := threadIDsInStore(t, app); len(after) != len(before) {
		t.Fatalf("threads before %v, after %v", before, after)
	}
}

// TestDrivingAnAutonomousThreadNeedsAutonomy. These select nothing here.
// Their effective mode is the mode the TARGET already runs in, because
// sending into a full-access thread commits the agent to acting without
// approval gates just as surely as selecting it does, and a command the
// person runs sends its output to that agent.
func TestDrivingAnAutonomousThreadNeedsAutonomy(t *testing.T) {
	t.Parallel()
	app, _, ungranted := autonomyApp(t)
	// A call that got past its check would start a session; none may
	// reach a provider.
	app.setStartSessionFn(func(string) error { return nil })
	ctx := callFrom(ungranted, false)
	autonomous := threadInMode(t, app, provider.RuntimeFullAccess)
	gated := threadInMode(t, app, provider.RuntimeApprovalRequired)

	for name, call := range threadDrivingCalls(app) {
		t.Run(name, func(t *testing.T) {
			wantScopeRefusal(t, call(t, ctx, autonomous.ID), transport.ScopeThreadsAutonomy)
		})
	}

	// The admitting half stops at the helper deliberately. Driving these
	// methods through to a gated thread starts a real provider session,
	// which tests must never do (internal/AGENTS.md, "Testing bar") — and
	// the recheck is the only thing between the entry point and that
	// session, so the helper answers exactly the question being asked.
	if err := app.requireAutonomyForThread(ctx, gated.ID, ""); err != nil {
		t.Errorf("driving an approval-required thread was refused as autonomy: %v", err)
	}
}

const appMethodKey = "(*agent-overflow/internal/app.App)."

// threadDriveCheck is the check a thread-driving bound method must reach.
const threadDriveCheck = appMethodKey + "requireAutonomyForThread"

// threadDrivePrimitives are where content reaches a provider turn or a
// thread's message queue, or a command starts in a thread.
var threadDrivePrimitives = map[string]bool{
	"(agent-overflow/internal/provider.Session).Send":                      true,
	"(*agent-overflow/internal/provider/claude.Session).Send":              true,
	"(*agent-overflow/internal/provider/codex.Session).Send":               true,
	"(*agent-overflow/internal/provider/codex.Session).Steer":              true,
	"(*agent-overflow/internal/provider/codex.Session).StartReviewForTurn": true,
	"(*agent-overflow/internal/shellrun.Service).Start":                    true,
	appMethodKey + "registerQueueItem":                                     true,
	appMethodKey + "queueAgentNotice":                                      true,
}

// threadDriveBoundaries are where the walk stops, because the work past them
// runs for something other than the calling method's request. Each names a
// node of driveGraph; a "param:" entry stops calls through that parameter.
var threadDriveBoundaries = map[string]string{
	"result:" + appMethodKey + "sessionEventHandler":                       "runs on provider output, for a turn an earlier call started",
	"field:agent-overflow/internal/provider/claude.Session.onEvent":        "runs on provider output, for a turn an earlier call started",
	"field:agent-overflow/internal/provider/codex.Session.onEvent":         "runs on provider output, for a turn an earlier call started",
	"param:" + appMethodKey + "subscribeGlobalTurnObserver#0":              "runs when a provider turn ends",
	appMethodKey + "enqueueFlushDispatch":                                  "dispatches queue rows a checked call accepted",
	appMethodKey + "resendAfterInterrupt":                                  "resubmits queue rows a checked call accepted, which Codex dropped on interrupt",
	appMethodKey + "deliverThreadWakes":                                    "answers a request the woken thread's own agent made, with the request's outcome as the text",
	"(*agent-overflow/internal/provider/claude.Session).RenamePeerSession": "a /rename the Claude CLI answers itself, with no model turn",
	"(*agent-overflow/internal/provider/claude.Session).sendConfigCommand": "a configuration command the Claude CLI answers itself, with no model turn",
	"param:(*agent-overflow/internal/app.workerPrompts).run#0":             "delivers a worker's own approval or question to the agent that spawned it, on the prompts' serial queue",
	appMethodKey + "reconcileRemotePrompts":                                "on the prompt queue, applies prompts the peer held for the recorded spawner using the authenticated read",
	appMethodKey + "queueThreadAgentEmit":                                  "batches agent-row frames for a drain that only emits them",
	"(*agent-overflow/internal/workflowapp.Service).deliverWorkflowWake":   "tells a run's bound thread about the workflow run it is bound to",
	appMethodKey + "giveBackToOwners":                                      "gives the answers, reminders and completions a queue drop took back to the threads that are owed them",
	appMethodKey + "giveBackTeardownRequests":                              "gives the requests and wakes a teardown took back to their queues; the calls that made them were admitted",
	appMethodKey + "settleNotTakenInWithLock":                              "gives what the app wrote into a message the provider never took in back to its owners",
	"field:agent-overflow/internal/app.queuedOwner.settle":                 "settles a withdrawn message with the owner that wrote it",
	appMethodKey + "tellSpawnerOfUserStop":                                 "answers the spawn the told thread's own agent made, with the stop as the outcome",
	appMethodKey + "recoverAssistantSessionLoss":                           "moves an assistant whose provider session is gone to a next thread in the old thread's mode and opens it with the handoff block; the start that found the loss may be a person's, whose autonomy nothing checks",
	appMethodKey + "recoverAgentWakesAtBoot":                               "replays at boot the fires of watches and loops the thread's own agent set",
	appMethodKey + "runThreadRequestSweeps":                                "the request sweep, started once at boot: fires the watches, loops and reminders the threads' own agents set",
	appMethodKey + "convergeAssistants":                                    "applies the Assistants setting: stops the assistants, giving back what they owe, or resumes the watches and loops their own agents set and starts the session for messages already accepted",
}

// TestEveryThreadDrivingMethodIsListed derives the bound methods that drive a
// thread from a whole-program call graph (driveGraph), across packages,
// interfaces and function values, so a new one cannot skip the autonomy
// check or its test. A bound method that reaches a drive primitive must
// reach requireAutonomyForThread unless its floor is threads:autonomy, and
// a driving method that checks must be in threadDrivingCalls, which proves
// the check refuses, or in threadDrivingProvenElsewhere.
//
// Reaching the check is not proof it guards the drive; the refusal tests
// are. The walk stops at threadDriveBoundaries, and a function value it
// cannot follow (one sent on a channel, kept in a slice or map, or run by
// code outside the module) counts as called by whoever made it.
func TestEveryThreadDrivingMethodIsListed(t *testing.T) {
	t.Parallel()
	g, err := sharedDriveGraph()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{threadDriveCheck} {
		if len(g.edges[key]) == 0 {
			t.Fatalf("the graph has no node %s; the tripwire's keys no longer match the code", key)
		}
	}
	for key := range threadDrivePrimitives {
		if _, ok := g.edges[key]; !ok && !g.known(key) {
			t.Errorf("drive primitive %s is not in the graph; rename it here", key)
		}
	}
	for key := range threadDriveBoundaries {
		if !g.known(strings.TrimPrefix(key, "param:")) && !g.known(key) {
			t.Errorf("boundary %s is not in the graph; rename or remove it", key)
		}
	}
	stop := func(node string) bool {
		_, at := threadDriveBoundaries[node]
		_, through := threadDriveBoundaries[viaParam(node)]
		return at || through
	}
	never := func(string) bool { return false }

	listed := threadDrivingCalls(nil)
	driving, checking := map[string]bool{}, map[string]bool{}
	for _, method := range g.bound {
		checks := g.reach(method.key, func(node string) bool { return node == threadDriveCheck }, never) != nil
		checking[method.name] = checks
		if method.scope == string(transport.ScopeThreadsAutonomy) {
			continue
		}
		path := g.reach(method.key, func(node string) bool { return threadDrivePrimitives[node] }, stop)
		if path == nil {
			continue
		}
		driving[method.name] = true
		_, proven := threadDrivingProvenElsewhere[method.name]
		_, tested := listed[method.name]
		switch {
		case !checks:
			t.Errorf("%s drives a thread without requireAutonomyForThread: a session holding threads:operate "+
				"but not threads:autonomy could drive a full-access thread through it:\n  %s",
				method.name, strings.Join(path, "\n  > "))
		case !tested && !proven:
			t.Errorf("%s drives a thread and checks autonomy; add it to threadDrivingCalls so a test proves the check refuses:\n  %s",
				method.name, strings.Join(path, "\n  > "))
		}
	}
	for name := range listed {
		if !driving[name] && !checking[name] {
			t.Errorf("threadDrivingCalls lists %s, which is not a bound method that drives a thread or checks autonomy", name)
		}
	}
	for name, test := range threadDrivingProvenElsewhere {
		if !driving[name] {
			t.Errorf("threadDrivingProvenElsewhere lists %s, which is not a bound method that drives a thread", name)
		}
		if !testFunctionExists(t, test) {
			t.Errorf("threadDrivingProvenElsewhere names %s for %s, which is not a test in internal/app", test, name)
		}
	}
}

// testFunctionExists reports whether internal/app declares a test named name.
func testFunctionExists(t *testing.T, name string) bool {
	t.Helper()
	for _, file := range reporoot.Files(t, "internal/app", "*_test.go") {
		source, err := os.ReadFile(reporoot.Path(t, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(source), "\nfunc "+name+"(t *testing.T) {") {
			return true
		}
	}
	return false
}

// boundScope is a method's //ao:scope value, or empty for a method that is
// not bound.
func boundScope(fn *ast.FuncDecl) string {
	if fn.Doc == nil {
		return ""
	}
	for _, comment := range fn.Doc.List {
		if scope, ok := strings.CutPrefix(comment.Text, "//ao:scope "); ok {
			return strings.TrimSpace(scope)
		}
	}
	return ""
}

// TestSelectingAnAutonomousModeStillNeedsAutonomy is the original
// selection case, which the resolved-mode rule widened rather than
// replaced: an explicit argument is judged as the override it is, on a
// thread whose current mode would have passed on its own.
func TestSelectingAnAutonomousModeStillNeedsAutonomy(t *testing.T) {
	t.Parallel()
	app, _, ungranted := autonomyApp(t)
	ctx := callFrom(ungranted, false)
	gated := threadInMode(t, app, provider.RuntimeApprovalRequired)
	auto := string(provider.RuntimeFullAccess)

	for _, c := range []struct {
		name string
		call func() error
	}{
		{"SendMessageWithOptions", func() error {
			_, err := app.SendMessageWithOptions(ctx, gated.ID, "hi", SendMessageOptions{SendID: uuid.NewString(), RuntimeMode: auto})
			return err
		}},
		{"UpdateThreadRuntimeMode", func() error {
			_, err := app.UpdateThreadRuntimeMode(ctx, gated.ID, auto)
			return err
		}},
		{"UpdateNewThreadDefaults", func() error {
			_, err := app.UpdateNewThreadDefaults(ctx, NewThreadDefaultsUpdate{
				ProjectID: gated.ProjectID, RuntimeMode: auto,
			})
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantScopeRefusal(t, c.call(), transport.ScopeThreadsAutonomy)
		})
	}
}

// TestQueueRegistrationRefusesARuntimeModeOverride. A queued message runs in
// the thread's mode, so RegisterQueueItem refuses an override it would
// otherwise judge and then drop: a caller without threads:autonomy cannot
// queue onto a full-access thread by naming read-only. Nothing is queued.
func TestQueueRegistrationRefusesARuntimeModeOverride(t *testing.T) {
	t.Parallel()
	app, granted, ungranted := autonomyApp(t)
	autonomous := threadInMode(t, app, provider.RuntimeFullAccess)
	for _, caller := range []string{granted, ungranted} {
		_, err := app.RegisterQueueItem(callFrom(caller, false), autonomous.ID, "hi", SendMessageOptions{
			SendID: uuid.NewString(), RuntimeMode: string(provider.RuntimeReadOnly),
		})
		if err == nil || !strings.Contains(err.Error(), "runs in the thread's runtime mode") {
			t.Fatalf("RegisterQueueItem with an override = %v, want the refusal", err)
		}
	}
	if app.hasUndispatchedFlushItems(autonomous.ID) {
		t.Fatal("a refused registration queued its message")
	}
	_, err := app.RegisterQueueItem(callFrom(ungranted, false), autonomous.ID, "hi", SendMessageOptions{SendID: uuid.NewString()})
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
}

// TestModelSelectionCannotWidenWithoutAutonomy. A model's remembered profile
// carries a runtime mode, so a selection that changes the thread's access is
// judged as choosing that access: a caller without threads:autonomy cannot
// widen a read-only thread by picking a model, and the refused selection
// saves nothing. A selection that keeps the access, or narrows it, is not an
// autonomy act; a caller holding the scope widens freely.
func TestModelSelectionCannotWidenWithoutAutonomy(t *testing.T) {
	t.Parallel()
	app, granted, ungranted := autonomyApp(t)
	if err := app.store.UpsertChatModelProfile(store.ChatModelProfile{
		Provider: "claude", Model: "claude-opus-4-7", RuntimeMode: string(provider.RuntimeFullAccess),
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.store.UpsertChatModelProfile(store.ChatModelProfile{
		Provider: "claude", Model: "claude-haiku-4-5", RuntimeMode: string(provider.RuntimeReadOnly),
	}); err != nil {
		t.Fatal(err)
	}
	readOnly := threadInMode(t, app, provider.RuntimeReadOnly)

	_, err := app.UpdateThreadModelSelection(callFrom(ungranted, false), readOnly.ID, "claude", "claude-opus-4-7")
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	after, err := app.store.GetThread(readOnly.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Model != readOnly.Model || provider.NormalizeRuntimeMode(after.RuntimeMode) != provider.RuntimeReadOnly {
		t.Fatalf("a refused selection saved model %q mode %q", after.Model, after.RuntimeMode)
	}

	if _, err := app.UpdateThreadModelSelection(callFrom(ungranted, false), readOnly.ID, "claude", "claude-haiku-4-5"); err != nil {
		t.Fatalf("a selection that keeps read-only: %v", err)
	}
	widened, err := app.UpdateThreadModelSelection(callFrom(granted, false), readOnly.ID, "claude", "claude-opus-4-7")
	if err != nil {
		t.Fatalf("a caller holding threads:autonomy widening: %v", err)
	}
	if provider.NormalizeRuntimeMode(widened.RuntimeMode) != provider.RuntimeFullAccess {
		t.Fatalf("widened mode = %q, want full-access", widened.RuntimeMode)
	}
	if _, err := app.UpdateThreadModelSelection(callFrom(ungranted, false), readOnly.ID, "claude", "claude-haiku-4-5"); err != nil {
		t.Fatalf("a selection that narrows: %v", err)
	}
}

// TestSendRechecksTheThreadsModeUnderTheLock. A send authorized while the
// thread asked for no autonomy is judged again under the thread action lock,
// so a thread widened while the send waited for that lock refuses it.
func TestSendRechecksTheThreadsModeUnderTheLock(t *testing.T) {
	t.Parallel()
	app, _, ungranted := autonomyApp(t)
	widened := threadInMode(t, app, provider.RuntimeFullAccess)
	unlock := app.threadLocks().Lock(widened.ID)
	_, err := app.sendMessageLocked(callFrom(ungranted, false), widened.ID, "hi", sendMessageOptions{
		SendID: uuid.NewString(), Admission: admitQueueing,
	}, sendMessagePrepared{})
	unlock()
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	if _, live := app.sessionManager().get(widened.ID); live {
		t.Fatal("a refused send started a session")
	}
}

// TestEffectiveModeLeavesSessionlessCallersAlone. Every path above, from a
// caller with no session: the workflow engine drives full-access threads
// constantly and must keep doing so.
func TestEffectiveModeLeavesSessionlessCallersAlone(t *testing.T) {
	t.Parallel()
	app, _, _ := autonomyApp(t)
	autonomous := threadInMode(t, app, provider.RuntimeFullAccess)

	for _, ctx := range []context.Context{context.Background(), callFrom("", false)} {
		if err := app.requireAutonomyForThread(ctx, autonomous.ID, ""); err != nil {
			t.Errorf("driving a full-access thread with no session behind it: %v", err)
		}
		if err := app.requireAutonomy(ctx, string(provider.RuntimeFullAccess)); err != nil {
			t.Errorf("selecting full-access with no session behind it: %v", err)
		}
	}
}

// TestUnloadableThreadDefersToTheMethodsOwnError. A thread that cannot be
// read is a bad argument, not a capability request, and the method's own
// lookup answers it a step later with something true.
func TestUnloadableThreadDefersToTheMethodsOwnError(t *testing.T) {
	t.Parallel()
	app, _, ungranted := autonomyApp(t)

	if err := app.requireAutonomyForThread(callFrom(ungranted, false), "no-such-thread", ""); err != nil {
		t.Errorf("an unreadable thread produced an authorization refusal: %v", err)
	}
}

// The settings tiers (docs/specs/remote-access.md §6). One case per tier,
// plus the two the table itself decides: an unclassified key and a caller
// with no session.

// settingsTierApp pairs an identity-wired App with three callers: a session
// holding everything, one holding no settings grant at all, and the host.
func settingsTierApp(t *testing.T) (app *App, full, limited string) {
	t.Helper()
	app = identityApp(t)
	return app,
		pairSessionWithScopes(t, app, "thumb-settings-full", identity.Scopes).ID,
		pairSessionWithScopes(t, app, "thumb-settings-limited",
			[]identity.Scope{identity.ScopeThreadsRead}).ID
}

// TestDeviceTierSettingRidesAnyValidSession: notification preferences belong to
// the screen in front of the person. Refusing it would mean a phone cannot set
// its own.
func TestDeviceTierSettingRidesAnyValidSession(t *testing.T) {
	t.Parallel()
	app, _, limited := settingsTierApp(t)

	patch := map[string]any{"notificationsEnabled": false}
	if err := app.requireSettingsTier(callFrom(limited, false), patch); err != nil {
		t.Fatalf("a device-tier key from a session with no settings grant: %v", err)
	}
}

// TestUserTierSettingNeedsSettingsWrite: a working preference follows the
// person, and writing one is a grant they gave this device.
func TestUserTierSettingNeedsSettingsWrite(t *testing.T) {
	t.Parallel()
	app, full, limited := settingsTierApp(t)
	patch := map[string]any{"backgroundGitFetch": false}

	wantScopeRefusal(t, app.requireSettingsTier(callFrom(limited, false), patch),
		transport.ScopeSettingsWrite)
	if err := app.requireSettingsTier(callFrom(full, false), patch); err != nil {
		t.Fatalf("a user-tier key from a session holding settings:write: %v", err)
	}
}

// TestComputerControl: what this computer runs is decided at it, by a session
// that can use its terminal, or with a step-up proof. A session that can write
// settings and has no terminal is refused, since a binary path or an environment
// variable would give it one. The method's own scope is judged before these
// bodies run, except for the settings patch, which judges its own.
func TestComputerControl(t *testing.T) {
	t.Parallel()
	app, full, limited := settingsTierApp(t)
	session := func(name string, scopes ...identity.Scope) string {
		return pairSessionWithScopes(t, app, "thumb-control-"+name, scopes).ID
	}
	settingsOnly := session("settings", identity.ScopeSettingsWrite, identity.ScopeAccessAdmin)
	terminalOnly := session("terminal", identity.ScopeTerminalOperate)
	calls := map[string]func(context.Context) error{
		"host-tier setting": func(ctx context.Context) error {
			return app.requireSettingsTier(ctx, map[string]any{"browserAllowOutsideWorkspace": true})
		},
		"thread MCP switch": func(ctx context.Context) error {
			return app.SetThreadMcpServerEnabled(ctx, "missing", threadMCPName, false)
		},
		"workspace MCP switch": func(ctx context.Context) error {
			return app.SetWorkspaceMcpServerEnabled(ctx, "claude", "/workspace", threadMCPName, false)
		},
		"set environment": func(ctx context.Context) error {
			_, err := app.SetProviderCustomEnvVar(ctx, "none", "A", "b", false)
			return err
		},
		"delete environment": func(ctx context.Context) error {
			_, err := app.DeleteProviderCustomEnvVar(ctx, "none", "A")
			return err
		},
		"provider update": func(ctx context.Context) error { return app.RunProviderUpdate(ctx, "none") },
		"service update":  func(ctx context.Context) error { return app.RequestServiceUpdate(ctx, "none") },
	}
	// Past the gate, a call answers for itself: these arguments fail there.
	gated := func(err error) (code string) {
		if frame, ok := transport.AuthzFrame(err); ok {
			return frame.Code
		}
		return ""
	}
	for name, call := range calls {
		for who, ctx := range map[string]context.Context{
			"a full-access device": callFrom(full, false),
			"the computer itself":  callFrom(settingsOnly, true),
			"a passkey":            callSteppedUp(settingsOnly),
		} {
			if code := gated(call(ctx)); code != "" {
				t.Errorf("%s from %s was refused: %s", name, who, code)
			}
		}
		if code := gated(call(callFrom(settingsOnly, false))); code != transport.ErrCodeStepUpRequired {
			t.Errorf("%s from a device with no terminal: code %q, want %q", name, code, transport.ErrCodeStepUpRequired)
		}
	}
	// Neither a terminal nor a proof stands in for the settings grant.
	for _, ctx := range []context.Context{callFrom(terminalOnly, false), callSteppedUp(terminalOnly), callSteppedUp(limited)} {
		wantScopeRefusal(t, calls["host-tier setting"](ctx), transport.ScopeSettingsWrite)
	}
}

// TestUnknownSettingsKeyIsRefusedWithUnknownSetting verifies that an unknown
// settings key is rejected with ErrCodeUnknownSetting for every caller
// (remote session and host-present alike), never misclassified as step-up and
// never silently dropped.
func TestUnknownSettingsKeyIsRefusedWithUnknownSetting(t *testing.T) {
	t.Parallel()
	app, full, _ := settingsTierApp(t)

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"remote session", callFrom(full, false)},
		{"host-present session", callFrom(full, true)},
		{"in-process", context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := app.requireSettingsTier(tc.ctx, map[string]any{"noSuchSetting": 1})
			if _, isAuthz := transport.AuthzFrame(err); isAuthz {
				t.Fatalf("unknown key produced authz/step-up refusal: %v", err)
			}
			answer := transport.CallerError(err)
			if answer.Code != transport.ErrCodeUnknownSetting {
				t.Fatalf("code = %q (err=%v), want %q", answer.Code, err, transport.ErrCodeUnknownSetting)
			}
		})
	}
}

func TestUpdateSettingsFailsClosedOnRetiredWireKeys(t *testing.T) {
	t.Parallel()
	app, _, limited := settingsTierApp(t)

	for _, patch := range []map[string]any{
		{"activityRunDefault": "collapsed"},
		{"activityRunDefault": "collapsed", "notificationsEnabled": false},
	} {
		_, err := app.UpdateSettings(callFrom(limited, false), patch)
		if err == nil {
			t.Fatalf("UpdateSettings(%v) = nil, want unknown_setting refusal", patch)
		}
		if _, isAuthz := transport.AuthzFrame(err); isAuthz {
			t.Fatalf("retired key produced authz/step-up refusal: %v", err)
		}
		if answer := transport.CallerError(err); answer.Code != transport.ErrCodeUnknownSetting {
			t.Fatalf("UpdateSettings(%v) code = %q (err=%v), want %q", patch, answer.Code, err, transport.ErrCodeUnknownSetting)
		}
	}
}

func TestSyncDeviceSettingsSkipsUnknownAndInvalidWithoutStepUp(t *testing.T) {
	t.Parallel()
	app, _, limited := settingsTierApp(t)
	withTierStore(t, app)

	res, err := app.SyncDeviceSettings(callFrom(limited, false), map[string]any{
		"notificationsEnabled": false,
		"notifyQuietWhen":      "futureMode",
		"unknownKey":           1,
		"claudeBinaryPath":     "/tmp/nope",
	})
	if err != nil {
		t.Fatalf("SyncDeviceSettings: %v", err)
	}
	wantSkipped := []settings.SkippedDeviceSetting{
		{Key: "claudeBinaryPath", Reason: settings.SkipReasonUnknown},
		{Key: "notifyQuietWhen", Reason: settings.SkipReasonInvalid},
		{Key: "unknownKey", Reason: settings.SkipReasonUnknown},
	}
	if !slices.Equal(res.Skipped, wantSkipped) {
		t.Fatalf("skipped = %+v, want %+v", res.Skipped, wantSkipped)
	}
	got, err := app.GetSettings(callFrom(limited, false))
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if got.NotificationsEnabled {
		t.Fatal("valid sibling key notificationsEnabled did not apply")
	}

	// Host-present / in-process SyncDeviceSettings lands in the backend screen
	// bucket without touching the remote session's separate device bucket.
	hostRes, err := app.SyncDeviceSettings(context.Background(), map[string]any{
		"notifyTurnComplete": false,
	})
	if err != nil {
		t.Fatalf("in-process SyncDeviceSettings: %v", err)
	}
	if len(hostRes.Skipped) != 0 {
		t.Fatalf("in-process skipped = %+v, want empty", hostRes.Skipped)
	}
	hostGot := app.settings.BackendScreen().Get()
	if hostGot.NotifyTurnComplete {
		t.Fatal("in-process SyncDeviceSettings did not land in backend screen bucket")
	}
	if !hostGot.NotificationsEnabled {
		t.Fatal("remote device bucket bled into backend screen bucket")
	}
	remoteAfter, err := app.GetSettings(callFrom(limited, false))
	if err != nil {
		t.Fatalf("remote GetSettings after host sync: %v", err)
	}
	if !remoteAfter.NotifyTurnComplete {
		t.Fatal("backend screen bucket bled into remote device bucket")
	}

	// A revoked session is still refused with auth_failed.
	_, err = app.SyncDeviceSettings(callFrom("revoked-session", false), map[string]any{"notificationsEnabled": true})
	frame, ok := transport.AuthzFrame(err)
	if !ok {
		t.Fatalf("revoked session err = %v, want typed authz frame", err)
	}
	if frame.Code != transport.ErrCodeAuthFailed {
		t.Fatalf("revoked session code = %q, want %q", frame.Code, transport.ErrCodeAuthFailed)
	}
}

// TestSettingsTierAdmitsACallWithNoSession is the compatibility case: the
// launch-credential connection and every in-process caller are unchanged.
func TestSettingsTierAdmitsACallWithNoSession(t *testing.T) {
	t.Parallel()
	app, _, _ := settingsTierApp(t)

	for _, ctx := range []context.Context{context.Background(), callFrom("", false)} {
		if err := app.requireSettingsTier(ctx, map[string]any{"retention": map[string]any{}}); err != nil {
			t.Errorf("a call with no session behind it was refused: %v", err)
		}
	}
}

// TestUpdateSettingsRefusesBeforeItWrites is the wiring test: the gate runs
// ahead of the persist, so a refused patch leaves the file untouched. A gate
// placed after settings.Update would pass every assertion above and still
// have applied the change.
func TestUpdateSettingsRefusesBeforeItWrites(t *testing.T) {
	t.Parallel()
	app, full, limited := settingsTierApp(t)
	before := app.currentSettings()

	_, err := app.UpdateSettings(callFrom(limited, false), map[string]any{
		"observabilityTracingEnabled": !before.ObservabilityTracingEnabled,
	})
	if _, ok := transport.AuthzFrame(err); !ok {
		t.Fatalf("UpdateSettings err = %v, want a typed authorization refusal", err)
	}
	if got := app.currentSettings().ObservabilityTracingEnabled; got != before.ObservabilityTracingEnabled {
		t.Errorf("the refused patch was persisted anyway: tracing = %v", got)
	}

	// A full-access device changes the same setting from where it is.
	saved, err := app.UpdateSettings(callFrom(full, false), map[string]any{
		"observabilityTracingEnabled": !before.ObservabilityTracingEnabled,
	})
	if err != nil || saved.ObservabilityTracingEnabled == before.ObservabilityTracingEnabled {
		t.Errorf("a full-access device's write = %v, %v", saved.ObservabilityTracingEnabled, err)
	}
}
