# Sessions in sequence

Status: the switch is built (`internal/app/app_thread_session_switch.go`,
`startNextThreadSession`), and a person's send starts the session its draft
staged (`internal/app/app_thread_session_staging.go`); no client stages one
yet. The store side is in
[schema.md](../architecture/schema.md) (`thread_sessions`).

A thread runs one provider session at a time. A switch ends the live session
and makes the thread's next session run on the provider and model the person
picked, in the same thread. The next session starts fresh with the next
message; it does not see the earlier turns, and the first message it is sent
opens with a block that tells it where it is.

## When a switch runs

A switch runs only on a thread whose turn has ended: no turn running, no
message on its way to the provider (a send awaiting its confirmation or a
queued batch the dispatcher holds), and no prompt waiting for an answer.
Running background work refuses the switch unless the person agreed to kill
it, as a revert's does (`countRunningBackgroundTasks`).

It refuses, with the reason and before it stops anything:

- Claude terminal mode as the live or the next provider;
- a workflow thread, whose sessions belong to its run;
- an archived thread;
- a thread under an assistant while assistants are off;
- a thread bound to a dedicated account changing provider. A switch on the
  same provider keeps the binding.

## Staged in the draft

A person stages the next session in the thread's draft: its kind and the
provider and model it runs on (`sessionswitch.Choice`, the draft's
`next_session`). The kind `different` starts it on other work, with the
opening block below. Every way a choice comes in, a client's snapshot,
staging and a transfer's import, decodes it into that type, which refuses
anything but an object of its three string fields with a known kind and
provider and a model; the column holds its one encoding
(`sessionswitch.Encode`). The choice is a comparable value whose zero
stages nothing, so a draft compares as a whole with `==` and two choices
compare by what they stage, never by the bytes that carried them. An import
whose draft stages a choice that does not validate is refused. Staging
also refuses a session the thread could not switch to and a thread that
never ran a turn (`store.SetThreadDraftNextSession`, in its write), and
the draft announces the write as any draft write. A draft stages a session
only while its thread shows a turn: a turn row of its own or one its fork
lineage shows (`timeline_turns`). A turn row lands when the provider
starts the turn, or when the app records a send whose provider failed to
start as a failed turn, so a thread whose first message failed to start
can stage a different session. A send's row lands before its provider
starts the turn, so staging is refused until the first turn starts or
fails to, and the composer restore that deletes the row of a send the
provider retires unrun removes no turn row. Only a cut removes a turn row
a thread shows: a cut that
removes the last one (an edit of the first prompt, whether its
replacement runs or not) clears the staged session in its transaction
and announces the draft write to every screen. An import whose draft
stages a session on a conversation that shows no such turn is refused.
The switch's own check accepts any timeline row, so staging is the
stricter of the two. Choosing again replaces
the staged session; a clear removes it. A save of the draft's text keeps
it (`store.UpsertThreadDraft` does not write the column), and a transfer
carries it with the draft.

The send that consumes the draft, and only it, starts the staged session.
The snapshot it consumes names the session (`DraftSnapshot.NextSession`),
and the switch runs inside the send's critical section, after admission
and before the message's placement, so the message is the next session's
first. A send or a queueing that consumes the draft acts only on a
snapshot that names what the draft stages: one that leaves out a staged
session, or names one the draft does not stage, is refused
(`store.ErrStagedSessionChanged`). A send with no snapshot never takes a
draft that stages a session (`store.DeleteThreadDraft`). The switch checks
the staged session again under the thread mutation lock, which staging
takes, before its first effect, and refuses, and the send with it, for
every reason above: a running turn refuses the send rather than queueing it, and running
background work needs the consent the send carries
(`SendMessageOptions.KillRunningBackgroundTasks`). A refused send changes
neither the thread nor the draft. A message cannot be queued with a staged
session. A repeated frame of a message already accepted is answered as
accepted before every refusal that reads the draft or what a switch
changes (a draft another screen moved, the staged session, and Codex's
`/review` admission, which reads the provider), so a screen that lost the
first answer does not restore text the thread has. Two refusals that read
only the input and the provider the message goes to run before the
switch's first effect: an empty message (`validateUserMessageInput`) and
Codex's `/review` admission, for which a staged send's provider is the
staged one. The switch's commit clears the staged session from the draft and
keeps its text, so a message that fails after the commit and before its
row lands leaves the text with nothing staged; one whose row landed
consumed the draft, as any send does. A message the app sends (a thread tool, a notice, a
workflow, a wake) keeps the draft, carries no snapshot of it, and neither
switches nor takes the staged session. A switch keeps the thread's runtime
mode.

