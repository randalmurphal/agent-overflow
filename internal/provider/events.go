package provider

import (
	"encoding/json"
	"strings"
	"time"
)

// EventKind classifies provider events for triage routing.
type EventKind string

const (
	// Inline events — forwarded directly to frontend via EventsEmit.
	EventInit              EventKind = "init"
	EventTextDelta         EventKind = "text_delta"
	EventToolStart         EventKind = "tool_start"
	EventToolComplete      EventKind = "tool_complete"
	EventTurnStart         EventKind = "turn_start"
	EventTurnComplete      EventKind = "turn_complete"
	EventApprovalRequest   EventKind = "approval_request"
	EventApprovalResolved  EventKind = "approval_resolved"
	EventUserInputRequest  EventKind = "user_input_request"
	EventUserInputResolved EventKind = "user_input_resolved"
	EventSessionStatus     EventKind = "session_status"
	EventTokenUsage        EventKind = "token_usage"
	EventUsageProgress     EventKind = "usage_progress"
	// EventSubagentUsage carries settled per-model token deltas spent by a
	// native subagent whose provider (e.g. agy) does not fold subagent spend
	// into the parent turn's usage report. Triage appends them directly to
	// usage_ledger (so thread cost, usage stats, and workflow budgets count
	// them) without adding to thread_tallies.tokens (parent own spend).
	EventSubagentUsage EventKind = "subagent_usage"
	EventError         EventKind = "error"
	EventTodoUpdate    EventKind = "todo_update"

	// EventTaskCreate and EventTaskUpdate are per-task CRUD events
	// emitted by the Claude Code 2.1.150+ Task* parser path. Triage
	// accumulates them into a per-thread task mirror and projects each
	// mutation as an EventTodoUpdate snapshot for the activity rail.
	// The pair replaces the parser-side snapshot that previously lived
	// on the per-Session Parser — this placement survives session
	// resume because triage's Router outlives any individual Parser.
	EventTaskCreate   EventKind = "task_create"
	EventTaskUpdate   EventKind = "task_update"
	EventNotification EventKind = "notification"

	// EventAPIRetry surfaces transient-retry envelopes from both providers
	// (Claude `system.api_retry` and Codex `error+willRetry:true`). Triage
	// renders them as inline timeline rows (kind `api_retry`) hiding the
	// first three attempts to mirror Claude Code's interactive UI; the row
	// flips to completed on the next forward-progress event for the thread.
	// There is no resolution-counterpart wire event from either SDK; the
	// row is the historical record of the retry attempt itself, not a
	// banner needing later clearing.
	EventAPIRetry EventKind = "api_retry"

	// Inline/system events that do not render as timeline rows.
	EventCompactBoundary EventKind = "compact_boundary"
	EventRateLimits      EventKind = "rate_limits"
	EventModelRerouted   EventKind = "model_rerouted"
	// EventModelFallback reports a provider safety/classifier fallback where
	// the configured model remains the user's preference but the live session
	// is now running another model. Unlike EventModelRerouted, triage must not
	// overwrite threads.model; it persists the warning and projects the
	// effective model as session-scoped live state.
	EventModelFallback     EventKind = "model_fallback"
	EventThreadRenamed     EventKind = "thread_renamed"
	EventContentBlockStart EventKind = "content_block_start"
	EventContentBlockStop  EventKind = "content_block_stop"

	// EventBlocksAbandoned is Claude's statement that the content blocks of
	// one API response from an index on were streamed but discarded: the
	// CLI stopped reading the response (stalled or failed stream), so those
	// blocks have no assistant message and are not in the provider
	// transcript. It rides the `abandoned_blocks` key of a `message_stop`
	// the CLI produced itself (claude-wire.md §abandoned_blocks). Triage
	// keeps the rows it already wrote for those blocks untouched and
	// records the abandonment as its own notification row referencing
	// them; the UI derives the discarded marking from that row. Meta is
	// BlocksAbandonedMeta.
	EventBlocksAbandoned EventKind = "blocks_abandoned"

	// EventBackgroundTaskTerminal is the additive Claude-only task-lifecycle
	// terminal signal, emitted when `system/task_updated` lands with a
	// terminal `patch.status` OR when a TaskOutput `tool_use_result.task`
	// carries a terminal status. It NEVER replaces the tool-lifecycle
	// `EventToolComplete` for the original backgrounded tool_use_id —
	// it layers a richer sibling `tool_completion` row on top. See
	// docs/architecture/turn-lifecycle.md §Task lifecycle and
	// docs/architecture/invariants.md invariant 20.
	EventBackgroundTaskTerminal EventKind = "background_task_terminal"

	// EventBackgroundTaskNotification surfaces Claude `system/task_notification`
	// as a non-lifecycle notification row. It may carry a durable output_file
	// path that triage reads into SQLite for later expansion, but it must never
	// mark a task complete or failed by itself.
	EventBackgroundTaskNotification EventKind = "background_task_notification"

	// EventSessionWakeup is the Claude-only signal that the CLI harness
	// holds (or dropped) an in-process wakeup timer for the session: the
	// ScheduleWakeup tool's ack carries the absolute fire time, and the
	// harness later injects the stored prompt as a fresh user turn when
	// it fires. There is NO task lifecycle behind it — no task_started,
	// no task_updated terminal — so the pending timer is invisible to
	// the background-tool-call machinery. Triage records the fire time
	// per thread and the idle-session reaper refuses to close a session
	// whose wakeup is still in the future: closing the process would
	// silently kill the timer. A meta with ScheduledForUnixMs <= 0
	// clears the pending state (the `{stop:true}` ack).
	EventSessionWakeup EventKind = "session_wakeup"

	// EventScheduledJobs is the Claude-only snapshot of the session's armed
	// CronCreate jobs (claude-wire.md §E11). Like a ScheduleWakeup timer, a
	// job lives only in the CLI process and has no task lifecycle, so it is
	// invisible to every other "is this session busy" signal until it
	// fires. The meta is the FULL replacement list with each job's latest
	// possible next fire; triage keeps it per thread so the idle-session
	// reaper and the update admission check protect a session until its
	// jobs' deadlines pass. An empty list clears it.
	EventScheduledJobs EventKind = "scheduled_jobs"

	// EventCompactionStatus is the live signal that the provider is
	// summarizing the thread's context right now — a window that can run
	// for minutes with no other wire traffic. Claude emits it from
	// `system/status` (`status:"compacting"` opens, a `compact_result`
	// frame closes, success or failure alike); Codex opens it from
	// `item/started` for a `contextCompaction` item, whose completion
	// already arrives as EventCompactBoundary. Both manual and
	// auto-triggered compaction emit it. Triage keeps it as live-only
	// per-thread state (`provider:compacting`) — session state, never
	// history — with the boundary, turn completion, and thread cleanup
	// as defensive clears because a failed Codex compaction never
	// completes its item. Meta is CompactionStatusMeta.
	EventCompactionStatus EventKind = "compaction_status"

	// EventSubagentNotification surfaces Codex's `<subagent_notification>`
	// tag detections (session.go parser → triage handler →
	// provider:subagent_notification on the frontend event bus). Emitted
	// when a detached spawned child has produced a terminal state and
	// Codex injected the notification into the parent's next user turn.
	EventSubagentNotification EventKind = "subagent_notification"

	// EventSubagentStatus is an internal Codex child-thread lifecycle signal.
	// It marks spawned child work inactive for live background-task projection.
	// Parent transcript completion is owned by wait_agent completions or
	// Codex's injected <subagent_notification> fragments.
	EventSubagentStatus EventKind = "subagent_status"

	// EventSubagentProgress is the provider-neutral live-progress tick for
	// ONE running subagent: the launch tool_use (ItemID) it belongs to, plus
	// the counters a compact agent card shows while the agent runs (tool
	// count, token spend, elapsed, current activity line). Claude emits it
	// from `system/task_progress` (local_agent tasks only — never a forked
	// skill); Codex from a child thread's `thread/tokenUsage/updated`,
	// scoped to the spawn_agent tool_use and kept OFF the parent's own
	// context meter. Live UI state, never a timeline row: triage holds the
	// latest tick per launch in memory and persists only the FINAL numbers
	// onto the launch row at its terminal. Meta is SubagentProgressMeta.
	EventSubagentProgress EventKind = "subagent_progress"

	// EventSubagentBackgrounded is the wire-typed signal that a FOREGROUND
	// task was moved to the background mid-flight (Claude
	// `system/task_updated` with the non-terminal `patch.is_backgrounded`,
	// the reply to Ctrl+B or AO's `background_tasks` control_request). An
	// agent launched async never emits it. It is the only statement that
	// ordinary sidechain forwarding stopped at this point. New Claude
	// sessions continue the transcript through `transcript_mirror`; triage
	// stamps the launch row with the cut timestamp as detached-state
	// provenance. Meta is SubagentBackgroundedMeta.
	EventSubagentBackgrounded EventKind = "subagent_backgrounded"

	// EventBackgroundTasksChanged is Claude's signal that the set of live
	// background tasks moved (`system/background_tasks_changed`). It
	// carries no Meta: the store's rows answer which tasks are live.
	EventBackgroundTasksChanged EventKind = "background_tasks_changed"

	// EventAgentWakeDropped is Claude's record that it dropped a
	// notification meant to wake a background agent instead of waking it
	// (claude-wire.md §E6b, dropped wake): the session file's
	// `queue-operation` `remove` row with a drop reason, which
	// --session-mirror streams live. No other frame reports the drop.
	// Meta is AgentWakeDroppedMeta, whose TaskID names the task whose
	// notification was dropped, not the agent.
	EventAgentWakeDropped EventKind = "agent_wake_dropped"

	// EventBackgroundTaskStopAcked is the Claude CLI's success reply to a
	// `stop_task` control_request, placed in the event stream after every
	// frame the CLI wrote before it. The CLI writes a stop's kill frames
	// before its reply, so a task the reply finds still open had nothing
	// left to kill. Meta is BackgroundTaskStopAckedMeta.
	EventBackgroundTaskStopAcked EventKind = "background_task_stop_acked"

	// EventCodexExecResult is a Codex-only internal signal derived from the
	// raw `exec_command` function-call output. It records whether the model
	// was told the process exited during the initial wait or yielded with a
	// resumable session id. Triage uses it only to enrich live process state;
	// typed item/completed owns command history.
	EventCodexExecResult EventKind = "codex_exec_result"

	// EventTerminalInteraction surfaces Codex's
	// `TerminalInteractionNotification` — the wire signal when the model
	// calls `write_stdin` against a backgrounded unified-exec PTY. An
	// empty `Stdin` is the "polling" variant (agent asked to wait
	// without sending input); a non-empty value carries the keystrokes
	// Codex forwarded. Triage persists/reuses a lightweight
	// `terminal_interaction` row for the empty case so the timeline can show
	// the live wait and later flip it to the same "waited" history marker
	// Codex's own TUI flushes from its wait streak. The non-empty case first
	// flushes any active wait for that process, then persists an "Interacted
	// with background terminal" marker while redacting the stdin bytes from
	// durable item metadata.
	EventTerminalInteraction EventKind = "terminal_interaction"

	// EventUserText is the wire-confirmation envelope for an AO-initiated
	// user message. Provider parsers and triage use it to correlate the
	// wire-side echo of a user prompt back to the in-memory pending-send
	// registered by the send path.
	EventUserText EventKind = "user_text"

	// EventCommandLifecycle is Claude's delivery ack for a user message
	// AO wrote to stdin, keyed by the uuid AO stamped on the envelope
	// (`command_uuid`). It reports queued → started → completed, or
	// cancelled for a message the CLI will never deliver. Live UI state
	// only — the durable record of the message is its user_text row, and
	// the wire echo remains the row's confirmation signal. See
	// docs/references/claude-wire.md §command_lifecycle.
	EventCommandLifecycle EventKind = "command_lifecycle"

	// EventCommandsChanged is Claude's spontaneous `system/commands_changed`
	// push: the CLI re-announces the FULL command list after mid-session
	// skill discovery or a `reload_plugins`. Its contract is REPLACE, not
	// merge — a command that dropped off the list is gone. Live session
	// state; nothing persists.
	EventCommandsChanged EventKind = "commands_changed"

	// EventCommandResult carries the output of a slash command the provider
	// CLI executed itself — no API call, no model output. Claude delivers it
	// as an `assistant` envelope whose `message.model` is the CLI's
	// `<synthetic>` sentinel (see claude-wire.md §"Slash commands"); the
	// parser routes it here so it can never render as an assistant bubble.
	// Triage persists it as a `command_result` row.
	EventCommandResult EventKind = "command_result"

	// Heavy events — persisted to SQLite, meta emitted to frontend.
	EventDiff          EventKind = "diff"
	EventCommandOutput EventKind = "command_output"
	EventThinking      EventKind = "thinking"
	EventProposedPlan  EventKind = "proposed_plan"

	// EventWorkspaceChanged reports that the provider process moved its own
	// working directory mid-session: Claude's `EnterWorktree` (create or
	// enter a `.claude/worktrees/` checkout) and `ExitWorktree` (return to
	// the launch directory, optionally deleting the worktree). Emitted only
	// for the top-level agent; a subagent's move is scoped to that agent
	// and never changes the thread. Meta is WorkspaceChangeMeta. The app
	// follows it onto the thread row (app_worktree_follow.go) without
	// restarting the session, since the process already lives at Cwd.
	EventWorkspaceChanged EventKind = "workspace_changed"

	// EventPermissionModeChanged reports that the provider changed its own
	// permission mode without being asked: Claude leaves auto mode when the
	// session switches to a model without it, and reports the mode it now
	// runs on `system/status` (claude-wire.md §system/status). The session
	// has already filtered out the echoes of AO's own requests and adopted
	// the mode as its base. Meta is PermissionModeChangeMeta. The app
	// follows it onto the thread's runtime mode (app_claude_permission_mode.go).
	EventPermissionModeChanged EventKind = "permission_mode_changed"

	// EventAccessBreach reports a tool call the session's access policy
	// refuses that ended without the provider's own guard refusing it: the
	// guard did not stop it (an agy hook that crashed or
	// timed out). Meta is AccessBreachMeta. The app reports it on the thread,
	// stops the session and keeps the provider process from new sessions.
	EventAccessBreach EventKind = "access_breach"
)

