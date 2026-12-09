package workflowhost

import (
	"context"
	"encoding/json"

	"agent-overflow/internal/eventchan"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflow/memory"
	workflowrunner "agent-overflow/internal/workflow/runner"
)

// The workflow app runner's host seam.
//
// The runner used to hold `*App` and reach 19 of its members, which made every
// one of them part of the runner's contract by accident: nothing said what the
// runner actually needed, and a test could only fake the whole App. These are
// consumer-side interfaces in the style `internal/workflow/engine` already uses
// for its own boundaries: several narrow, capability-named seams rather than
// one wide one.
//
// `internal/app` satisfies them through one adapter (`workflowHostAdapter` in
// `internal/app/app_workflow_host.go`) whose methods forward to the App's
// unexported ones. The adapter is glue and nothing else: an interface declared
// outside `internal/app` cannot name an unexported method, and renaming ~19 App
// methods to exported would ripple further through that package than the
// forwards do.
//
// The store is deliberately NOT here: it is a dependency of the runner, not a
// capability of the process around it, and every other workflow collaborator in
// `internal/app` (`workflowProfileSource`, `workflowDefinitionSource`,
// `workflowSpendSource`) already holds `*store.Store` directly.

// SessionHost is the provider-session lifecycle a workflow element's turn runs
// inside. Every stop goes through `StopSession` (the spelling that honours the
// App's `stopSessionFn` test seam); the schema-restart path used to bypass it
// via the App's own exported `StopSession` binding, which was drift from the
// restart's original all-exported wiring, not a design choice.
//
// `SessionActive` is a bare liveness question rather than the App's session
// handle: its caller, a takeover deciding whether a schema-attached process
// is running, reads only the boolean.
//
// `EnsureProvenSession` leaves the thread with a session the provider proved
// holds the conversation the thread continues, or with none. Under the
// thread's action lock, held until the proof returns so no input reaches the
// process first, it proves the session registered for the thread, or calls
// beforeStart, starts one and proves that; started reports the second. The
// proof is the provider's own report of how that process's start ended: a
// Claude process that loaded the session it resumed and counts a user
// message in it, or that reported taking a prompt written to it
// (`claude.Session.AwaitStart`), or the failure that stopped it
// first (`claude.IsConversationUnproven` when the conversation is gone,
// empty or its content unproven). Codex proves the same thing inside the
// start, with its synchronous `thread/resume`; a live claude-tui session is
// accepted. A failed proof stops the session it proved. A beforeStart error
// is returned as it is.
// `RunWithThreadLock` acquires threadID's action lock (bounded by ctx) and runs
// fn under it so checking liveness, mutating takeover/schema state, and
// restarting a session execute atomically with no cancellation window leaving
// partial state behind. `RestartSessionLocked` stops any live session and
// starts a fresh one for a caller that already holds that lock.
type SessionHost interface {
	RunWithThreadLock(ctx context.Context, threadID string, fn func() error) error
	RestartSessionLocked(ctx context.Context, threadID string) error
	EnsureProvenSession(ctx context.Context, threadID string, beforeStart func() error) (started bool, err error)
	StopSession(threadID string) error
	SessionActive(threadID string) bool
}

// TurnHost is what the runner does inside a live turn: watch the provider's
// events for the envelope that ends it, send the prompt that starts it, and
// steer it while it runs.
//
// `SteerWorkflowTurn` writes content into the thread's RUNNING turn through the
// provider's native mid-turn input and never opens a turn: with no turn
// running it returns ErrSteerNoActiveTurn rather than falling back to a send.
// Its other typed refusals are the ErrSteer* sentinels in steer.go.
type TurnHost interface {
	SubscribeThreadTurnObserver(threadID string, observer func(string, provider.ProviderEvent)) func()
	SendWorkflowMessage(
		ctx context.Context, threadID, content string,
		outputSchema json.RawMessage, onDispatch func(DispatchIdentity),
	) error
	SteerWorkflowTurn(ctx context.Context, threadID, content string) error
}

// ThreadHost is the AO thread a workflow element occupies: creating the one its
// turn runs on, and reading back what it said when an attempt ended without
// authoring its own narrative.
type ThreadHost interface {
	CreateWorkflowThread(spec ThreadSpec) (store.Thread, error)
	ThreadAssistantTexts(threadID string) ([]string, error)
}

// WorktreeHost is the git working-copy provisioning a run's workspace needs
// (§9). `GitCore` is the whole Core rather than the handful of methods used
// through it because the package's own helpers take one.
type WorktreeHost interface {
	GitCore() *gitops.Core
	FindWorktree(project, path string) (gitops.Worktree, bool, error)
	CutWorktreeFromFreshRef(ctx context.Context, projectPath, worktreePath string, base gitops.Ref, newBranch string) error
	DefaultWorktreePath(projectPath, branch string) (string, error)
	WorktreeBranchPrefix() string
	// RemoveWorktree deletes a checkout the run owns (`git worktree remove`,
	// forced when force is set) and applies the app's reaction to a removal
	// it performed: threads still on it move to the project root without a
	// notice. Removals go through it rather than GitCore so they are never
	// reported as made outside the app. The error is git's; a failed
	// reaction is reported on the threads it concerns.
	RemoveWorktree(projectPath, worktreePath string, force bool) error
}

// PromptHost is the two ends of an element's context: the ancestry the prompt
// is assembled from, and the campaign memory an accepted envelope writes back.
type PromptHost interface {
	WorkflowPromptAncestry(itemID string, workflow def.Workflow) workflowrunner.PromptContext
	RecordEnvelopeMemory(key engine.RunKey, drafts []memory.Draft)
}

// EventEmitter is the runner's one channel to the frontend. Errors are
// user-facing state, so a runner failure that never reached an outcome still
// has somewhere to go.
type EventEmitter interface {
	Emit(evt eventchan.Event)
}

// EngineSource reaches the engine the runner reports acks into. It is a lookup
// rather than a held pointer because the engine is constructed with the runner
// and can be torn down under it.
type EngineSource interface {
	RequireWorkflowEngine() (*engine.Engine, error)
}

// ProcessLifetime is what a spawned command's process group is bounded by, so
// it dies with the app: the lifetime context a shutdown cancels, and the
// orphan reaper that ends the group when the app dies without stopping it.
type ProcessLifetime interface {
	LifeCtx() context.Context
	ProcessReaper() procutil.Reaper
}

// Host composes the seams above into the single field the runner holds.
// Composition rather than one flat interface is what keeps each capability
// nameable on its own, and is what the move of the runner into this package
// carved along.
type Host interface {
	SessionHost
	TurnHost
	ThreadHost
	WorktreeHost
	PromptHost
	EventEmitter
	EngineSource
	ProcessLifetime
}

// DispatchIdentity is the credential identity held stable across one provider
// write. Workflow usage-limit attribution consumes it at the same boundary as
// the send; it is not exposed on the wire and never gates a send.
type DispatchIdentity struct {
	Provider             string
	AccountID            string
	CredentialGeneration uint64
}
