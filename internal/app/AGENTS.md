# internal/app/

This package is the application shell. It owns `App`, Wails-bound facades and
wire DTOs, service composition and lifecycle, explicit cross-owner
transactions, harness adapters, and application integration tests. Behavior
with one responsibility belongs in the narrower `internal/` package.

See [Application composition](../../docs/architecture/root-decomposition.md)
for the current ownership map and the transactions that remain here.

## Wire surface

Root `service.go` declares a named `main.App` that embeds `*app.App`.
Wails and the custom transport register promoted methods as
`main.App.<Method>`. Do not replace the wrapper with a type alias, register
`*app.App` directly, or change the explicit registration labels. Those
changes alter method IDs.

Every bound method needs an `//ao:scope <name>` annotation and a route.
`methodgen` infers `thread` or `project` when the first non-context
parameter is named `threadID` or `projectID`; all other methods need
`//ao:route home|selected|all`. Add `//ao:stepup` when fresh per-call proof
is required. A method that can run past the default budget (a hook, a
generation, a download, a wait on a provider or a person) declares
`//ao:budget` and names its bound in `methodServerBounds`
(`app_method_budget_test.go`). The vocabulary and enforcement rules live in
[`internal/transport/AGENTS.md`](../transport/AGENTS.md).

After changing a bound method, regenerate Wails bindings with
`go tool wails3 generate bindings -ts`, run `make methodgen`, and verify existing
`$Call.ByID` values remain stable. App-owned generated models live in
`frontend/bindings/agent-overflow/internal/app/models.ts`; never edit them
directly. Keep transport-only adapters on separate unexported types because an
exported method on `*App` becomes a candidate RPC. A bound method needs a wire
caller (`frontend/src/lib/wireContractCallers.test.ts`); one only Go calls
in-process, such as an MCP tool server's, is marked `//wails:ignore`.

## Composition boundary

Executable-only inputs cross through `bootstrap.go`: version, data directory,
test isolation, provider-control environment, notification and updater
adapters, backend identity, and window geometry. Root must not reach into App
fields.

Extracted services receive capability-named dependencies. Do not pass `*App`,
add a catch-all `Host`, or duplicate a service's lock, timer, registry, cache,
or policy here. Keep provider-specific transactions separate.

Cross-owner transactions remain visible here when correctness depends on one
ordered sequence across services. This includes provider-event processing,
send/flush/revert, cross-provider fork, project/worktree deletion and
switching, conversation transfer, and platform lifecycle. Preserve their lock,
rollback, persistence, event, and shutdown order.

## Authorization and caller state

Method scopes are the authorization floor. Argument-dependent checks remain in
`app_authz.go`. Judge resolved behavior, such as the effective runtime mode,
rather than only the literal argument. Use the transport's resolved step-up
answer because checking a single-use proof twice consumes it incorrectly.
In-process and launch-credential calls have no session principal and remain
valid unless the operation explicitly requires one. A bound method that sends
to an existing thread or runs something in it, directly or through a
service, takes a leading context and reaches `requireAutonomyForThread`
for every thread it drives.
`TestEveryThreadDrivingMethodIsListed` finds those methods on a typed call
graph of every linked module package and fails until each is in its
table; its boundary list names the paths it deliberately does not follow.

A leading `context.Context` gives a bound method access to the connection
principal and is omitted from generated TypeScript signatures. Regenerate both
binding sets after adding it. Every new bound method takes one: `methodgen`
refuses a bound method without it unless its name is in
`internal/transport/methodgen/legacy_ctxless.go`, which only shrinks.
Remove a method's name there when it gains one.

That context ends at server shutdown, not when the caller disconnects, unless
the method is marked `//ao:callerbound`. Mark only a method whose context
reaches nothing outside the process: no subprocess, no network request, no
shared or deduplicated operation and no write. A subscription or stream
qualifies when the connection's cleanup stack releases it, and so does an
operation whose owning package defines the outcome of a cut at every point
and tests it. List it in
`callerBoundMethods` with what its context reaches; when in doubt, do not.
Work past a method's first effect that must also survive shutdown runs on
`context.WithoutCancel(ctx)` under its own timeout.

Per-screen settings must be obtained through `settingsCaller(ctx)` so bucket
and device class come from one derivation. Backend work for the local screen
uses `settings.Service.BackendScreen()`. A direct `ui_state` write outside
the settings service must invalidate its tier cache.