// AllEventKinds is the canonical list of EventKind values. Triage and the
// frontend router MUST handle every entry here; the exhaustiveness tests
// enforce this. Keep in sync with the const block above — a new kind that is
// not listed here (or any listed kind without a handler case) is the kind of
// silent drop this slice exists to prevent.
var AllEventKinds = []EventKind{
	EventInit,
	EventTextDelta,
	EventToolStart,
	EventToolComplete,
	EventTurnStart,
	EventTurnComplete,
	EventApprovalRequest,
	EventApprovalResolved,
	EventUserInputRequest,
	EventUserInputResolved,
	EventSessionStatus,
	EventTokenUsage,
	EventUsageProgress,
	EventSubagentUsage,
	EventError,
	EventTodoUpdate,
	EventTaskCreate,
	EventTaskUpdate,
	EventNotification,
	EventAPIRetry,
	EventCompactBoundary,
	EventRateLimits,
	EventModelRerouted,
	EventModelFallback,
	EventThreadRenamed,
	EventContentBlockStart,
	EventContentBlockStop,
	EventBlocksAbandoned,
	EventBackgroundTaskTerminal,
	EventBackgroundTaskNotification,
	EventSessionWakeup,
	EventScheduledJobs,
	EventCompactionStatus,
	EventSubagentNotification,
	EventSubagentStatus,
	EventCodexExecResult,
	EventSubagentProgress,
	EventSubagentBackgrounded,
	EventBackgroundTasksChanged,
	EventAgentWakeDropped,
	EventBackgroundTaskStopAcked,
	EventTerminalInteraction,
	EventUserText,
	EventCommandLifecycle,
	EventCommandsChanged,
	EventCommandResult,
	EventDiff,
	EventCommandOutput,
	EventThinking,
	EventProposedPlan,
	EventWorkspaceChanged,
	EventPermissionModeChanged,
	EventAccessBreach,
}

