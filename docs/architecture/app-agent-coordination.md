# App-layer agent coordination

Cross-service contracts in `internal/app/` for agent thread requests, wake
supervision, give-back, and local or remote worker prompt routing. Read the
section matching the coordination path you are changing.

## Thread requests and rest assessment

Agent thread requests settle once. Every state change on a request or receipt
is conditional on the state it expects to find; a change that does not apply is
a lost race rather than an error.

- A settlement acquires the token's settle lock before writing, releases it
  before queue or provider work, and returns through one door
  (`app_thread_tools_settle.go`).
- A request between two threads on this computer settles its receipt and
  request in one store transaction (`SettleLocalThreadRequest`).
- A receipt binds to the turn its message entered (and to whether that turn
  opened for it, which is the only turn a cancel interrupts) only from triage's
  send-delivered hook or a send that opened its own turn
  (`bindRequestDelivery`). Messages handed to the provider wait for that
  binding because Claude can hold a message for a later turn.
- A message consumed by a turn without an echo binds when that turn's end is
  read (`bindUndeliveredReceiptToTakingTurn`). Because triage reports each
  delivery and echo once, a failed binding or owner confirmation write is
  retained and retried; every reader treats a kept binding as that turn
  (`deliveredReceiptLocked`), and an echoed message is never given back
  meanwhile (`app_thread_tools_bookkeeping.go`).
- One target thread's turn- and session-end settling passes decide one at
  a time (`threadRequestEndLock`). A Claude turn ends twice, at the model's
  end and at its result; a turn that answered several requests settles
  them in one pass, so its callers are told once. A pass delivers what it
  settled after it releases the lock, so a slow delivery does not hold a
  later pass's decisions.
- A cancel arms its delivery wait only inside the settlement it wins.
- A wake (`app_thread_tools_wake.go`, `app_thread_tools_wake_message.go`)
  writes its durable queue row and every answered request's delivery mark in
  one store transaction.
- Every message the app writes into a thread for another caller goes through
  `queueAgentNotice` (`app_agent_notice.go`). It is accepted once queued
  without taking the action lock, and any needed session start runs afterward
  on joined notice work. Failure notifies once per failure run, writes the
  error row, and retries on a later loop or watch fire.
- Settling runs off the provider event worker because it can stop or start a
  session, and a stop drains that worker's queue.
- Irreversible rest decisions (a held request settling `finished` via
  `heldThreadAtRest`, or the retention sweep clearing a spawn via
  `sweepThreadRequestsBefore`) read their subtree's sources (`readRest`,
  `app_thread_rest_assess.go`) and pass `restDecision.guard` to the store
  write. The guard re-reads durable sources inside the write transaction and
  compares each reached thread's revision.
- Every owner of an in-memory rest source bumps the thread's revision after
  each change (`noteThreadRestChange`), or at the in-memory mark under the
  marking lock when the durable row commits later (such as a turn opening in
  triage). Nothing the guard calls may acquire a store connection or an
  owner's lock.
- New durable rest sources belong in `threadRestSourcesSQL`, joined there to
  whatever identifies the thread, not in a memory copy. `liveWorkers` and the
  `open_below_*` marks exist only for rows, frames, summaries, and Stop All
  selection.

## Loops, watches, reminders and give-back