The person's message goes ahead of the messages waiting in the queue. The
switch a send runs keeps the queue for the send, and the composer's send
(`admitPerson`, placed as `messagePerson`) does not queue behind it: a
person's message that opens the session a switch started, while no turn
runs, goes first, and so does the person's next message after one whose
session did not come up. Such a message starts its session before its row
is written, and the waiting messages follow in their own order once the
session is up (`startSessionNowHolding`), behind the person's, which holds the
thread action lock through its provider write. A message queued meanwhile
from another screen follows them.

Which failure keeps the draft's text depends on whether messages wait. With
messages waiting, a start that fails writes nothing of the message: the
queue waits as it was, the draft keeps the text with nothing staged, and
the retry goes first and carries the block. With nothing waiting, the send
writes its row and consumes the draft before the start, as any send does:
a start that fails leaves the row and its failure in the thread, and the
retry carries the block. A start that finds a standing assistant's session
gone leaves the message to the session-loss handoff, and the client is told
so (`sendStartFailed`). A message whose row landed goes with the handoff.
One that went ahead of the queue leaves the draft and goes back to the
composer with the queue, after what waited, as a failed start of the
queue's own puts it back: the person's messages move to the successor in
the order sent, and what the app queued goes back as a session death gives
it back, another thread's request to the successor's queue. An app
that dies during a start that went ahead of the queue has written nothing
of the message, and the next boot restores the composers as after any
death (`restoreComposersAtBoot`): the person's queued messages go back to
the composer ahead of the draft's text, the app's go back to their owners
or are dropped, and the queue is emptied. After the restart, a replay of
the staged send's id is refused, since the draft no longer stages the
session its snapshot names.

A message the app sends, a shell command's output included, is not the
person's: one that arrives before the person's retry queues behind what
waits, and the queue goes with it, the block with its first message.

What a send with nothing staged reads for this, beyond main:

- A send or a queueing that consumes the draft with a snapshot reads the
  draft's `next_session` column once (one statement), to refuse a snapshot
  that leaves out a session another screen staged before anything happens.
  A composer send that resolves to Queue reads it twice (two statements). Both reads are
  needed: the send's read (`sendMessageLocked`) refuses before the nudge,
  the switch and the runtime-mode write, and the queue's read
  (`registerQueueItem`) is the one made under the thread mutation lock that
  staging takes, so a session staged between the two is still refused.
- A person's composer send that finds messages waiting while no turn runs
  and none awaits its start reads the live session's start (one
  statement); a thread that never switched, or whose opening is taken,
  reads nothing more. Otherwise it reads the next turn (three statements:
  the fork lineage depth, the last turn index, and the live session's
  start), and a message that goes ahead reuses these reads for its
  placement.
- `TestWhatAPersonsSendReadsOnAThreadThatNeverStaged` counts the reads
  each path runs on its own goroutine: a queued message 10 (9 on main), a
  send while a message waits 26 (23), a send while a turn runs 25 (23),
  and a direct send to a live session 25 (24).
- Queue admission holds the global handoff mutex across its replay lookup
  and its refusals. The hold runs 13 statements on a queued message where
  main ran 11: the `next_session` read and the moved-draft read, which runs
  after the replay lookup so a repeated frame is answered first. Both read
  one row by its primary key.

## Order

Under the thread action lock, nothing a person or another thread can see
changes until every check and every read that can fail has passed:
admission and autonomy, the turn-ended checks, consent for the background
kill, the store's own refusals (`store.CheckStartNextSession`), the requests
the session read and did not answer, the facts, and Codex's final cost
read, which stores and announces the session's cost figure. A failure of
any of them refuses the switch with nothing else changed.

Then the effects run in order: Codex's background terminals are cleaned
while its session is live, the session ends and keeps the thread's queue,
and background rows still marked running are marked ended; a failure there
is reported in the thread. Then, under the settle locks of the requests
the session read, one store transaction commits the closed session, settles
those requests that are still running, and writes the boundary row and the
next session's settings (`store.StartNextSession`). The facts list as
settled only the requests the transaction settled; one answered meanwhile
is not listed. The session ends before the commit, so no frame of it files
into the next session's turns. A failed commit, a failed settle included,
leaves the thread on its old session with no process, its requests
unsettled; the queue goes on to that session, which its next send resumes.
After the commit, the callers of the settled requests are told. The commit
also advances the thread's triage epoch (`Router.SessionSwitched`), so a
crash of the closed session whose queue restore or reconnect reaches the
thread lock after the switch restores nothing and reconnects nothing: the
queue is the next session's, and the next session starts with the next
send. A failed commit leaves that recovery in force.

A switch never changes the thread's runtime mode: its commit does not write
the column (`store.StartNextSession` refuses settings that name one), so a
mode change that lands during the switch stays. The switch authorizes again
against the mode it reads under the thread mutation lock, before the
terminal clean and every step after it; Codex's final cost read, which
stores the figure, comes before it. The picked model's profile gives the next session's effort and its
other settings.