// ProviderEvent is the normalized event emitted by both provider protocols.
// The triage layer classifies these and routes them.
type ProviderEvent struct {
	Kind      EventKind `json:"kind"`
	ThreadID  string    `json:"threadId"`
	TurnID    string    `json:"turnId,omitempty"`
	TurnIndex int       `json:"turnIndex,omitempty"`
	ItemID    string    `json:"itemId,omitempty"`
	ItemType  string    `json:"itemType,omitempty"`
	Content   string    `json:"content,omitempty"`
	// ContentPresent distinguishes authoritative empty content from absent
	// content on completion-style events.
	ContentPresent bool            `json:"contentPresent,omitempty"`
	Role           string          `json:"role,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	// StructuredOutput carries the provider's structured payload on
	// EventTurnComplete. Nil means the turn produced no usable payload.
	StructuredOutput json.RawMessage `json:"structuredOutput,omitempty"`
	Timestamp        time.Time       `json:"timestamp"`
	Replace          bool            `json:"replace,omitempty"` // when true, triage upserts instead of inserting
	// ParentToolUseID links a subagent-emitted event to its parent Task-tool
	// use. Claude surfaces this on assistant messages when the message is
	// produced inside a Task (Agent) tool call. Empty for top-level events.
	ParentToolUseID string `json:"parentToolUseId,omitempty"`
	// ScopeThreadID is the provider thread that produced a frame scoped
	// under ParentToolUseID. Codex sets it on an agent's frames to the
	// agent's own thread, whose process table holds the agent's commands.
	// Empty on root frames and for providers that run one thread.
	ScopeThreadID string              `json:"-"`
	Raw           json.RawMessage     `json:"-"`
	TurnComplete  TurnCompleteMeta    `json:"-"`
	UsageProgress *UsageProgress      `json:"-"`
	SubagentUsage *SubagentUsageBatch `json:"-"`
	// Failure is the provider adapter's normalized error disposition. Raw wire
	// fields remain in Meta/Raw for rendering and diagnostics; control-flow
	// consumers must use this typed value rather than decoding provider JSON.
	Failure *FailureMeta `json:"-"`
	// SessionToken names the host session whose provider process produced
	// the frame. The host stamps it on every frame its read-loop callback
	// receives; triage refuses a frame whose token is no longer the
	// thread's (triage.Router.MarkThreadActive). Host-originated events
	// carry none.
	SessionToken string `json:"-"`
	// PromptOccurrence names the prompt a host-written approval or
	// user-input resolution answered (ApprovalRequest.Occurrence), so it
	// resolves that prompt and no later one asked under the same request
	// id. Provider frames carry none.
	PromptOccurrence PromptOccurrence `json:"-"`
}

// MetaTranscriptMirroredKey marks a subagent launch whose sidechain is
// projected from the provider's live transcript mirror. It is recorded on
// the launch row; no reader depends on it.
const MetaTranscriptMirroredKey = "transcript_mirrored"

// MetaTranscriptSnapshotKey marks content reconstructed from a complete
// transcript row rather than received as provider stream deltas. Consumers
// must project it at its current state instead of replaying a fake typing or
// thinking stream after the transcript has already advanced beyond it.
const MetaTranscriptSnapshotKey = "transcript_snapshot"

// MetaNarrationKey marks a reasoning block the provider marked as prose for
// the user. The provider adapter sets it to true on the event that settles
// the block: a thinking block's stop, or a complete thinking block read from
// a snapshot or a transcript. Consumers persist that block as assistant
// text carrying the same key in its item meta, and never read the provider's
// own marker.
const MetaNarrationKey = "narration"

// MetaSubagentLaunchKey marks a tool start whose input creates a new agent.
// Provider adapters know this from their typed wire shape; triage must not
// maintain a tool-name list to recover it.
const MetaSubagentLaunchKey = "subagent_launch"

// MetaSubagentOpeningPromptKey marks the first user-role row in one
// subagent's transcript. Its stable row identity is the launch scope, not the
// transcript uuid: the launch input lets the live path render the prompt
// before the child produces output, while the later transcript row supplies
// the provider uuid without moving that row.
const MetaSubagentOpeningPromptKey = "subagent_opening_prompt"

// MetaSubagentPromptProvisionalKey marks an opening prompt copied from the
// launch input before its transcript row arrives. The first scoped user echo
// replaces this snapshot in place and clears the marker.
const MetaSubagentPromptProvisionalKey = "subagent_prompt_provisional"

// MetaSubagentResumePromptKey marks the user-role row that opens a RESUMED
// round of one agent (Claude §E6): the `prompt` the rebind
// `system/task_started` carries, which is the resuming tool's own message
// text. It is not the agent's opening prompt — that row belongs to the
// original launch — so the two are marked apart, but both are launch-scoped
// prompt rows whose provider uuid arrives later from the transcript.
const MetaSubagentResumePromptKey = "subagent_resume_prompt"

// MetaResumeCarrierIDKey names the resume CARRIER a resume prompt row was
// minted for. The row itself is written under the agent's transcript ROOT
// (where every sidechain row of every round stays parented), so the carrier
// id is the only record of which round the prompt opened.
const MetaResumeCarrierIDKey = "resume_carrier_id"

// MetaTranscriptRootIDKey marks a resume CARRIER row with the id of the
// launch that owns the agent's transcript. Only a carrier carries it, which
// makes it the one structural test for "this row is a lifecycle row, not a
// transcript root".
const MetaTranscriptRootIDKey = "transcript_root_id"

// MetaSubagentWakePromptKey marks the user-role row that opens a WOKEN
// round of one async agent (Claude §E6b): the `<task-notification>` the CLI
// resumed a PARKED agent with when one of its owned background shells
// reported. It opens a round the way the §E6 resume prompt does, but it is
// deliberately a different marker: no carrier exists (the wake
// `task_started` names no tool_use, so the lifecycle stays where it was),
// which means it must not cut the store's carrier-keyed round slicing, and
// no transcript row ever binds it (the sidechain records the wake as an
// `isMeta` row, which the converter drops), so it is never provisional.
const MetaSubagentWakePromptKey = "subagent_wake_prompt"

// MetaWakeTaskIDKey, MetaWakeToolUseIDKey and MetaWakeStatusKey name the
// shell whose terminal woke the agent, lifted from the `<task-notification>`
// block the wake prompt carried. The row's content is that block's
// `<summary>`; these keep the correlation the summary does not spell out.
const (
	MetaWakeTaskIDKey    = "wake_task_id"
	MetaWakeToolUseIDKey = "wake_tool_use_id"
	MetaWakeStatusKey    = "wake_status"
)

// SubagentOpeningPromptItemID is shared by live triage and session import so
// refresh converges on the prompt row created when the agent launched.
func SubagentOpeningPromptItemID(scope string) string {
	return "user:subagent-prompt:" + scope
}

// SubagentWakePromptItemID is the row identity of a §E6b wake prompt, keyed
// by the shell that woke the agent (its tool_use_id, else its task_id): one
// terminal wakes the agent once, so a re-delivered wake is a no-op.
func SubagentWakePromptItemID(shellRef string) string {
	return "user:subagent-wake:" + shellRef
}

type FailureClass string

const (
	FailureTransient           FailureClass = "transient"
	FailureTransientAfterRetry FailureClass = "transient-after-retry"
	FailureFatal               FailureClass = "fatal"
)

type FailureReason string

const (
	// FailureReasonUsageLimit means the provider refused the turn because an
	// account usage allowance is exhausted. Reset windows remain advisory:
	// consumers must not infer narrower model/bucket availability from them.
	FailureReasonUsageLimit FailureReason = "usage-limit"
	// FailureReasonStartup marks the turn completion a provider process
	// reports when it failed before it initialized: it can serve no turn.
	FailureReasonStartup FailureReason = "startup"
)

// IsStartupFailure reports whether evt is a provider's report that its
// process failed before it initialized.
func IsStartupFailure(evt ProviderEvent) bool {
	return evt.Kind == EventTurnComplete && evt.Failure != nil && evt.Failure.Reason == FailureReasonStartup
}

// IsUsageLimitRefusal reports whether evt is a provider's typed usage-limit
// refusal of a turn.
func IsUsageLimitRefusal(evt ProviderEvent) bool {
	return evt.Kind == EventError && evt.Failure != nil && evt.Failure.Reason == FailureReasonUsageLimit
}

type FailureBoundary uint8

const (
	// FailureBoundaryUnspecified is used when the event kind itself supplies the
	// boundary, such as EventAPIRetry and EventTurnComplete.
	FailureBoundaryUnspecified FailureBoundary = iota
	// FailureBoundaryTurn means this error is informational until the provider's
	// authoritative EventTurnComplete arrives.
	FailureBoundaryTurn
	// FailureBoundaryEvent means this error event itself closes the turn.
	FailureBoundaryEvent
)

type FailureScope uint8

const (
	FailureScopeEventTurn FailureScope = iota
	// FailureScopeParentTurn marks the unusual provider event that carries a
	// child linkage but actually reports failure of the parent turn consuming
	// that child. Claude Task assistant errors have this shape.
	FailureScopeParentTurn
)

// FailureMeta is the provider adapter's complete failure classification. One
// boundary enum deliberately replaces independent wait/terminal flags: an
// error cannot both close a turn and promise a later authoritative close.
type FailureMeta struct {
	Class    FailureClass
	Boundary FailureBoundary
	Reason   FailureReason
	Scope    FailureScope
	// Code is the provider's stable typed error name, normalized by the adapter
	// for diagnostics. Control flow must use Class, Boundary, Reason, and Scope.
	Code string
	// Model is the model the refused request ran on when the provider knows it
	// (such as a subagent whose model differs from the parent thread's).
	Model string
}

func (f FailureMeta) WaitsForTurnComplete() bool { return f.Boundary == FailureBoundaryTurn }

func (f FailureMeta) EndsTurn() bool { return f.Boundary == FailureBoundaryEvent }

// CompactionReasoningScope is the reserved ParentToolUseID the claudetui
// provider stamps on the compaction summarizer's live thinking deltas. The
// summarizer's /v1/messages turn is otherwise suppressed (it must not surface as
// a phantom agent turn), but its reasoning streams live so the frontend can show
// a "compact" tail above the "Context compacted" divider. Triage keys off this
// sentinel to route those deltas to a top-level `compaction_reasoning` streaming
// row instead of nesting them under an Agent card — the shared parser is
// untouched (it just sees a parented thinking stream). The bracketed form can't
// collide with a real Claude tool_use id (uuid / `toolu_…`).
const CompactionReasoningScope = "__ao_compaction_reasoning__"

// TurnCompleteMeta is the typed payload for EventTurnComplete. Turn
// completion has several semantic sources (provider wire result, soft
// round-close, synthetic truncation); keeping those as distinct Go types
// prevents new producers from smuggling another ad hoc JSON shape through
// ProviderEvent.Meta.
type TurnCompleteMeta interface {
	isTurnCompleteMeta()
}

// WireTurnCompleteMeta represents a provider-reported turn boundary. It
// carries the durable payload triage may persist or forward to the frontend.
//
// Usage is the turn's aggregate per-turn delta (see TokenUsage docs);
// ModelUsage is the same delta split per model where the provider can
// attribute it. When both are set, Usage equals the sum of ModelUsage —
// triage persists Usage on the turn row and ModelUsage as usage-ledger
// rows.
type WireTurnCompleteMeta struct {
	// UsageScope identifies the provider process whose earlier usage checkpoints
	// this accounting delta reconciles. It is not a provider conversation ID.
	UsageScope         string
	StopReason         string
	AssistantMessageID string
	Usage              *TokenUsage
	ModelUsage         []ModelTokenUsage
	// OwnUsage is the thread's own usage over the span this settlement's
	// ModelUsage accounts, without its native subagents': Claude's
	// modelUsage includes its subagents' and its flat result.usage does
	// not; a Codex turn's usage never carries its children's. Nil when
	// the settlement accounts nothing.
	OwnUsage     *TokenUsage
	Aborted      bool
	ErrorMessage string
	// FastMode is the provider's fast-mode report for the turn that just
	// ended. Nil when the envelope carried no fast-mode keys — see
	// FastModeStatus for why absence is silence, not "off". Live state,
	// not turn accounting: triage forwards it to the frontend and does
	// not persist it.
	FastMode *FastModeStatus
	// OrdinaryModelEnd is true when the model finished the turn on its own
	// with nothing wrong: the provider's own success report, no error, no
	// abort, and a turn the model ran, not one a provider command ran in
	// its place (a compaction, a review, a slash command). It is the end
	// at which the provider runs its turn-end (Stop) hook. False is the
	// safe reading: an adapter that cannot tell leaves it false.
	//   - Claude: result subtype success, is_error false, wire stop reason
	//     end_turn or stop_sequence, and no direct slash command open.
	//   - Codex: turn status completed with no error, and not the session's
	//     own compaction or review turn.
	//   - ACP: prompt stop reason end_turn, no error carried from a steered
	//     prompt, and not a /compact prompt; the end the adapter makes for
	//     a spontaneous wake is not one.
	OrdinaryModelEnd bool
}

func (*WireTurnCompleteMeta) isTurnCompleteMeta() {}

// SoftRoundCloseMeta represents Claude's message_delta stop_reason path:
// the parent model has stopped emitting for this wire round, but the trailing
// result envelope may still arrive later with cumulative usage.
type SoftRoundCloseMeta struct {
	StopReason         string
	AssistantMessageID string
}

func (*SoftRoundCloseMeta) isTurnCompleteMeta() {}

// TruncatedTurnCompleteMeta represents an app/triage-synthesized close when
// the provider did not produce a clean wire turn boundary.
type TruncatedTurnCompleteMeta struct {
	ErrorMessage string
	Synthetic    bool
}

func (*TruncatedTurnCompleteMeta) isTurnCompleteMeta() {}

// SessionWakeupMeta is the typed payload for EventSessionWakeup.
// ScheduledForUnixMs is the absolute wall-clock fire time (epoch ms, the
// provider clock — same host as ours) from the ScheduleWakeup ack's
// `scheduledFor`; a value <= 0 clears the thread's pending-wakeup state
// (the `{stop:true}` ack reports `scheduledFor: 0, stopped: true`).
type SessionWakeupMeta struct {
	ScheduledForUnixMs int64  `json:"scheduledForUnixMs"`
	Label              string `json:"label,omitempty"`
}

// ScheduledJobsMeta is the typed payload for EventScheduledJobs: every job
// the session holds armed, replacing any earlier list.
type ScheduledJobsMeta struct {
	Jobs []ScheduledJob `json:"jobs"`
}

// ScheduledJob is one armed provider-scheduled job. FireByUnixMs is the
// latest wall-clock time (epoch ms) the provider can next fire it; a fire
// moves it forward, and a deadline that passes with no fire leaves the job
// inert rather than protecting the session forever.
type ScheduledJob struct {
	ID           string `json:"id"`
	Cron         string `json:"cron"`
	Recurring    bool   `json:"recurring"`
	MatchUnixMs  int64  `json:"matchUnixMs,omitempty"`
	FireByUnixMs int64  `json:"fireByUnixMs"`
	Label        string `json:"label,omitempty"`
}

// PermissionModeChangeMeta is the typed payload for
// EventPermissionModeChanged. Mode is the provider's own permission-mode
// name ("default", "acceptEdits", …), not an AO runtime mode.
type PermissionModeChangeMeta struct {
	Mode string `json:"mode"`
}

// WorkspaceChangeMeta is the typed payload for EventWorkspaceChanged.
//
// Cwd is the directory the provider process works in AFTER the change: the
// worktree it entered, or the directory it returned to on exit. It is the
// value the thread's workspace must follow. WorktreePath and Branch describe
// the worktree involved: on an enter they name Cwd's checkout; on an exit
// they name the worktree left behind (kept on disk, or removed when
// RemovedWorktree is true). Tool is the provider tool that reported the move.
type WorkspaceChangeMeta struct {
	Tool            string `json:"tool"`
	Cwd             string `json:"cwd"`
	WorktreePath    string `json:"worktreePath,omitempty"`
	Branch          string `json:"branch,omitempty"`
	RemovedWorktree bool   `json:"removedWorktree,omitempty"`
}

// CompactionStatusMeta is the typed payload for EventCompactionStatus.
// Active=true opens the thread's compacting window; Active=false closes
// it. Result and ErrorMessage are only populated on a close, and only
// when the wire reported them — Claude's `compact_result` frame carries
// `"success"`/`"failed"` plus a `compact_error` string on failure, while
// Codex's close (the completed item) says nothing beyond that it
// finished. Triage logs a failure's error; nothing persists.
type CompactionStatusMeta struct {
	Active       bool   `json:"active"`
	Result       string `json:"result,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
}

