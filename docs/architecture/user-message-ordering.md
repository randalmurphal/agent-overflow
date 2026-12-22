# User message ordering

A message has three independent facts: its identity, its visible position,
and where the provider consumed it. The response can also belong to a different
logical turn. Do not infer one from another, a timestamp, or a client's last
observed activity state.

## Admission and identity

`internal/app/app_user_message_placement.go` owns App-side placement. Public
composer sends inspect backend activity under the thread action lock. Active
or starting work sends through the existing durable queue. The harness's
awaited send (`HarnessSend` with `atRestOnly`) is refused there instead,
recording nothing, so an accepted one's row is placed in a turn of its own. Internal
turn-opening sends retain their explicit behavior, including workflow and
edit/resend flows.
An unconsumed correlation marker is not proof of activity: a completed turn can
retain one for a late provider echo.

New turn allocation considers both cached items and known turns, plus pending
response turns. A known turn with no items still reserves its index. Queue
dispatch resolves placement again; a Codex rejected-steer fallback explicitly
allocates a fresh response turn.

The frontend creates one send ID per message and uses that same ID for every
retry. It draws no row of its own for the message. Identified backend messages
derive an opaque row ID from the send ID. Internal sends without a send ID keep numeric IDs. Moving a
message does not rename it; numeric IDs in stored history remain valid. Only
row coordinates determine ordering.

For an idle send, the originating pane keeps the submitted text and
attachments visible and read-only in the composer. The text is muted and
the button shows a spinner. Once a turn starts, Stop is available inside
the spinner, including during compaction. The pane tracks the send ID
with `awaitSendConfirmation`. Other panes show the shared pending preview.
A provider write or a `queue_flushed` frame alone leaves the message
pending, even after the RPC returns. A matching user row from a live event
or history read clears the matching submission. Refusal or recovery releases
the editor without clearing the text. Switching threads ends the local wait.

A message admitted to the waiting queue moves into the queue preview.
A live-state read can restore the preview after a missed queue event.

Same-ID public admissions serialize before their thread/action locks. The
existing history row, durable queue row, or pending provider-echo entry answers
duplicates; there is no separate receipt database. Lookup holds the echo anchor
across those homes so echo pop/persist cannot create an acceptance gap.

Frontend process death does not replay unacknowledged sends: accepted messages
hydrate from their host-owned history/queue/live state. Draft consumption also
belongs to the accepting backend operation. The frontend sends its
captured raw `consumeDraft` snapshot. The host writes the recovery row and
consumes the matching stored draft in one transaction. The submitting pane
clears only the matching local snapshot on confirmation. New edits survive and
queue dispatch never consumes the draft again. Dirty pending edits are saved
before admission through the per-thread draft writer; ordinary autosaves
coalesce, but cannot overtake a captured send preparation. Failure to prepare
restores the draft without issuing a send. Clean hydrated drafts stay write-free.
Matching uses the persisted
fields, consistent with identical autosaves being no-ops. Generated prompts
send an empty snapshot so they preserve unrelated composer content.

The snapshot is additive: old clients without it retain legacy consumption,
and old hosts ignore it. Both ends must be updated for matching-draft protection.
Losing the client before acceptance must not erase an already saved draft.

A missing reply after a direct write leaves delivery uncertain.
`resolveDirectSendError` drains buffered events before checking for a
Codex echo. For ACP, the app stamps the provider item ID before the
write, so its presence cannot confirm delivery. Without confirmation,
`send_unconfirmed` warns the person before another attempt. A Codex
timeout keeps the pending entry for a late echo. A closed connection releases it. Neither outcome ends
a running turn on the provider's behalf.

App-injected agent sends carry their own identity. A message one thread's
agent sends to another is admitted through the same door as a composer send,
with a SendID naming the request it belongs to: `thread-request:<token>` for
the request itself, `thread-wake:<token>` and `thread-wake-late:<token>` for
the answer carried back to the sender. Retrying a request resolves to the
existing row through that id rather than sending a second copy. These sends
preserve the thread's draft and stamp `usermessage.Meta.Origin` =
`agent-thread` with the sending thread's identity, on the immediate row and on
the queued payload alike, so a message the app wrote on an agent's behalf is
never mistaken for one a person typed. One wake can answer several requests;
it is admitted under the oldest request's id and attributed to that request's
thread, and when it speaks for several threads its text names them all.

## Confirmation and placement

| Path | Visible placement | Response turn |
|---|---|---|
| Idle composer send | Reserved at dispatch and published on provider confirmation | Newly allocated turn |
| Explicit Codex steer | Persisted in the active turn; echo attaches identity | Active turn |
| Queued Codex steer | Deferred until matching provider echo | Active turn |
| Queued Claude input during activity | Quiet row reserved in the current display turn, revealed on consumption | Fresh logical turn |
| Queued input without activity | Deferred until matching provider echo | Fresh logical turn |
| Interrupt | Keep pending input out of history | Publish at provider confirmation |