## Closed sessions

A switch always closes the live session. A closed session spans at least
its boundary turn: its `end_turn` is at least the previous session's
`end_turn` plus 1 (`store.insertClosedSessionTx`). A session that ran no
turn of its own, because the thread switched twice with no send between or
a revert cut its turns, closes with its boundary turn alone, so its
boundary row and its cost figure stay. A thread switched twice with no send
between shows two adjacent dividers, one for each switch.

## What the thread keeps and what goes

Kept: queued messages, loops and watches, reminders, workers, requests the
thread made and requests to it still open, their tokens, and a dedicated
account binding.

Gone with the session: its process and its correlation state in triage
(`Router.EndSession`); a posts session is admitted again by the next start.
The task list (`live_todo`) and the context meter are cleared. A request the
session had read and not answered settles unanswered, as at any session end.

## The opening block

The first message of the next session carries the block ahead of its text.
Its words live in `internal/sessionswitch/block.go` alone. It names both
sides of the switch, the facts Agent Overflow read at the switch, and the
turns before it, which the session reads with `thread_show` or
`thread_search`.

The block names `thread_show` and `thread_search` only when the next
session has the thread tools; otherwise it says which turns are earlier.

The block is built from the boundary row whenever a message opens a turn of
the session, until the opening is taken: until the provider accepts a
message that carried it. A message carries the block and the mark of the
session it opens together (`usermessage.MergeSessionOpening`), and its send's
registration reads the mark from the row's meta (`providerSendIdentity`,
which `TestOneConstructorBuildsEveryExpectation` keeps the one place an
expectation is built). The provider's acceptance reaches triage's
send-delivered hook at its first signal, Claude's `started` or the
message's confirmation, on every provider; the app then records the turn of
the message's row as the closed session's `thread_sessions.opening_turn`
(`store.MarkSessionOpeningTaken`), once. A send that carried the block and
is neither accepted nor refused, whose turn, if one opened for it, is still
open, holds the opening in flight (`triage.Router.OpeningInFlight`): the
messages sent meanwhile carry none. A refused or cancelled send, a turn
that ended with no confirmation of it, a failed start, and a restart all
leave nothing recorded, so the next message carries the same block. A
message that joins a running turn carries none; a queued message that was
to join one and opens a turn because that turn ended first carries it
unless the opening was taken. A command the provider routes (a Codex
`/review`, a native Claude command) goes as typed, the message whose send a
draft's staged session started included: the switch commits, and the block
waits for the next message that opens a turn.

Claude can merge the message that carried the opening with messages
queued behind it into one transcript entry, under the last message's
turn. The fold that joins their rows keeps the block and the mark on the
joined row (`usermessage.JoinMetas`) and records the opening in that row's
turn in its own transaction (`store.FoldUserTextRows`), whether or not an
acceptance recorded it earlier in the carrying message's own turn; an
acceptance after the fold changes nothing. A fold whose row carries no
opening runs no statement for it (`TestAFoldWithoutAnOpeningRunsNoStatementForIt`).

A cut at or before the opening turn forgets it in the cut's transaction
(`store.clearCutOpeningTx`). A fork keeps it only when it keeps that turn
whole and its provider session resumes: a Claude tail fork whose capture
finds no transcript leaf starts fresh and keeps none (`store.ForkCut.FreshSession`).
A transfer carries it with the session rows.

To place its turn and decide its opening, a send runs 3 statements on a
thread that never switched, as before, and 3 on a switched thread whose
opening is taken; one whose opening is not taken runs 11, 8 of them to
build the block. Before, a switched thread whose opening a first turn took
ran 7, and more for each earlier turn that did not take it
(`TestTheOpeningDecisionsStatementCounts`).

When a session's block was never taken, the next switch carries its
one-time facts into its own: the open tasks, the requests settled
unanswered, and the count of background tasks that ended
(`sessionswitch.Facts.Carry`). The rest of the facts are read again.

The facts are stored in the boundary row's payload (`session_facts`), which
is read only to build the block: no window, item event or log line carries
them, and the thread tools read the row as its summary. A client's payload
read of the row serves the switch's record (`sessionswitch.Record`): the
block without its line on the earlier turns, which a send words from the
thread tools the session has then. The record is built from the stored row
alone, so every read of the row returns the same bytes (`payloadSource`).
The timeline shows the row as a divider (`SessionDivider`): "New session",
with the models when the model changed on one provider and both are named,
and the providers with their models when the provider changed; expanded, it
shows the record. `Facts.Bound` caps each list at 20 entries, each title, label and task
at 120 bytes, each token and id at 64 bytes, and the workspace's changes at
4,000 bytes. Encoded, bounded facts stay within 256 KiB
(`sessionswitch.MaxEncodedBytes`); the worst case encodes to about 208 KB
and builds a block of about 113 KB.