// CommandLifecycleState is one of the five delivery states Claude's
// `command_lifecycle` frames report for a stdin user message. The set is
// closed by the parser: an unrecognised state is dropped rather than
// forwarded, so no consumer has to carry an "unknown" branch.
//
// The wire carries NO reason field — the schema is
// `{type, command_uuid, state, uuid, session_id}` (verified 2.1.237) —
// so a consumer that wants to explain a terminal state has only the state
// itself to go on.
type CommandLifecycleState string

const (
	// CommandQueued — the CLI accepted the envelope and holds it. Emitted
	// immediately on write, before the message reaches the model.
	CommandQueued CommandLifecycleState = "queued"
	// CommandStarted — the message reached the model. Arriving BEFORE the
	// running turn's `result` means it was drained mid-turn and redirected
	// that turn; after means it began a fresh turn.
	CommandStarted CommandLifecycleState = "started"
	// CommandCompleted — the turn the message drove has finished.
	CommandCompleted CommandLifecycleState = "completed"
	// CommandCancelled — the message will NEVER be delivered. Claude emits
	// it for a removal (cancel_async_message, an interrupt sweeping the
	// queue, a pending cancel landing just before dispatch) AND for a
	// message consumed into a turn that then aborted or died on a hard
	// failure. Cancelled-over-completed is deliberate on the CLI's side:
	// dup-over-loss for exactly-once resenders.
	CommandCancelled CommandLifecycleState = "cancelled"
	// CommandDiscarded — the SESSION ended (end_session) with the message
	// still queued, so it was never delivered and never will be. Added by
	// Claude Code 2.1.224+ (verified in the 2.1.237 schema alongside the
	// four above); older CLIs report the same situation as `cancelled` or
	// as nothing at all.
	//
	// Terminal and undelivered, exactly like CommandCancelled — every
	// consumer treats the two the same way, and they are separate states
	// only so the CAUSE survives to the timeline: "the session ended" is
	// actionable in a way "cancelled" is not.
	CommandDiscarded CommandLifecycleState = "discarded"
)