A dispatch reserves the queue head through the provider write. A definite
refusal puts the unsent prefix back ahead of later arrivals. A new admission
or a completion in the same session during the write gives that prefix one
more attempt. A held message added afterwards waits for its own opportunity.
Several completions during one attempt count once. A refusal
alone never triggers a retry. A staged session's opening message still goes
first.

A drain that hands the dispatcher several queued messages at once for a
headless Claude session delivers them as ONE provider message: one stdin
envelope under one uuid, one row whose summary joins the parts with a visible
rule, one message anchor, one response turn, and every member send ID recorded
on that row so any member's retry resolves to it. This records what the CLI
does: it merges a multi-message boundary drain into a single transcript entry
carrying only the last uuid, so a row per queued message would name provider ids
the transcript never contains and revert could not slice at them. A resolution
failure on any member sends nothing and requeues the whole group in order.
Codex and claude-tui keep one message per queued item. See
`internal/app/app_flush_dispatch_join.go` and
[claude-wire.md](../references/claude-wire.md).

A withdrawal deletes the queued message's durable row. The dispatch
reads its group's rows under the thread's
mutation lock right before writing the group (`commitFlushGroup`), drops the
messages whose rows are gone, and marks the rest as being written. A
withdrawal under the same lock either removes the message before that read or
finds it dispatched, never both. A thread request can settle cancelled
while its write is in flight. If the provider refuses it, the dispatcher
checks the receipt before put-back, commit or fresh-turn fallback and
retires the cancelled request without retrying it.

A deferred write binds each queue row to the same user item id before
calling the provider. Bound rows are recovery copies. They prevent a second
admission and stay out of dispatch and withdrawal. A definite refusal clears
the binding. A provider echo or Claude fold retires all its members in the
transaction that writes the message. An eager write already has a durable
timeline row and can release its queue rows at acceptance. Submitted async
answers keep their rows until confirmation.

A message is rowless (`QueuedFlushItem.NoRow`),
and passes those checks, only when its write is known to have retired its
row and the row is not written again, or it had none: the write records
that on its pending send for each queued message it carried
(`FlushQueueMember`, `NoteFlushRowRetired`), and an interrupted Codex
message's resend or a requeued send that still has its timeline row
carries it. An unconfirmed send a failed restore requeues gets its row
again (`requeueUnconfirmedFlushItemsLocked`). Any other message whose row
is gone was withdrawn, and is dropped; an answer keeps its row until its
echo. A joined message decides for each message it carries: a withdrawn
one is cut out of its text and the rest kept, and a requeue puts each one
that still has its row back as its own queue item, the rest as one, so a
later withdrawal takes it alone; the dispatch joins them again. One whose
parts do not describe its text, or whose row does not decode, cannot be cut
where either has to: it goes to the composer whole, as any join that does
not split, and is not queued or sent again (`withoutQueueMembers`,
`writeFlushDraft`); a failed composer write is a thread error. A dropped
copy takes with it the timeline row an earlier dispatch left
(`QueuedFlushItem.StaleUserItemID`).

The router keeps the reserved head and waiting tail under the same lock as
pending sends. The app schedules a worker for the reservation's generation
and checks it again under the thread action lock. A delete claim pauses
the worker until the decision. Session teardown takes the head, tail and
unconfirmed sends together under the echo anchor and router lock. An
in-place revert takes only the reserved head and eligible tail. Both
advance the generation so a late notification cannot send to a replacement
session or settle its work. A later queue drop leaves a completed draft
restore intact.

A quiet row is persisted without a `provider:item_event`, so a connected
client keeps showing the message above its composer until the echo emits one.
That marker is live state, not an inference: `LiveStateSnapshotForThread`
lists every unconsumed deferred or quiet send in `FlushedItems`.
`GetThreadLiveState` lists a message in exactly one place: in `QueueItems`
while waiting or reserved, in `FlushedItems`
once its dispatch hands it over.
A client renders a flushed message in exactly one place at a time and hands
it from the marker to the timeline when the row actually renders
(`docs/architecture/turn-lifecycle.md` § Per-thread send queue). Quiet rows
carry `pendingFlush: true`; loading one from SQLite does not hand its live
preview over to the timeline. Confirmation removes the
key atomically with placement, so a settled row carries no trace of it and
matches the same row imported from a session file. The live pending-send
registry owns the preview, so a retained row after session loss still follows
normal history recovery.


## Confirmation

A pending send is consumed by the first provider fact that names its identity.
Every source runs the same transaction (`confirmConsumedSend`):