## Transcript windows

A boundary turn holds only the switch's rows, so `thread_show`'s tail and
head of n turns do not count it: a boundary turn inside the window or at its
edge comes with it.

## Limits

- One cost read at the switch is final. Codex bills a turn after the turn
  ends, and the switch's read of the session's cost can come before that
  billing lands. The closed session's figure can then miss its last turn's
  billing, and no later read updates a closed session's figure.
- A message sent while the one that carried the opening is in flight
  carries none. If the provider then refuses the carrying message, the
  block goes with the next message after that.
- agy resends a follower steered behind an unconfirmed carrying prompt as
  a fresh prompt when the person stops both before either produced an
  update. The resent follower carries no block, and the block goes with
  the next message after it.
- The echo that confirms the carrying message removes its send from the
  registry before the app writes the fact. A message dispatched in that
  interval, the time to persist the deferred row and run one update, reads
  neither and carries the block again: both sends succeed, and the model
  reads the note twice.
- Claude's `started` takes the opening: the message reached the model. If
  the session dies before the message's echo and cannot be resumed, the
  next session never received the block.
- A fork's opening follows its timeline cut, and a Claude tail fork taken
  while Claude accepts the carrying message can cut its native history
  earlier. If a native command went first without the block and left a
  resumable transcript entry, the fork can resume at the command's entry
  while it keeps the carrying message's row and records the opening as
  taken: its next message carries no block.
- Every other uncertain end counts as not taken, and the block goes again:
  a Codex turn start whose wait ended and that never echoes, an interrupt
  that only places the row of a message nothing confirmed, a cut inside the
  opening turn after the message that took it, and a write of the fact that
  fails, which the app logs.
- If the session of a person's message that went ahead of the queue came
  up and the message then failed, the waiting messages may go before the
  person's retry, and the block goes with the first of them.
- When messages wait, the person's staged message appears in the thread
  only after its session has started: its row is written after the start.
- A message another screen queues during a person's staged send whose
  start then fails goes to the dispatcher with the messages that waited,
  and the dispatcher starts the session itself. If that start succeeds,
  they go as the stated limit above says, the block with the first of
  them, and the person's retry follows them. If it fails too, the
  restore puts them back in the composer ahead of the person's kept text,
  as every failed dispatch's restore does (restored messages go ahead of
  the composer's current text): the other screen's message then sits
  before the text the person sent first. The restore leaves each message
  in the composer once and sends none of them twice. A screen that then
  saves its own copy of the person's text over the draft replaces what the
  restore put there (see Open items).
- If the app dies while the first message to a switched session is
  starting that session, and nothing waited ahead of it, the message
  stays as a row that looks sent. Main does the same for any message to a
  thread with no live session.
- On the ahead-of-queue path nothing of the message is written until the
  start returns. If the app dies during that start, the draft is the only
  copy of the message's text, and text the person types meanwhile, once
  autosaved, replaces it.
- When a message sent ahead of waiting messages finds that an assistant's
  saved session is gone, the waiting text and the message go back to the
  composer and move with the handoff. In that case, text the composer
  saves at the same moment can replace them. A message another screen
  queues during the start is ordered ahead of the sent one. The
  successor's handoff note counts no carried message. If the return to
  the composer fails, the messages stay queued on the old thread.
- When a standing assistant's session is lost and the automatic handoff
  moves the draft's text to the successor thread, the staged session is
  deleted with the source draft and does not move with the text.

## Open items

- The composer's control for staging a session. When a staged send is
  refused because the draft no longer stages the session its snapshot
  names (`store.ErrStagedSessionChanged`), as a replay after a restart of a
  send whose row did not land is,
  the composer re-reads the draft instead of restoring its own copy of
  the text: the draft already holds the text, and a boot may have put
  queued messages ahead of it. It also re-reads the staged choice after a
  staged send fails, since the switch's draft broadcast names the sending
  screen.
- Changing only the staged choice while a send that goes ahead of the
  queue waits on its start leaves the sent text in the draft: the
  consume compares the staged choice too. If that start then finds the
  assistant's session gone, the composer holds the sent text twice, once
  from the draft and once put back with the queue, and the handoff moves
  both.
- A composer that sends a staged choice must tell an early start failure
  that kept the draft from one whose send consumed it before it writes a
  recovered draft. Otherwise it can overwrite text that the queue's own
  failed start put back: the person's text waits, the staged message goes
  ahead of it and its start fails, another thread's request arrives during
  that start and its dispatch's start fails too, and that restore returns
  the waiting text and the staged message to the draft and deletes the
  waiting text's queue row. A client that then saves the staged message
  alone over the draft loses the waiting text. Its test gates the client's
  recovery write until after the second failed start and requires the
  waiting text to survive.