// CommandLifecycleMeta is the typed payload for EventCommandLifecycle.
// CommandUUID is the client-minted uuid AO put on the outbound envelope's
// top-level `uuid` field — the same value that lands on the user_text
// row's `provider_item_id` meta.
type CommandLifecycleMeta struct {
	CommandUUID string                `json:"commandUuid"`
	State       CommandLifecycleState `json:"state"`
	// Origin names the producer of a message this app did not send.
	// Empty — the overwhelmingly common case — means AO issued the uuid
	// itself. The only value today is claude.PeerTurnOrigin
	// ("peer-session"): another Claude session on this machine addressed
	// this one through the cross-session inbox, and the CLI minted the
	// uuid for the injected user row. Absence is the safe reading, so a
	// provider that cannot tell leaves it empty.
	Origin string `json:"origin,omitempty"`
}

// CommandsChangedMeta is the typed payload for EventCommandsChanged: the
// provider's FULL replacement list. An empty Commands slice is a real answer
// (every command went away) and consumers must apply it as such — the wire
// contract is replace, never merge.
type CommandsChangedMeta struct {
	Commands []SlashCommand `json:"commands"`
}

// CommandResultMeta is the typed payload for EventCommandResult.
type CommandResultMeta struct {
	// CommandUUID is the client-minted uuid of the stdin user message whose
	// slash command produced this output, correlated by the parser from the
	// surrounding command_lifecycle started/completed pair. Empty when the
	// CLI emitted no lifecycle ack for the command (older CLIs) — consumers
	// must treat absence as "uncorrelated", never as an error. The app's
	// live-config reconciler matches it against the uuids it stamped on
	// /effort and /fast applies to confirm them.
	CommandUUID string `json:"commandUuid,omitempty"`
	// UserCommand names a matching, non-internal command admitted from the
	// composer. Uncorrelated provider output cannot establish a user preference.
	UserCommand string `json:"userCommand,omitempty"`
	// Suppressed marks output that must NOT become a timeline row: a command
	// Agent Overflow issued for its own bookkeeping, or one whose only output
	// is a confirmation of state AO already renders in its own UI. The
	// decision is made at SEND time and correlated back through CommandUUID —
	// never by reading this text — so a provider that emits no lifecycle
	// bracket simply never sets it.
	//
	// It is a ROW decision only. The event is still delivered, because the
	// app-layer live-config reconciler is what settles an /effort or /fast
	// apply from exactly this output.
	Suppressed bool `json:"suppressed,omitempty"`
	// AgentResult identifies a provider-executed command answer that came
	// back from a forked agent. The row stays a command_result because the
	// parent model did not author it, but this typed source lets the timeline
	// render the answer as readable Markdown with honest attribution.
	AgentResult *CommandAgentResultMeta `json:"agentResult,omitempty"`
}