- Claude's transcript record: the main-transcript `transcript_mirror` entry
  written under the uuid AO issued. It confirms a prompt that opens a turn,
  before the turn's first output, whatever the prompt says. The CLI withholds
  the echo of such a prompt when its text names a filtered tag
  ([claude-wire.md](../references/claude-wire.md#outbound-user-message--client-supplied-uuid---replay-user-messages)).
- The provider echo. It confirms a Claude prompt drained into a running turn,
  which has no transcript user entry, and every Codex send. An echo of a send
  its record already confirmed is a duplicate.
- Claude's `command_lifecycle` `started` followed by a terminal state, for a
  send both of the above missed. The row lands at the head of a turn the send
  opened; the backstop logs, because it means a confirmation drifted.

A send Claude retires without `started` never reached the model. It leaves
the registry for the thread's undelivered list, and its row is deleted when its
text returns to the composer. After `cancelled` the session lives on, so it
returns at once (`queue_restored`, reason `not_delivered`). After `discarded`
the message follows the queue through session teardown or replacement.

Session teardown takes unconfirmed sends before clearing live state.
Session death and **Terminate session** restore the person's text to the
composer. An explicit `StopSession` or archive drops the queue. Composer
Stop interrupts the turn. If the opening input was still awaiting
confirmation when Stop was pressed, triage waits for the turn outcome
before writing the stop marker. A confirmed prompt precedes the marker,
and a normal finish gets none ([Stop and revert](revert-modes.md)). See the
[app guide](../../internal/app/AGENTS.md) for other teardown paths.

App messages follow their own recovery rules. Answers, reminders and
remote completions return to their owners. At boot, the app records
undelivered outside sends, releases loop or watch wakes, and discards
prompts whose worker session ended (`discardAgentWakeAtBoot`).
A joined send identifies its members by their recorded parts
(`agentmeta.JoinedPart`).

At boot, `restoreDurableFlushQueueAtBoot` checks the queue rows against
the timeline. It restores an unconfirmed `pendingFlush` row in the last
turn once, even if several queue rows name it. A joined row whose parts
no longer describe its text is restored whole. Confirmed deliveries and
rows followed by a later turn stay in history (`ErrUserRowIsHistory`).
A deferred write may have no timeline row yet. Boot recovers the person's
text from the bound queue rows. Both this recovery and a restored quiet
row carry a warning that the provider may already have received the
message. The app never automatically resends that text.

Live restore, drop and dispatch also leave delivered history intact
(`withoutDeliveredHistory`, `commitFlushGroup`). When a send provably
never ran, its requeued timeline row carries `confirmedUnrun` so a later
turn cannot make it history. Draft restoration and retirement of the
queue and timeline rows share one transaction.

The first matched confirmation captures placement before fallible cache writes. A stable
predecessor identifies that boundary; retries must never ask for the current tail.
Otherwise output received after the failed write moves the retried prompt below
its own response. Unconfirmed rows that may still move cannot act as predecessors.

Store placement applies an ordered user group in one transaction. When later
output already occupies its slots, it shifts the suffix and rebases any numeric
consumption boundaries together. Imported history is localized before mutation.
All changed rows are emitted from the committed result through the existing item
stream. Session-death cache repair uses the same saved
confirmation decision as ordinary echo handling.

The frontend reconciles page boundaries when rows move, before admitting new
rows from the same batch. A moved outlier cannot extend a page across unknown
history; paging must retain coverage of that gap. An edge with no unloaded
rows beyond it follows a moved row, so a confirmed queued message the page
already held is admitted at its new position in the same commit, without
waiting for a later append. Late page replies also preserve boundary
corrections received while their request was in flight.

Stop leaves Claude inputs with the provider. Codex and ACP discard pending
steers, so the app submits those steers together as the next turn. An input
that already opened a turn never joins the resend. Confirmed resends produce
one history row. Fork and revert still read interrupt boundaries in older
histories. See [revert-modes.md](revert-modes.md).

A confirmation proves consumption even if SQLite fails. Advance the provider lifecycle
before processing its next content event, retain the confirmation for cache repair,
and never put consumed input back on the provider send queue.

## Verification

App placement tests cover both providers, active/start/completed states, rowless
turns, stable identities, rejected-steer fallback, and duplicate admission across
RPC methods. Triage tests preserve strict echo correlation, interrupt/settlement
ordering and failure recovery. Store tests inject transaction failures and later
response rows, including imported overlays and fork/revert boundaries.
An exhaustive store test covers all relative orders of two messages and their
surrounding content, including negative positions, gaps, failed commits and retries.

`threadSendConfirmation.test.ts` checks each confirmation source and cross-client
and cross-thread isolation. `compact-stale-send.spec.ts` drives the real paired phone composer while
withholding activity events; the resulting prompt must appear once in the running
Codex turn and remain before its answer after reload. The existing send-recovery
browser cases drop successful RPC replies to exercise reconnect retries.