Loops and watches share one sweep across `app_agent_wakes.go` (registration and
lifecycle), `app_agent_wake_runs.go` (runs and boot recovery),
`app_agent_wake_registry.go` (run registry), `app_agent_watch_process.go`
(watch script and process), `app_agent_watch_failure.go` (failure episodes and
notices), `app_agent_wake_delivery.go` (queueing), `app_agent_wake_render.go`
(rendering), `app_agent_wake_teardown.go` and `app_agent_wake_parts.go`
(session-end give-back), `app_agent_give_back.go` (owner give-back),
`app_standing_agents.go` (assistant records, creation and handoff), and
`app_agent_wake_rows.go` (background tray reads, Wake now, and Cancel). The
product contract lives in
[standing agents](../specs/standing-agents.md#wake-supervisor).

- Every write to a loop, watch, or reminder row emits `thread:wakes_changed`
  with the current row (`emitAgentWakeChanged`, `emitThreadReminderChanged`).
- Wake now goes through `fireAgentWake` or `fireThreadReminder`, never a
  separate delivery path.
- The Agents segment's reads, stops, and change frames live in
  `app_thread_agent_rows*.go` and `app_thread_agent_incoming.go`. Stopping a
  spawned thread (by the user or by its spawner's `thread_cancel`) brings it
  to rest via `restThreadHere` (`app_thread_rest.go`) on its owning computer,
  sharing archive's capture and stop sequence.
- Loop and watch wakes are data, not user-authored text. One still queued at
  boot or left unconfirmed after a session ends never returns to the composer;
  its row records `not delivered`. An outside `thread send` follows the same
  rule with a notice in its thread.
- Unreached request answers, reminders, remote job completions, and spawner
  answers to worker async questions return to their owners through
  `giveBackToOwners` across End Session, archive, revert, session end, failed
  Codex resend, and boot recovery, whether queued or handed to the provider
  unconfirmed.
- Messages removed from the queue before the agent read them (Incoming
  withdrawal, rest, archive, handoff, loop cancel) return to their owner via
  `withdrawQueuedMessage`, dispatched by send-id root; any new root in
  `appSendIDRoots` needs an owner there.
- Provider echoes confirm owner delivery marks via `confirmOwnedDeliveries` on
  triage's `RouterConfig.FlushSendConsumed`. Completions returned by session end are
  paced on `completionRedelivery`.
- Messages Claude joined from user text and app parts are split by the
  recorded lengths (`agentmeta.JoinedPart`) so only user text goes back to the
  composer (`agentPartsNotTakenIn`). Another thread's request returns to its
  queue (`giveBackRequest`) at session end, and teardown does the same before
  dropping the queue (`returnRequestsAtTeardown`). Owned-message outcomes
  apply only after restore commits (`settleNotTakenIn`); a failed restore
  requeues them whole.
- A turn only loop and watch wakes and one-shot reminders started
  (`usermessage.AllScheduled`) withdraws no notification at
  its start (`notify.ThreadResumed.Wake`). Its mark comes from what the
  provider delivered into the turn before it opened (`SendDelivery.Members`,
  `noteAgentTurnIntake`), else from the dispatch that started it
  (`noteAgentWakeDispatch`); `tapAgentWakeTurns` maintains the marks on the
  emit funnel ahead of the notification tap (`runEmitTaps`), all in
  `app_agent_wake_starts.go`. The turn's end is an ordinary turn's end:
  only a posts turn ended with `thread_quiet` is quiet (triage
  `turnIsQuiet`). A wake's own user row is not thread activity
  (`usermessage.AllWakes` in triage's `userTextCountsAsThreadActivity`).

## Spawned-thread prompt routing and async questions

A spawned thread's prompts are stamped with their route to its spawner by
triage (`RouterConfig.PromptRoute`), delivered and settled in `app_worker_prompts.go`,
and answered in `app_worker_prompts_answering.go` on one serial queue off the
emit path so a resolution cannot overtake its delivery.

- Triage's `RoutedTo` is the single record of a live prompt's route; the
  registry follows its announcements.
- A prompt whose wake cannot reach the spawner (failed delivery, session end
  while unconfirmed, cleared queue) stays routed there while the worker is
  owned and still routes to that spawner, parked until the spawner's next turn
  starts (`parkWorkerPrompt`, `redeliverParkedPrompts`). Any other prompt is
  rejected (`triage.RejectPrompt`, or `rerouteAsyncQuestions` with `reject=true`
  for async questions): it moves to where the worker's prompts route now, or to
  the user when that is the same spawner.
- Every non-patch thread frame re-routes the thread's open prompts for its
  placement (`routeWorkerPromptsAgain`). Handoff, archive, and delete
  reconcile prompts routed to the changed thread (`reroutePromptsFrom`,
  `triage.ReroutePrompts`) so no prompt is left routed to an unavailable
  thread.
- Each token identifies one prompt occurrence (`triage.PromptRef`) and answers,
  settles, and releases only that prompt on the session that asked it.
- Codex async questions share this registry, but outlive triage's session
  state. Their route lives in `app_worker_prompts_async.go`, reconciled from
  the store on question changes, non-patch thread frames, and moves away,
  never at boot: questions not recorded during the current app run belong to
  the user via `store.AsyncQuestionGroup.AskedThisRun` rather than timestamps
  ([`thread_reply`](../specs/agent-thread-tools.md#thread_reply-q25)).
  Reconciling a thread with no open questions is one indexed read; a spawn
  naming a fork adopts its questions (`adoptAsyncQuestionPrompts`). Shutdown
  joins the reconcile queue before closing the store.

## Remote peer prompt routing

A worker spawned by a thread on a paired computer routes its prompts to that
spawner under the same rule (`store.SpawnOwnerOf`).

- The worker's computer holds each prompt while it routes to the peer
  (`app_worker_prompts_peer.go`), and the spawner's wait records changes in
  `app_owner_session.go`. Its prompt reader runs during normal reads and
  recovery.
- The spawner queues the wake to the spawn's caller and forwards
  `thread_reply` (`app_worker_prompts_remote.go`); an untaken wake parks the
  prompt until the holder's next turn. Every answer and return passes one
  binding (`remotePromptFor`), and each delivery uses its own wake send id.
- Ending a link returns its prompts (`handBackLinkPrompts`) through
  `announceReleasedWorkers`, the single reporting path for every write that
  releases a linked thread; do not call either half alone.
- The spawner's computer returns a prompt immediately with `no_holder` when no
  local thread can hold it (`store.RemotePromptHolder`). A return without
  `no_holder` keeps ownership with the spawner and offers the prompt again
  later (`offerPeerPromptAgain`).
- Listing, answering, and returning a held prompt require `approvals:respond`.
- While a prompt is being answered, all other transitions skip it; an answer
  that fails to land exits through `endPromptAnswer` (worker side) or
  `endRemoteAnswer` (spawner side) to reconcile concurrent state changes.
  Forgetting a computer closes its workers' prompts (`forgetRemotePrompts`)
  behind the recording fence.