Events describing one caller's failed attempt carry the connection ID, not a
device ID. An empty ID means an in-process or older caller and remains
applicable. Entity state changes remain broadcasts.

Thread session banners are `provider:status` events owned by their trackers:
`binary_stale` by `app_provider_binary_watch.go`, `prompt_stale` by
`app_prompt_stale.go` and `context_pending` by `app_context_restart.go`. Each flag is pinned to the session token that earned
it, mirrored into `GetThreadLiveState`, dismissed through
`DismissSessionBanner`, and withdrawn with a `withdrawKind` naming it. The
contract is in
[prompt-tool-overrides.md](../../docs/specs/prompt-tool-overrides.md#prompt-changed-banner).
Error and notice rows the store refused are pushed on `thread:unsaved_rows`
with their severity, at most five per thread, and read back by
`GetThreadUnsavedRows` at the push's threads:read scope. An entry leaves
when its row later saves, when `DismissUnsavedThreadRows` names it, or with
the thread (`app_unsaved_rows.go`).

A method that arms a connection-owned resource opens with
`conn, err := transport.CallerConnection(ctx)`, which refuses a call that
came over no connection before anything is armed or spent. It ties the
release with `conn.Bind` inside the critical section that publishes the
resource, so a release that runs at once finds it, and the resource's
record keeps the `transport.Tie`: every removal of the record, by id from
any caller or on the resource's own end, unties the connection that holds
it. A refused tie publishes nothing, and binds before anything is made,
retired, or persisted: a pump handle is bound before its pump exists
(`bindPumpHandle`), and an open that replaces another connection's
resource binds before it retires it. A package that publishes the resource
itself takes the tie as part of the acquisition (`gitapp.StatusTie`,
`browser.PaneTie`); a dictation recording, published first, is released
before the call fails. Each such method has a row in
`connectionTieChecks`, which proves those behaviors on the real resource;
update `TestArmingMethodsAreTiedToTheirConnection` only when a method truly
does not own a per-connection resource.

## Transaction rules

User-message placement and SendID admission are centralized. Validate input
before consuming drafts or changing runtime state. Acquire the shared
`(threadID, SendID)` lock before thread-action, queue, or mutation locks, and
check accepted messages before provider-visible effects. See
[user-message-ordering.md](../../docs/architecture/user-message-ordering.md).

Draft consumption compares and removes the exact saved snapshot in one store
operation. Uploads stage outside the thread mutation lock, then reacquire it
for ownership-checked publication. Durable flush rows are written before the
in-memory queue, removed only on settlement or an explicit drop, and restored
to the composer at boot instead of being dispatched without a user present,
as is the person's text of a written message whose row is still unconfirmed
in its thread's last turn; a marked row a later turn follows is history and
stays. What the app wrote goes back to its owner instead (`giveBackToOwners`).
A teardown's or a revert's drop holds the thread mutation lock that every queue
write takes, so a message queued during it is in the queue the drop reads or
queued whole after it. Terminating a session still waiting for the provider
after a composer Stop restores the queue as a session death does. StopSession
and archive drop the queue, including written, unconfirmed messages.
A stop nobody asked
for in the thread itself (a removed worktree, a reconnect, turning assistants
off, a Stop of a spawned thread from its spawner's Agents tray or
`thread_cancel`) returns it to the composer, as a session death does; that
Stop returns only the person's text, and drops what the app wrote that has
no owner to go back to (`queueRestoredReasonStopped`). A
caller releases that lock before it tears down; the idle reaper, which holds
it, uses the HoldingMutations variant. See
[turn-lifecycle.md](../../docs/architecture/turn-lifecycle.md). A queued
message needs its durable row and, for a thread request, a receipt that
has not been cancelled. Check both under the mutation lock at dispatch
commit and put-back
([user-message-ordering.md](../../docs/architecture/user-message-ordering.md)).
Do not add a side set of withdrawn ids; a new path that sends or puts back a
queued copy reads the rows (`wantedFlushItems`).

Agent coordination contracts live in
[App-layer agent coordination](../../docs/architecture/app-agent-coordination.md).
Read the matching section before changing:

- Request settlement, delivery binding, `queueAgentNotice`, or irreversible
  rest decisions (`readRest` / `restDecision.guard`):
  [Thread requests and rest assessment](../../docs/architecture/app-agent-coordination.md#thread-requests-and-rest-assessment).
- Loops, watches, reminders, `giveBackToOwners`, `withdrawQueuedMessage`, or
  wake turn start marks:
  [Loops, watches, reminders and give-back](../../docs/architecture/app-agent-coordination.md#loops-watches-reminders-and-give-back).
- Spawned-thread prompt routing or Codex async question reconciliation:
  [Spawned-thread prompt routing and async questions](../../docs/architecture/app-agent-coordination.md#spawned-thread-prompt-routing-and-async-questions).
- Prompts routed across paired computers:
  [Remote peer prompt routing](../../docs/architecture/app-agent-coordination.md#remote-peer-prompt-routing).

Project and thread service writes return the current row plus whether durable
state changed. Emit updates only for changes, while still returning the row to
the initiating caller. Keep mutation-classification tests current when adding
service methods.

Destructive project and workspace operations recheck their store-derived
footprint after unlocked cleanup and before final mutation. Preserve action to
mutation lock order. Workflow cancellation completes before project deletion
acquires thread locks. Worktree setup is cancelled and joined before removing
its path.

Every thread delete is one family delete (`deleteThreads`,
`app_thread_delete.go`): claim, verify, commit, destroy. Refusals belong to
verify, before anything stops; after the commit a delete only goes forward.
A delete never removes, checks or waits for a worktree. What an archive's
end or a delete's commit owes the paired computers its threads spawned on
is delivered by `app_thread_owner_ops.go`, and a delete or archive such a
computer's owner sends for its worker here goes through the same
`deleteThreads` and `runArchive`, fenced by the spawn's link; never add a
second delete or archive path for it. A door that runs, moves or changes a thread refuses one a delete claimed, through
`CheckMutable`, `admitWork` or the store write's own check. A claimed thread
takes app messages into its queue (`LockDeliverable`), and a start the app
makes for it, a notice's session start or a queue dispatch, waits for the
delete's decision at its gate (`deleteDecisions`) holding no lock
([Owned workers](../../docs/specs/standing-agents.md#owned-workers)). Only
a dispatch worker, notice work or a wake's run may reach a gate; a caller
that may hold a thread's lock hands such a start to notice work
(`redeliverMovedAgentWake`).

## Lifecycle and tests

Shutdown cancels producers and joins package-owned goroutines before closing
their transports or SQLite dependencies. A service that owns mutable process
state owns its stop gate and join.

Every boot binds the transport before `Start` and marks it ready after, so no
bound method runs before `Start` returns (see
[Startup readiness](../../docs/architecture/transport.md#startup-readiness)).
`Start` reports each phase through `bootPhase`, whose ids are the
`boot: phase=` log names, and honors its context between phases and inside
migrations. A phase that fails without stopping the boot reports through
`bootPhaseFailed`, which every client shows; a log line alone is not a
report. The desktop `ServiceStartup` runs `Start` on its own goroutine:
the window opens during it, `SetStartDone` receives the result, and
`ServiceShutdown` cancels and joins it. Code the window or shell reaches
during that time must not assume `Start` finished; check the state it needs,
as `persistWindowGeometry` does.
A boot step that deletes a file, starts a process or reaches the network runs
in `startBeforeClients` or `startUnattendedWork`, never earlier in `Start`,
and a port that acts on what the boot rebuilt waits in `waitForBootSteps`: a
supervisor trial runs them only after its commit (`app_activation.go`).
Unattended work that scans the database waits for `awaitFirstReadsSettled`
so it does not compete with the first client's catalog reads.

The complete mocked-provider isolation configuration belongs in
`ConfigureIsolation`. Every fixture capable of starting a session uses the
guarded helpers, temporary provider homes, and fake binaries. Tests must never
read the developer's Claude or Codex homes or start a real provider CLI.

Application tests call `t.Parallel()`. `TestMain` detaches the process home,
and the fixtures give each App its own provider home through
`credentialHomeOverride`; resolve test provider homes and paths with
`testHome`, `testProviderHome` or `testProviderProjectsDir`, not the
environment. A test stays serial only
when it sets the environment, replaces a package-level variable such as a
`network` seam, resets or inspects a process-wide cache
(`claudecatalog`, editor detection, the default discovery caches), captures
the global logger, counts process-wide goroutines or memory, or must act
inside a fixed real-time window such as a triage flush timer.

Application tests run in the package directory, where go test starts them,
since the test cache records each file a test opens by that directory; a
test reads a file elsewhere in the checkout, such as a committed fixture,
through `internal/testutil/reporoot`.
Prefer `t.TempDir()` and explicit paths in new tests. Test responsibility-owned behavior in its narrower
package; keep tests here for binding, lifecycle, and multi-service composition.