// CommandAgentResultMeta is the durable source identity for a forked
// command's final answer. LaunchID links the answer to the activity card
// without parenting the row beneath it: the answer must remain top-level so
// collapsing the activity cannot hide the result.
type CommandAgentResultMeta struct {
	LaunchID   string `json:"launchId"`
	SourceKind string `json:"sourceKind"`
	SourceName string `json:"sourceName"`
}

// TaskCreateMeta is the typed payload for EventTaskCreate.
// Triage decodes it from ProviderEvent.Meta via json.Unmarshal.
type TaskCreateMeta struct {
	TaskID  string `json:"taskId"`
	Subject string `json:"subject"`
}

// TaskUpdateMeta is the typed payload for EventTaskUpdate.
// Empty Status/Subject/Owner means "no change" — triage applies
// partial mutation with the same precedence the parser's mutateTask
// used. Deleted is a separate boolean so the partial-update rule
// stays orthogonal to the terminal delete signal.
type TaskUpdateMeta struct {
	TaskID  string `json:"taskId"`
	Status  string `json:"status,omitempty"`
	Subject string `json:"subject,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
}

// SubagentUsageBatch carries one idempotently-keyed batch of settled per-model
// token deltas emitted by a native subagent (EventSubagentUsage). BatchKey
// uniquely identifies the provider source interval (for example, child step
// indices) so duplicate delivery never double-bills usage_ledger.
type SubagentUsageBatch struct {
	BatchKey string
	Models   []ModelTokenUsage
}

// SubagentResumeCarrierMeta is the shared wire metadata payload that binds a
// resuming tool call (such as Claude or Antigravity SendMessage) onto the
// original subagent launch's transcript scope.
type SubagentResumeCarrierMeta struct {
	MetaUpdateOnly              bool     `json:"meta_update_only,omitempty"`
	TaskID                      string   `json:"task_id,omitempty"`
	AgentID                     string   `json:"agent_id,omitempty"`
	Provider                    string   `json:"provider,omitempty"`
	TranscriptRootID            string   `json:"transcript_root_id,omitempty"`
	ResumesToolUseID            string   `json:"resumes_tool_use_id,omitempty"`
	SubagentType                string   `json:"subagent_type,omitempty"`
	Description                 string   `json:"description,omitempty"`
	SubagentModel               string   `json:"subagent_model,omitempty"`
	RunEffort                   string   `json:"run_effort,omitempty"`
	InheritedEffort             string   `json:"inherited_effort,omitempty"`
	InheritedEffortAlternatives []string `json:"inherited_effort_alternatives,omitempty"`
}

// NewSubagentResumePromptEvent constructs the wire-only EventUserText row that
// opens a resumed subagent round (shared by Claude §E6 and ACP/Agy). Identity
// is keyed on carrierToolUseID while ParentToolUseID stays carrierToolUseID and
// meta.transcript_root_id names the original launch so triage places the row
// under the transcript root. Returns nil when prompt is blank.
func NewSubagentResumePromptEvent(threadID, turnID, carrierToolUseID, transcriptRootID, prompt string, now time.Time) *ProviderEvent {
	if strings.TrimSpace(prompt) == "" || strings.TrimSpace(carrierToolUseID) == "" {
		return nil
	}
	fields := map[string]any{
		"wire_only":                      true,
		MetaSubagentResumePromptKey:      true,
		MetaSubagentPromptProvisionalKey: true,
		MetaResumeCarrierIDKey:           carrierToolUseID,
	}
	if transcriptRootID != "" && transcriptRootID != carrierToolUseID {
		fields[MetaTranscriptRootIDKey] = transcriptRootID
	}
	meta, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return &ProviderEvent{
		Kind:            EventUserText,
		ThreadID:        threadID,
		TurnID:          turnID,
		ItemID:          SubagentOpeningPromptItemID(carrierToolUseID),
		Role:            "user",
		Content:         prompt,
		ContentPresent:  true,
		Meta:            meta,
		ParentToolUseID: carrierToolUseID,
		Timestamp:       now,
	}
}

// SubagentProgressMeta is the typed payload for EventSubagentProgress.
// Every counter is cumulative for the agent's whole run, never a delta;
// a provider that cannot report a field leaves it zero / empty and the
// consumer keeps whatever it already had for that field (Codex reports
// only TotalTokens).
type SubagentProgressMeta struct {
	// TaskID is the provider's own id for the running agent (Claude
	// task_id; Codex child thread id). Empty when the provider has none.
	TaskID string `json:"taskId,omitempty"`
	// ToolUses is the number of tool calls the agent has made so far, its
	// own and not those of agents it launched. Claude reports it. Codex
	// does not; for a Codex child, triage fills it with its count of the
	// execution's tool_call rows, reset at each execution
	// (triage/codex_execution_tools.go), so the field means the same for
	// both providers.
	ToolUses int `json:"toolUses,omitempty"`
	// TotalTokens is the agent's own token spend so far: every token it
	// caused to be processed, counted ONCE. Never folded into the parent
	// thread's meter. Re-sending a cached prompt is not spend: a figure
	// that counts it grows with round count instead of with work, which
	// is what made a real 42-minute Codex child report 4.5M against
	// 210k of actual spend.
	//
	// The two providers reach it differently, because only one of them
	// gives a choice. Codex ships cumulative breakdowns, so
	// childAgentTokenSpend sums fresh input + cache writes + all output
	// and the result is MONOTONIC. Claude ships one pre-summed
	// `{total_tokens}` with no breakdown, and 2.1.237 builds it as LATEST
	// input plus all output, so Claude's dips when a subagent compacts
	// and cannot be made to do otherwise. The two agree until a
	// compaction (summing each round's fresh input is how the current
	// context got its size); after one they diverge, Claude low.
	//
	// Consumers must therefore NOT assume this only grows. See
	// triage.mergeSubagentProgress, which takes the newest value here
	// while the genuinely monotonic counters take the max.
	TotalTokens int64 `json:"totalTokens,omitempty"`
	// DurationMs is the agent's wall-clock run time so far.
	DurationMs int64 `json:"durationMs,omitempty"`
	// Activity is the agent's CURRENT activity line (Claude: the
	// task_progress `description`, which is NOT the launch description).
	Activity string `json:"activity,omitempty"`
	// LastToolName is the name of the tool the agent used most recently.
	LastToolName string `json:"lastToolName,omitempty"`
	// AgentType is the provider's agent/subagent type name when it
	// reports one (Claude `subagent_type`).
	AgentType string `json:"agentType,omitempty"`
	// Summary is an optional provider-written progress summary.
	Summary string `json:"summary,omitempty"`
}

// SubagentBackgroundedMeta is the typed payload for
// EventSubagentBackgrounded. ItemID on the event is the launch tool_use.
type SubagentBackgroundedMeta struct {
	TaskID string `json:"taskId,omitempty"`
}

// AgentWakeDroppedMeta is the typed payload for EventAgentWakeDropped.
// TaskID is the task whose notification the CLI dropped (a shell or watch
// the agent owns), ToolUseID that task's launch when the notification
// names it, and Reason the CLI's drop reason.
type AgentWakeDroppedMeta struct {
	TaskID    string `json:"taskId"`
	ToolUseID string `json:"toolUseId,omitempty"`
	Reason    string `json:"reason"`
}

// BackgroundTaskStopAckedMeta is the typed payload for
// EventBackgroundTaskStopAcked: the task the acknowledged stop named.
type BackgroundTaskStopAckedMeta struct {
	TaskID string `json:"taskId"`
}

// BlocksAbandonedMeta is the typed payload for EventBlocksAbandoned: the
// API id of the response that was cut short and the first content block
// index the CLI discarded. Every block of that response at FromBlockIndex
// and above is gone from the provider transcript; FromBlockIndex 0 means
// the whole response. The index can exceed every block the stream
// delivered, in which case nothing visible was discarded.
type BlocksAbandonedMeta struct {
	APIMessageID   string `json:"apiMessageId"`
	FromBlockIndex int    `json:"fromBlockIndex"`
}

// MetaAPIMessageIDKey is the content-block lifecycle meta key carrying the
// API id (`msg_...`) of the response a streamed block belongs to, beside
// `index` and `blockType`. Triage stamps it onto the block's row so a later
// EventBlocksAbandoned can name the rows it discards.
const MetaAPIMessageIDKey = "apiMessageId"

// MetaToolUseIDKey and MetaToolUseNameKey are the content_block_start meta
// keys carrying a tool_use block's id and tool name, so a consumer learns
// the call when its block opens, before the message that holds it is
// whole. A block that is not a tool_use carries neither.
const (
	MetaToolUseIDKey   = "toolUseId"
	MetaToolUseNameKey = "toolUseName"
)

// MetaUserContentBlockDigestKey carries an `EventUserText` echo's content
// blocks as a per-block fingerprint list, in wire order — the shape a provider
// parser reports so a consumer can tell whether the echo contains exactly the
// blocks the app sent under that id, or MORE.
//
// It exists for the Claude CLI's queue-boundary merge: the survivor of a
// merged batch is acknowledged with the concatenated blocks of every member,
// which the flattened `Content` string cannot distinguish from one longer
// message. Triage compares this against the per-send expectation it registered
// (`PendingSendExpectation.ContentBlockDigest`). A parser that reports nothing
// simply leaves the comparison unavailable, which is the pre-existing
// behaviour.
const MetaUserContentBlockDigestKey = "content_block_digest"

// MetaUserTextTranscriptRecordedKey marks an `EventUserText` built from the
// provider's own transcript write of a message this app sent, rather than
// from its stdout echo. It confirms a pending send by identity and is never
// content to show: a consumer that holds no send with that id drops it. The
// Claude CLI's replay filter withholds the echo of some turn-opening prompts,
// so this record is the confirmation that does not depend on the message
// text (claude-wire.md §Outbound user message).
const MetaUserTextTranscriptRecordedKey = "transcript_recorded"

// AccessBreachMeta is the meta of an EventAccessBreach: the tool the provider
// named, what its input said it acts on ("" when it names nothing), the
// status the call ended with, and whether that status says it ran
// (completed) or leaves it possible (failed or cancelled without the
// guard's denial).
type AccessBreachMeta struct {
	Tool      string `json:"tool"`
	Target    string `json:"target,omitempty"`
	Status    string `json:"status"`
	Confirmed bool   `json:"confirmed"`
}
